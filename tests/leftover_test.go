package tests

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/DereKk8/verilex/internal/runner"
)

// leftover is a process a word starts and leaves running. It records its pid, waits until the
// test or a later word releases it, then changes the word's evidence and records that it did. Its mode says how it leaves the word:
// as a plain background child, in a process group or a session of its own, or as a daemon that
// forks twice so that no process the word started is its parent. A hidden one also leaves the
// session and then makes itself not dumpable, as ssh-agent does, so that Linux shows its
// environment to no other process of the user.
const leftover = `import os, sys, time
mode, action, out = sys.argv[1:4]
if mode == "group":
    os.setpgid(0, 0)
elif mode == "session":
    os.setsid()
elif mode == "hidden":
    import ctypes
    os.setsid()
    ctypes.CDLL(None).prctl(4, 0, 0, 0, 0)
elif mode == "daemon":
    if os.fork():
        os._exit(0)
    os.setsid()
    if os.fork():
        os._exit(0)
evidence = os.environ["VERILEX_EVIDENCE"]
with open(os.path.join(out, "pid.tmp"), "w") as f:
    f.write(str(os.getpid()))
os.rename(os.path.join(out, "pid.tmp"), os.path.join(out, "pid"))
while not os.path.exists(os.path.join(out, "go")):
    time.sleep(0.02)
if action == "token":
    with open(os.path.join(evidence, "late.txt"), "w") as f:
        f.write("late ghp_" + "A" * 36 + "\n")
elif action == "exit":
    os.remove(os.path.join(evidence, "exit"))
open(os.path.join(out, "wrote"), "w").close()
`

// startsLeftover adds a word that starts the leftover and waits until it runs, then reports.
func startsLeftover(t *testing.T, root, mode, action, report string) map[string]string {
	t.Helper()
	out := t.TempDir()
	child := filepath.Join(out, "leftover.py")
	write(t, child, leftover, 0600)
	addWord(t, root, "store-watched", `python3 "$LEFTOVER" `+mode+` `+action+` "$LEFTOVER_OUT" </dev/null >/dev/null 2>&1 &
while [ ! -f "$LEFTOVER_OUT/pid" ]; do sleep 0.02; done
`+report)
	// Whatever the run leaves running ends once the test is over.
	t.Cleanup(func() {
		write(t, filepath.Join(out, "go"), "", 0600)
		if pid, err := strconv.Atoi(readOptional(filepath.Join(out, "pid"))); err == nil {
			waitGone(pid, 5*time.Second)
		}
	})
	return map[string]string{"LEFTOVER": child, "LEFTOVER_OUT": out}
}

func readOptional(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

// alive reports whether pid names a process that can still run: a zombie has ended.
func alive(pid int) bool {
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return false
	}
	if runtime.GOOS == "linux" {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			return false
		}
		fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
		return len(fields) > 0 && fields[0] != "Z"
	}
	return true
}

func waitGone(pid int, wait time.Duration) bool {
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if !alive(pid) {
			return true
		}
	}
	return !alive(pid)
}

// A process the word leaves behind ends when the word ends, however it left the word, so it can
// never change evidence that verilex already judged. A later word of the chain releases it and
// gives it time to write: the run stays green on the evidence it read, the exit file stays, and
// no token appears after the scan.
func TestWordLeavesNoProcessToChangeItsEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ mode, action string }{
		{"background", "token"},
		{"background", "exit"},
		{"group", "token"},
		{"session", "token"},
		{"daemon", "exit"},
		{"daemon", "token"},
	} {
		t.Run(tc.mode+"-"+tc.action, func(t *testing.T) {
			t.Parallel()
			root := product(t)
			env := startsLeftover(t, root, tc.mode, tc.action, `echo '{"verdict": "pass", "observation": "fine"}'`+"\n")
			addWord(t, root, "store-released", `touch "$LEFTOVER_OUT/go"
for i in $(seq 25); do [ -f "$LEFTOVER_OUT/wrote" ] && break; sleep 0.02; done
echo '{"verdict": "pass", "observation": "fine"}'
`)
			done := verilex(t, root, env, "run", "store-open | store-watched | store-released")
			equal(t, done.code, 0)
			pid, err := strconv.Atoi(read(t, filepath.Join(env["LEFTOVER_OUT"], "pid")))
			if err != nil {
				t.Fatal(err)
			}
			if !waitGone(pid, 2*time.Second) {
				t.Errorf("process %d that the word started outlived the run", pid)
			}
			if fileExists(filepath.Join(env["LEFTOVER_OUT"], "wrote")) {
				t.Errorf("process %d that the word started changed its evidence while a later word ran", pid)
			}
			record := lastRun(t, root)
			equal(t, verdicts(record), []string{"green", "green", "green"})
			evidence := record.Words[1].Evidence
			if exit := readOptional(filepath.Join(evidence, "exit")); exit != "0\n" {
				t.Errorf("exit file reads %q, want \"0\\n\"", exit)
			}
			if late := readOptional(filepath.Join(evidence, "late.txt")); late != "" {
				t.Errorf("late.txt in the word's evidence after the scan: %q", late)
			}
		})
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// On Linux a process that left the word's session and is not dumpable hides the environment that
// would show it is the word's. verilex, a child subreaper, finds it as its own child that started
// while the word ran, so the word ends inconclusive instead of green on evidence that process may
// still change.
func TestWordWithHiddenProcessIsInconclusive(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("only Linux hides a process that is not dumpable")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads every process's environment")
	}
	root := product(t)
	env := startsLeftover(t, root, "hidden", "token", `echo '{"verdict": "pass", "observation": "fine"}'`+"\n")
	done := verilex(t, root, env, "run", "store-open | store-watched")
	equal(t, done.code, 2)
	record := lastRun(t, root)
	equal(t, verdicts(record), []string{"green", "inconclusive"})
	equal(t, record.Words[1].Reason, any("a process the word started did not stop"))
}

// A hidden process that starts while a word runs, in a session of its own, but that another
// program started, as when another terminal runs ssh-agent, is not the word's: it is not a child
// of verilex. The word stays green.
func TestHiddenProcessAnotherProgramStartsIsNotTheWords(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("only Linux hides a process that is not dumpable")
	}
	out := t.TempDir()
	// The parent starts before the run and, once the word asks, forks a child that leads a session
	// of its own and hides.
	leader := exec.Command("python3", "-c", `import ctypes, os, sys, time
out = sys.argv[1]
os.setsid()
open(os.path.join(out, "ready"), "w").close()
while not os.path.exists(os.path.join(out, "fork")):
    time.sleep(0.02)
if os.fork() == 0:
    os.setsid()
    ctypes.CDLL(None).prctl(4, 0, 0, 0, 0)
    with open(os.path.join(out, "child.tmp"), "w") as f:
        f.write(str(os.getpid()))
    os.rename(os.path.join(out, "child.tmp"), os.path.join(out, "child"))
    time.sleep(30)
    os._exit(0)
time.sleep(30)
`, out)
	t.Cleanup(func() {
		if pid, err := strconv.Atoi(readOptional(filepath.Join(out, "child"))); err == nil {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	startHelper(t, leader, filepath.Join(out, "ready"))
	root := product(t)
	addWord(t, root, "store-watched", `touch "$OUT/fork"
while [ ! -f "$OUT/child" ]; do sleep 0.02; done
echo '{"verdict": "pass", "observation": "fine"}'
`)
	done := verilex(t, root, map[string]string{"OUT": out}, "run", "store-open | store-watched")
	equal(t, done.code, 0)
	pid, err := strconv.Atoi(read(t, filepath.Join(out, "child")))
	if err != nil {
		t.Fatal(err)
	}
	if !alive(pid) {
		t.Errorf("verilex stopped process %d, which is not the word's", pid)
	}
}

// startHelper starts a helper process and waits until it creates ready. A helper that ends first,
// or does not get ready within 10 s, fails the test with its stderr instead of hanging it. The
// helper is killed when the test ends.
func startHelper(t *testing.T, helper *exec.Cmd, ready string) {
	t.Helper()
	// A file, not a pipe, so that Wait does not wait for the helper's children to close it.
	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	helper.Stderr = stderr
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- helper.Wait() }()
	t.Cleanup(func() {
		helper.Process.Kill()
		<-exited
	})
	deadline := time.After(10 * time.Second)
	for !fileExists(ready) {
		select {
		case err := <-exited:
			exited <- err
			t.Fatalf("helper ended before it was ready: %v\n%s", err, readOptional(stderr.Name()))
		case <-deadline:
			helper.Process.Kill()
			err := <-exited
			exited <- err
			t.Fatalf("helper not ready after 10 s\n%s", readOptional(stderr.Name()))
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// A word that times out also leaves nothing running, even a process in a session of its own.
func TestTimedOutWordLeavesNoProcess(t *testing.T) {
	t.Parallel()
	root := product(t)
	env := startsLeftover(t, root, "daemon", "token", "sleep 10\n")
	path := filepath.Join(root, ".verilex", "words", "store-watched", "word.md")
	write(t, path, strings.Replace(read(t, path), "promise: A test word.", "promise: A test word.\ntimeout: 1", 1), 0644)
	done := verilex(t, root, env, "run", "store-open | store-watched")
	equal(t, done.code, 2)
	pid, err := strconv.Atoi(read(t, filepath.Join(env["LEFTOVER_OUT"], "pid")))
	if err != nil {
		t.Fatal(err)
	}
	if !waitGone(pid, 2*time.Second) {
		t.Fatalf("process %d that the word started outlived the run", pid)
	}
	record := lastRun(t, root)
	equal(t, record.Words[1].Reason, any("timed out after 1s"))
	equal(t, read(t, filepath.Join(record.Words[1].Evidence, "exit")), "timeout\n")
}

// launchLeaves makes launch start a process that outlives it, as a product's server does when it
// keeps the launch's stdout. Once the test or a word writes $LEFTOVER_OUT/go, the process writes
// a token into the launch's evidence, long after verilex scanned it, and then keeps running.
func launchLeaves(t *testing.T, root string) map[string]string {
	t.Helper()
	out := t.TempDir()
	launch := filepath.Join(root, ".verilex", "frame", "launch")
	write(t, launch, read(t, launch)+`import subprocess
subprocess.Popen(["sh", "-c", 'echo $$ > "$LEFTOVER_OUT/pid"; while [ ! -f "$LEFTOVER_OUT/go" ]; do sleep 0.02; done; echo "late ghp_$(printf "A%.0s" $(seq 36))"; touch "$LEFTOVER_OUT/wrote"; sleep 30'], stdin=subprocess.DEVNULL, start_new_session=True)
`, 0755)
	t.Cleanup(func() {
		if pid, err := strconv.Atoi(strings.TrimSpace(readOptional(filepath.Join(out, "pid")))); err == nil && alive(pid) {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return map[string]string{"LEFTOVER_OUT": out}
}

// Nothing the run started outlives its cleanup, even a process launch moved to a session of its
// own, so it cannot change any evidence after the run.
func TestCleanupLeavesNoProcessTheRunStarted(t *testing.T) {
	t.Parallel()
	root := product(t)
	env := launchLeaves(t, root)
	done := verilex(t, root, env, "run", chain)
	equal(t, done.code, 0)
	pid, err := strconv.Atoi(strings.TrimSpace(read(t, filepath.Join(env["LEFTOVER_OUT"], "pid"))))
	if err != nil {
		t.Fatal(err)
	}
	if !waitGone(pid, 2*time.Second) {
		t.Fatalf("process %d that launch started outlived the run", pid)
	}
	equal(t, *lastRun(t, root).Verdict, "green")
}

// A process launch left behind that writes a token into the launch's evidence while the chain
// runs, after verilex scanned that evidence, makes the run inconclusive at cleanup, and the token
// is redacted.
func TestLateSecretInFrameEvidenceIsFoundAtCleanup(t *testing.T) {
	t.Parallel()
	root := product(t)
	env := launchLeaves(t, root)
	addWord(t, root, "store-watched", `touch "$LEFTOVER_OUT/go"
while [ ! -f "$LEFTOVER_OUT/wrote" ]; do sleep 0.02; done
echo '{"verdict": "pass", "observation": "fine"}'
`)
	done := verilex(t, root, env, "run", "store-open | store-watched")
	equal(t, done.code, 2)
	record := lastRun(t, root)
	equal(t, verdicts(record), []string{"green", "green"})
	equal(t, *record.Reason, "secret pattern in evidence stdout")
	equal(t, record.Frame[0].Step, "launch")
	equal(t, record.Frame[0].Cause(), "secret pattern in evidence stdout")
	noSecret(t, root, done, "ghp_"+strings.Repeat("A", 36))
}

// A kept instance's processes run on after the run, so what they write into the launch's
// evidence is found when `verilex cleanup` tears the instance down, and cleanup says so.
func TestCleanupOfKeptRunFindsLateSecretInFrameEvidence(t *testing.T) {
	t.Parallel()
	root := product(t)
	env := launchLeaves(t, root)
	equal(t, verilex(t, root, env, "run", "--keep", "store-open").code, 0)
	id := lastRun(t, root).Run
	write(t, filepath.Join(env["LEFTOVER_OUT"], "go"), "", 0600)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(env["LEFTOVER_OUT"], "wrote")); err == nil {
			break
		}
	}
	done := verilex(t, root, env, "cleanup", id)
	equal(t, done, output{2, "cleanup: done; " + id + " is now inconclusive: secret pattern in evidence stdout\n", ""})
	pid, err := strconv.Atoi(strings.TrimSpace(read(t, filepath.Join(env["LEFTOVER_OUT"], "pid"))))
	if err != nil {
		t.Fatal(err)
	}
	if !waitGone(pid, 2*time.Second) {
		t.Fatalf("process %d that launch started outlived the cleanup", pid)
	}
	equal(t, verilex(t, root, nil, "runs").stdout, id+"  inconclusive  cleanup=done  store-open\n")
	noSecret(t, root, done, "ghp_"+strings.Repeat("A", 36))
}

// A secret that a kept instance's process writes into the launch's evidence is found when the
// run that continued it is cleaned up, and it is recorded on the launch frame step, which the
// kept run recorded, so the record names the evidence that holds it.
func TestCleanupOfContinuedRunRecordsLateSecretOnLaunchFrame(t *testing.T) {
	t.Parallel()
	root := product(t)
	env := launchLeaves(t, root)
	admitted(t, root, "store-open")
	kept := keptRun(t, verilex(t, root, env, "run", "--keep", "store-open"))
	continued := keptRun(t, verilex(t, root, env, "run", "--continue", kept, "--keep", "store-open | item-stored apple"))
	write(t, filepath.Join(env["LEFTOVER_OUT"], "go"), "", 0600)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && !fileExists(filepath.Join(env["LEFTOVER_OUT"], "wrote")); time.Sleep(20 * time.Millisecond) {
	}
	done := verilex(t, root, env, "cleanup", continued)
	equal(t, done, output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence stdout\n", ""})
	launch := recordOf(t, root, kept).Frame[0]
	equal(t, launch.Step, "launch")
	equal(t, launch.Cause(), "secret pattern in evidence stdout")
}

// keptRun is the id of the run that a green `verilex run --keep` kept, from its tear-down line.
func keptRun(t *testing.T, done output) string {
	t.Helper()
	_, id, found := strings.Cut(done.stdout, "kept: tear down with `verilex cleanup ")
	if done.code != 0 || !found {
		t.Fatalf("no kept run: %+v", done)
	}
	return strings.TrimSuffix(strings.TrimSpace(id), "`")
}

// hiddenTrials makes the dirty-open trial's launch leave a hidden process, the way ssh-agent
// serves an instance, while the healthy trial's store-open runs, by a handshake through files in
// $HIDDEN_OUT rather than by timing: store-open writes word and waits until the hidden process
// wrote its pid to hidden and verilex adopted it, so verilex counts it as the word's even when
// the launch that started it has not ended yet. With forks set, the hidden process forks a new
// hidden orphan, which writes forked, once the healthy trial's word runs again alone and writes
// alone; that word then waits until the hidden process no longer runs or forked exists. It
// returns the onboard result.
func hiddenTrials(t *testing.T, forks bool) output {
	t.Helper()
	root := product(t)
	out := t.TempDir()
	launch := filepath.Join(root, ".verilex", "frame", "launch")
	write(t, launch, read(t, launch)+`import ctypes, sys, time
out = Path(os.environ["HIDDEN_OUT"])

def wait_for(name):
    for _ in range(500):
        if (out / name).exists():
            return
        time.sleep(0.02)
    sys.exit("launch: no " + name)

def hide(name):
    os.setsid()
    ctypes.CDLL(None).prctl(4, 0, 0, 0, 0)
    (out / (name + ".tmp")).write_text(str(os.getpid()))
    (out / (name + ".tmp")).rename(out / name)

if os.environ.get("TALLY_DEFECT"):
    wait_for("word")
    if os.fork() == 0:
        hide("hidden")
        if os.environ.get("HIDDEN_FORKS"):
            for _ in range(1500):
                if (out / "alone").exists():
                    if os.fork() == 0:
                        if os.fork() == 0:
                            hide("forked")
                            time.sleep(30)
                        os._exit(0)
                    break
                time.sleep(0.02)
        time.sleep(30)
        os._exit(0)
`, 0755)
	t.Cleanup(func() {
		for _, name := range []string{"hidden", "forked"} {
			if pid, err := strconv.Atoi(readOptional(filepath.Join(out, name))); err == nil {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	word := filepath.Join(root, ".verilex", "words", "store-open", "run")
	write(t, word, strings.Replace(read(t, word), `result("pass"`, `import os, time
out = Path(os.environ["HIDDEN_OUT"])
trial = Path(os.environ["VERILEX_EVIDENCE"]).parts
if "01-healthy-store-open" in trial:
    (out / "word").touch()
    for _ in range(500):
        try:
            if open(f"/proc/{(out / 'hidden').read_text()}/stat").read().rsplit(")", 1)[1].split()[1] == str(os.getppid()):
                break
        except FileNotFoundError:
            pass
        time.sleep(0.02)
    else:
        result("fail", preconditions_held=False, detail="verilex did not adopt the hidden process")
elif "01-healthy-store-open-alone" in trial and os.environ.get("HIDDEN_FORKS"):
    (out / "alone").touch()
    hidden = int((out / "hidden").read_text())
    for _ in range(500):
        try:
            if (out / "forked").exists() or open(f"/proc/{hidden}/stat").read().rsplit(")", 1)[1].split()[0] == "Z":
                break
        except FileNotFoundError:
            break
        time.sleep(0.02)
result("pass"`, 1), 0755)
	env := map[string]string{"HIDDEN_OUT": out}
	if forks {
		env["HIDDEN_FORKS"] = "1"
	}
	for range 2 {
		equal(t, verilex(t, root, env, "run", chain).code, 0)
	}
	return verilex(t, root, env, "onboard", "store-open")
}

// onboardedAlone checks that onboarding admitted store-open after the healthy trial, blamed for
// the dirty-open trial's hidden process, ran again on its own and passed.
func onboardedAlone(t *testing.T, done output) {
	t.Helper()
	if done.code != 0 || !strings.HasPrefix(done.stdout, "onboarded store-open") {
		t.Fatalf("onboard: %d\n%s%s", done.code, done.stdout, done.stderr)
	}
	trials := filepath.Join(result(t, done).Record, "trials")
	first := trialRecord(t, filepath.Join(trials, "01-healthy-store-open"))
	equal(t, verdicts(first), []string{"inconclusive"})
	equal(t, first.Words[0].Reason, any("a process the word started did not stop"))
	equal(t, verdicts(trialRecord(t, filepath.Join(trials, "01-healthy-store-open-alone"))), []string{"green"})
}

func trialRecord(t *testing.T, dir string) runner.Record {
	t.Helper()
	record, err := runner.ReadRecord(filepath.Join(dir, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// Onboarding runs its trials at once in one verilex process. When one trial's launch leaves a
// hidden process behind while another trial's word runs, that process becomes a child of verilex
// that started while the word ran, yet it is not the word's: the blamed trial runs again on its
// own, and the word is onboarded.
func TestConcurrentTrialIsNotBlamedForAnotherTrialsHiddenProcess(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("only Linux hides a process that is not dumpable")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads every process's environment")
	}
	done := hiddenTrials(t, false)
	onboardedAlone(t, done)
}

// A hidden process another trial left behind that forks a new hidden orphan while the blamed
// trial runs alone does not make that trial inconclusive again: verilex stops what the earlier
// trials left before the trial runs alone.
func TestTrialAloneIsNotBlamedForWhatAnotherTrialsProcessForks(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("only Linux hides a process that is not dumpable")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads every process's environment")
	}
	done := hiddenTrials(t, true)
	onboardedAlone(t, done)
}

// A word that reports blocked with the text verilex gives a process that did not stop is still
// blocked: its trial does not run again alone, and onboarding stays inconclusive.
func TestBlockedWordWithLeftoverTextIsNotRunAlone(t *testing.T) {
	t.Parallel()
	root := product(t)
	word := filepath.Join(root, ".verilex", "words", "store-open", "run")
	write(t, word, strings.Replace(read(t, word), `result("pass"`, `import os
if "01-healthy-store-open" in Path(os.environ["VERILEX_EVIDENCE"]).parts:
    result("blocked", detail="a process the word started did not stop")
result("pass"`, 1), 0755)
	for range 2 {
		equal(t, verilex(t, root, nil, "run", chain).code, 0)
	}
	done := verilex(t, root, nil, "onboard", "store-open")
	equal(t, done.code, 2)
	if !strings.HasPrefix(done.stdout, "inconclusive store-open: trial healthy store-open was inconclusive: store-open: a process the word started did not stop\n") {
		t.Fatalf("onboard: %d\n%s%s", done.code, done.stdout, done.stderr)
	}
	if fileExists(filepath.Join(result(t, done).Record, "trials", "01-healthy-store-open-alone")) {
		t.Error("the trial of a word that reported blocked ran again alone")
	}
}

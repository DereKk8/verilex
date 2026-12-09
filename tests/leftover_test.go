package tests

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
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

// lateSecretInKeptLaunch keeps a run, continues it, and lets the process launch left behind
// write a token into the kept run's launch evidence. It returns the environment, the kept run
// and the run that continued it.
func lateSecretInKeptLaunch(t *testing.T, root string) (map[string]string, string, string) {
	t.Helper()
	env := launchLeaves(t, root)
	admitted(t, root, "store-open", "item-stored")
	kept := keptRun(t, verilex(t, root, env, "run", "--keep", "store-open"))
	continued := keptRun(t, verilex(t, root, env, "run", "--continue", kept, "--keep", "store-open | item-stored apple"))
	write(t, filepath.Join(env["LEFTOVER_OUT"], "go"), "", 0600)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && !fileExists(filepath.Join(env["LEFTOVER_OUT"], "wrote")); time.Sleep(20 * time.Millisecond) {
	}
	return env, kept, continued
}

// keptLaunchLog is the kept run's launch log, which holds the late secret.
func keptLaunchLog(t *testing.T, root, kept string) string {
	t.Helper()
	return filepath.Join(recordOf(t, root, kept).Frame[0].Evidence, "stdout")
}

// redactedOnly fails unless the interrupted cleanup redacted the late secret in the kept run's
// launch log, so that a retry can no longer find it there.
func redactedOnly(t *testing.T, root, kept string) {
	t.Helper()
	if launch := read(t, keptLaunchLog(t, root, kept)); strings.Contains(launch, "ghp_") || !strings.Contains(launch, "[redacted]") {
		t.Fatalf("the interrupted cleanup did not redact the late secret: %q", launch)
	}
}

// retriedCleanupIsInconclusive retries the cleanup of the continued run after an interrupted
// one, and expects the leak the interrupted one found to keep the run inconclusive and stay
// attributed to the kept run's launch frame step.
func retriedCleanupIsInconclusive(t *testing.T, root string, env map[string]string, kept, continued string) {
	t.Helper()
	done := verilex(t, root, env, "cleanup", continued)
	equal(t, done, output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence stdout\n", ""})
	equal(t, verilex(t, root, nil, "runs").stdout, strings.Join(slices.Sorted(slices.Values([]string{
		kept + "  green  cleanup=continued  store-open",
		continued + "  inconclusive  cleanup=done  store-open | item-stored apple",
	})), "\n")+"\n")
	equal(t, recordOf(t, root, kept).Frame[0].Cause(), "secret pattern in evidence stdout")
	redactedOnly(t, root, kept)
}

// A cleanup killed after it redacted a late secret in a kept run's evidence, while it still scans
// a long teardown log, leaves the run inconclusive once a retry finishes it. Issue #125.
func TestRetriedCleanupAfterKillKeepsLateSecret(t *testing.T) {
	root := product(t)
	env, kept, continued := lateSecretInKeptLaunch(t, root)
	appendTo(t, filepath.Join(root, ".verilex", "frame", "cleanup"), "import sys\nsys.stdout.write((\"teardown \" * 100 + \"\\n\") * 50000)\n")
	launch := keptLaunchLog(t, root, kept)
	cleanup := start(t, root, env, "cleanup", continued)
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(readOptional(launch), "[redacted]"); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("cleanup never redacted the late secret")
		}
	}
	if err := cleanup.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if killed := cleanup.wait(t); killed.code != -1 {
		t.Fatalf("cleanup finished before it was killed: %+v", killed)
	}
	redactedOnly(t, root, kept)
	retriedCleanupIsInconclusive(t, root, env, kept, continued)
}

// A cleanup killed after it redacted a late secret, while its own run directory was moved away
// by the project's cleanup frame step, leaves the run inconclusive once the directory is back and
// a retry finishes it: the hold saves the leak through the run directory's handle, wherever the
// directory went. Zero-trust review of #178 (S2).
func TestRetriedCleanupAfterKillWithMovedRunDirectoryKeepsLateSecret(t *testing.T) {
	root := product(t)
	env, kept, continued := lateSecretInKeptLaunch(t, root)
	marker := filepath.Join(root, "move-run")
	appendTo(t, filepath.Join(root, ".verilex", "frame", "cleanup"), `import os
if os.path.exists(os.path.join(os.environ["VERILEX_PROJECT_ROOT"], "move-run")):
    run = os.path.dirname(os.environ["VERILEX_EVIDENCE"])
    os.rename(run, run + ".away")
`)
	write(t, marker, "", 0600)
	// A long clean log in the kept run's doctor evidence keeps the rescan busy after it redacted
	// the launch log and before it saves the kept run's record, so the kill lands in between.
	write(t, filepath.Join(recordOf(t, root, kept).Frame[1].Evidence, "long.log"), strings.Repeat("clean line "+strings.Repeat("x", 89)+"\n", 600000), 0600)
	dir := recordOf(t, root, continued).Dir
	launch := keptLaunchLog(t, root, kept)
	cleanup := start(t, root, env, "cleanup", continued)
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(readOptional(launch), "[redacted]"); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("cleanup never redacted the late secret")
		}
	}
	if err := cleanup.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if killed := cleanup.wait(t); killed.code != -1 {
		t.Fatalf("cleanup finished before it was killed: %+v", killed)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".away", dir); err != nil {
		t.Fatal(err)
	}
	redactedOnly(t, root, kept)
	retriedCleanupIsInconclusive(t, root, env, kept, continued)
}

// A cleanup that cannot save the kept run's record after it redacted a late secret there, as on
// a full disk, leaves the run inconclusive once a retry finishes it. Issue #125.
func TestRetriedCleanupAfterSaveErrorKeepsLateSecret(t *testing.T) {
	root := product(t)
	env, kept, continued := lateSecretInKeptLaunch(t, root)
	if failed := verilex(t, root, failingSave(t, env, recordOf(t, root, kept).Dir), "cleanup", continued); failed.code != 2 || !strings.Contains(failed.stderr, injectedSaveFault) {
		t.Fatalf("cleanup did not fail on the kept run's record: %+v", failed)
	}
	redactedOnly(t, root, kept)
	retriedCleanupIsInconclusive(t, root, env, kept, continued)
}

// A cleanup that cannot scan a later frame step of the kept run, after it redacted a late secret
// in an earlier one, leaves the run inconclusive once the evidence is back and a retry finishes
// it. Issue #125 (A7).
func TestRetriedCleanupAfterScanErrorKeepsLateSecret(t *testing.T) {
	root := product(t)
	env, kept, continued := lateSecretInKeptLaunch(t, root)
	frames := recordOf(t, root, kept).Frame
	if len(frames) < 2 {
		t.Fatalf("the kept run has no frame step after launch: %+v", frames)
	}
	later := frames[1].Evidence
	if err := os.Rename(later, later+".away"); err != nil {
		t.Fatal(err)
	}
	if failed := verilex(t, root, env, "cleanup", continued); failed.code != 2 {
		t.Fatalf("cleanup did not fail on the missing evidence: %+v", failed)
	}
	if err := os.Rename(later+".away", later); err != nil {
		t.Fatal(err)
	}
	redactedOnly(t, root, kept)
	retriedCleanupIsInconclusive(t, root, env, kept, continued)
}

// A cleanup that cannot save the continued run's record, here because a permission is denied,
// stops before it redacts anything, so a retry still finds the late secret and the run ends
// inconclusive. Issue #125.
func TestRetriedCleanupAfterSaveErrorOnContinuedRunFindsLateSecret(t *testing.T) {
	root := product(t)
	env, kept, continued := lateSecretInKeptLaunch(t, root)
	failed := verilex(t, root, failingSave(t, env, recordOf(t, root, continued).Dir), "cleanup", continued)
	equal(t, failed.code, 2)
	contains(t, failed.stderr, injectedSaveFault)
	contains(t, read(t, keptLaunchLog(t, root, kept)), "ghp_")
	retriedCleanupIsInconclusive(t, root, env, kept, continued)
}

// A run that continues a kept run whose cleanup was interrupted after it held a late secret, on
// an instance that cleanup left standing, ends inconclusive at its own cleanup: the secret the
// interrupted cleanup redacted is still found on the record that held it. Issue #125.
func TestCleanupOfRunContinuingAnInterruptedCleanupKeepsLateSecret(t *testing.T) {
	root := product(t)
	env, kept, continued := lateSecretInKeptLaunch(t, root)
	owner := filepath.Join(storeOf(root, kept), "owner")
	write(t, owner, "someone else\n", 0o600)
	if failed := verilex(t, root, failingSave(t, env, recordOf(t, root, kept).Dir), "cleanup", continued); failed.code != 2 || !strings.Contains(failed.stderr, injectedSaveFault) {
		t.Fatalf("cleanup did not fail on the kept run's record: %+v", failed)
	}
	write(t, owner, kept+"\n", 0o600)
	redactedOnly(t, root, kept)
	last := keptRun(t, verilex(t, root, env, "run", "--continue", continued, "--keep", "store-open | item-stored apple | item-stored pear"))
	done := verilex(t, root, env, "cleanup", last)
	equal(t, done, output{2, "cleanup: done; " + last + " is now inconclusive: secret pattern in evidence stdout\n", ""})
	equal(t, recordOf(t, root, kept).Frame[0].Cause(), "secret pattern in evidence stdout")
}

// A cleanup by an older verilex recorded a late leak on the kept run's launch frame step after it
// redacted the secret, and then failed to save the run it cleaned up. This verilex's retry of
// that cleanup leaves the run inconclusive: the cause recorded on the passing frame step counts
// as found. The test leaves the kept run's record and launch log as that older cleanup left them,
// by editing them, so it needs no older build. Issue #125 (S1).
func TestRetriedCleanupAfterOlderCleanupKeepsRecordedLeak(t *testing.T) {
	root := product(t)
	env, kept, continued := lateSecretInKeptLaunch(t, root)
	log := keptLaunchLog(t, root, kept)
	write(t, log, regexp.MustCompile(`ghp_A{36}`).ReplaceAllString(read(t, log), "[redacted]"), 0o600)
	path := filepath.Join(recordOf(t, root, kept).Dir, "run.json")
	var record map[string]any
	if err := json.Unmarshal([]byte(read(t, path)), &record); err != nil {
		t.Fatal(err)
	}
	launch := record["frame"].([]any)[0].(map[string]any)
	equal(t, launch["step"], any("launch"))
	equal(t, launch["exit"], any(float64(0)))
	launch["leak"] = "stdout"
	saved, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(saved)+"\n", 0o600)
	equal(t, recordOf(t, root, kept).Frame[0].Cause(), "secret pattern in evidence stdout")
	equal(t, recordOf(t, root, continued).Late, "")
	redactedOnly(t, root, kept)
	// When a retry recognizes the leak stored on the kept launch frame and then fails to scan a
	// later kept frame step, the continued run must already be saved inconclusive. Issue #140.
	later := recordOf(t, root, kept).Frame[1].Evidence
	if err := os.Rename(later, later+".away"); err != nil {
		t.Fatal(err)
	}
	if failed := verilex(t, root, env, "cleanup", continued); failed.code != 2 {
		t.Fatalf("retry did not fail on the missing kept frame: %+v", failed)
	}
	if runs := verilex(t, root, nil, "runs").stdout; !strings.Contains(runs, continued+"  inconclusive  cleanup=kept") {
		t.Fatalf("stored leak was not held before the next kept frame failed to scan:\n%s", runs)
	}
	equal(t, recordOf(t, root, continued).Late, "secret pattern in evidence stdout")
	if err := os.Rename(later+".away", later); err != nil {
		t.Fatal(err)
	}
	retriedCleanupIsInconclusive(t, root, env, kept, continued)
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

// A kept run whose doctor printed a secret while it ran reported that leak itself. A run that
// continues its instance with clean evidence ends green at cleanup: the cause recorded on the
// kept run's frame step is not a late leak of the continuing run.
func TestCleanupOfRunContinuingAKeptRunsOwnFrameLeakStaysGreen(t *testing.T) {
	root := product(t)
	doctor := filepath.Join(root, ".verilex", "frame", "doctor")
	mark := filepath.Join(t.TempDir(), "leak")
	write(t, doctor, strings.Replace(read(t, doctor), "from pathlib import Path\n", "from pathlib import Path\nif os.path.exists("+strconv.Quote(mark)+"): print(\"token ghp_\" + \"A\" * 36)\n", 1), 0o755)
	admitted(t, root, "store-open", "item-stored")
	write(t, mark, "", 0o600)
	first := verilex(t, root, nil, "run", "--keep", "store-open")
	_, id, found := strings.Cut(first.stdout, "kept: tear down with `verilex cleanup ")
	if first.code != 2 || !found {
		t.Fatalf("the kept run did not report its doctor's leak: %+v", first)
	}
	kept := strings.TrimSuffix(strings.TrimSpace(id), "`")
	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}
	equal(t, recordOf(t, root, kept).Frame[1].Cause(), "secret pattern in evidence stdout")
	continued := keptRun(t, verilex(t, root, nil, "run", "--continue", kept, "--keep", "store-open | item-stored apple"))
	equal(t, verilex(t, root, nil, "cleanup", continued), output{0, "cleanup: done\n", ""})
	if runs := verilex(t, root, nil, "runs").stdout; !strings.Contains(runs, continued+"  green  cleanup=done") {
		t.Fatalf("the continuing run is not green:\n%s", runs)
	}
}

// A cleanup of a run continuing a kept run whose own doctor leaked, that fails after it created
// its frame-cleanup evidence, is not taken for an older verilex's cleanup when it is retried: the
// kept run's own leak stays its own, so the continuing run still ends green.
func TestRetriedCleanupOfRunContinuingAKeptRunsOwnFrameLeakStaysGreen(t *testing.T) {
	root := product(t)
	doctor := filepath.Join(root, ".verilex", "frame", "doctor")
	mark := filepath.Join(t.TempDir(), "leak")
	write(t, doctor, strings.Replace(read(t, doctor), "from pathlib import Path\n", "from pathlib import Path\nif os.path.exists("+strconv.Quote(mark)+"): print(\"token ghp_\" + \"A\" * 36)\n", 1), 0o755)
	admitted(t, root, "store-open", "item-stored")
	write(t, mark, "", 0o600)
	first := verilex(t, root, nil, "run", "--keep", "store-open")
	_, id, found := strings.Cut(first.stdout, "kept: tear down with `verilex cleanup ")
	if first.code != 2 || !found {
		t.Fatalf("the kept run did not report its doctor's leak: %+v", first)
	}
	kept := strings.TrimSuffix(strings.TrimSpace(id), "`")
	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}
	continued := keptRun(t, verilex(t, root, nil, "run", "--continue", kept, "--keep", "store-open | item-stored apple"))
	launch := recordOf(t, root, kept).Frame[0].Evidence
	if err := os.Rename(launch, launch+".away"); err != nil {
		t.Fatal(err)
	}
	if failed := verilex(t, root, nil, "cleanup", continued); failed.code != 2 || !strings.Contains(failed.stderr, "frame-launch") {
		t.Fatalf("cleanup did not fail on the missing launch evidence: %+v", failed)
	}
	if _, err := os.Stat(filepath.Join(recordOf(t, root, continued).Dir, "frame-cleanup")); err != nil {
		t.Fatalf("the failed cleanup left no frame-cleanup evidence: %v", err)
	}
	if err := os.Rename(launch+".away", launch); err != nil {
		t.Fatal(err)
	}
	equal(t, verilex(t, root, nil, "cleanup", continued), output{0, "cleanup: done\n", ""})
	if runs := verilex(t, root, nil, "runs").stdout; !strings.Contains(runs, continued+"  green  cleanup=done") {
		t.Fatalf("the continuing run is not green:\n%s", runs)
	}
}

// A cleanup that first finds a late leak for a continued run that was already inconclusive reports
// the inconclusive line and exits 2, whereas cleaning up an already-inconclusive run with no late
// leak still prints plain cleanup: done and exits 0. Issue #140.
func TestCleanupReportsNewLateLeakOnAlreadyInconclusiveRun(t *testing.T) {
	setup := func(t *testing.T) (string, string, string) {
		t.Helper()
		root := product(t)
		doctor := filepath.Join(root, ".verilex", "frame", "doctor")
		mark := filepath.Join(t.TempDir(), "leak")
		write(t, doctor, strings.Replace(read(t, doctor), "from pathlib import Path\n", "from pathlib import Path\nif os.path.exists("+strconv.Quote(mark)+"): print(\"token ghp_\" + \"A\" * 36)\n", 1), 0o755)
		admitted(t, root, "store-open", "item-stored")
		kept := keptRun(t, verilex(t, root, nil, "run", "--keep", "store-open"))
		write(t, mark, "", 0o600)
		second := verilex(t, root, nil, "run", "--continue", kept, "--keep", "store-open | item-stored apple")
		_, id, found := strings.Cut(second.stdout, "kept: tear down with `verilex cleanup ")
		if second.code != 2 || !found {
			t.Fatalf("the continued run did not report its doctor's leak: %+v", second)
		}
		continued := strings.TrimSuffix(strings.TrimSpace(id), "`")
		if err := os.Remove(mark); err != nil {
			t.Fatal(err)
		}
		return root, kept, continued
	}

	t.Run("with late leak", func(t *testing.T) {
		root, kept, continued := setup(t)
		appendTo(t, keptLaunchLog(t, root, kept), "late ghp_"+strings.Repeat("B", 36)+"\n")
		done := verilex(t, root, nil, "cleanup", continued)
		redactedOnly(t, root, kept)
		equal(t, recordOf(t, root, continued).Late, "secret pattern in evidence stdout")
		equal(t, done, output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence stdout\n", ""})
	})

	t.Run("without late leak", func(t *testing.T) {
		root, _, continued := setup(t)
		equal(t, verilex(t, root, nil, "cleanup", continued), output{0, "cleanup: done\n", ""})
		equal(t, recordOf(t, root, continued).Late, "")
	})
}

// A retried cleanup that finds a second, newly readable leak names that leak in its inconclusive
// line and records it on the frame step. Issue #140 (S3).
func TestRetriedCleanupReportsSecondLeakFoundOnRetry(t *testing.T) {
	root := product(t)
	env, kept, continued := lateSecretInKeptLaunch(t, root)
	if failed := verilex(t, root, failingSave(t, env, recordOf(t, root, kept).Dir), "cleanup", continued); failed.code != 2 || !strings.Contains(failed.stderr, injectedSaveFault) {
		t.Fatalf("cleanup did not fail on the kept run's record: %+v", failed)
	}
	redactedOnly(t, root, kept)
	secondLog := filepath.Join(recordOf(t, root, kept).Frame[0].Evidence, "second.log")
	write(t, secondLog, "late ghp_"+strings.Repeat("B", 36)+"\n", 0o600)
	done := verilex(t, root, env, "cleanup", continued)
	equal(t, done, output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence second.log\n", ""})
	if data := read(t, secondLog); strings.Contains(data, "ghp_") || !strings.Contains(data, "[redacted]") {
		t.Fatalf("second.log was not redacted: %q", data)
	}
	equal(t, recordOf(t, root, kept).Frame[0].Cause(), "secret pattern in evidence second.log")
}

// Cleanup holds a late leak before renaming a file whose name holds a secret (m5) or replacing a
// symlink whose target holds a secret (m6), so when the hold fails the evidence is left untouched
// and a retry still finds the leak. Issue #140 (B1).
func TestRetriedCleanupHoldsRenamedSecretAndReplacedLink(t *testing.T) {
	t.Run("renamed name", func(t *testing.T) {
		root := product(t)
		admitted(t, root, "store-open", "item-stored")
		kept := keptRun(t, verilex(t, root, nil, "run", "--keep", "store-open"))
		continued := keptRun(t, verilex(t, root, nil, "run", "--continue", kept, "--keep", "store-open | item-stored apple"))
		launchDir := recordOf(t, root, kept).Frame[0].Evidence
		secretName := "late-ghp_" + strings.Repeat("A", 36) + ".log"
		secretPath := filepath.Join(launchDir, secretName)
		write(t, secretPath, "clean\n", 0o600)
		failed := verilex(t, root, failingSave(t, nil, recordOf(t, root, continued).Dir), "cleanup", continued)
		equal(t, failed.code, 2)
		contains(t, failed.stderr, injectedSaveFault)
		if _, err := os.Lstat(secretPath); err != nil {
			t.Fatalf("file was renamed although the hold failed: %v", err)
		}
		done := verilex(t, root, nil, "cleanup", continued)
		equal(t, done, output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence late-[redacted].log\n", ""})
		if _, err := os.Lstat(filepath.Join(launchDir, "late-[redacted].log")); err != nil {
			t.Fatalf("file was not renamed on retry: %v", err)
		}
		equal(t, recordOf(t, root, kept).Frame[0].Cause(), "secret pattern in evidence late-[redacted].log")
	})

	t.Run("replaced link", func(t *testing.T) {
		root := product(t)
		admitted(t, root, "store-open", "item-stored")
		kept := keptRun(t, verilex(t, root, nil, "run", "--keep", "store-open"))
		continued := keptRun(t, verilex(t, root, nil, "run", "--continue", kept, "--keep", "store-open | item-stored apple"))
		launchDir := recordOf(t, root, kept).Frame[0].Evidence
		secretTarget := "/nonexistent/ghp_" + strings.Repeat("A", 36)
		link := filepath.Join(launchDir, "late-link")
		if err := os.Symlink(secretTarget, link); err != nil {
			t.Fatal(err)
		}
		failed := verilex(t, root, failingSave(t, nil, recordOf(t, root, continued).Dir), "cleanup", continued)
		equal(t, failed.code, 2)
		contains(t, failed.stderr, injectedSaveFault)
		if target, err := os.Readlink(link); err != nil || target != secretTarget {
			t.Fatalf("symlink changed although the hold failed: target=%q err=%v", target, err)
		}
		done := verilex(t, root, nil, "cleanup", continued)
		equal(t, done, output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence late-link\n", ""})
		equal(t, read(t, link), "[redacted]")
		equal(t, recordOf(t, root, kept).Frame[0].Cause(), "secret pattern in evidence late-link")
	})
}

// A cleanup killed after it redacted a secret in the cleanup step's own evidence, while it still
// scans a second large file in frame-cleanup, leaves the run inconclusive once a retry (whose own
// teardown prints no secret) finishes it. Issue #140 (B1 m7).
func TestRetriedCleanupAfterKillKeepsCleanupStepsOwnSecret(t *testing.T) {
	root := product(t)
	mark := filepath.Join(t.TempDir(), "leak-once")
	cleanupScript := filepath.Join(root, ".verilex", "frame", "cleanup")
	appendTo(t, cleanupScript, "if os.path.exists("+strconv.Quote(mark)+"):\n"+
		"    os.remove("+strconv.Quote(mark)+")\n"+
		"    print(\"leak ghp_\" + \"A\" * 36)\n"+
		"    Path(os.environ[\"VERILEX_EVIDENCE\"], \"zz-big.log\").write_text((\"teardown \" * 100 + \"\\n\") * 50000)\n")
	admitted(t, root, "store-open")
	kept := keptRun(t, verilex(t, root, nil, "run", "--keep", "store-open"))
	write(t, mark, "", 0o600)
	cleanupLog := filepath.Join(recordOf(t, root, kept).Dir, "frame-cleanup", "stdout")
	proc := start(t, root, nil, "cleanup", kept)
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(readOptional(cleanupLog), "[redacted]"); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("cleanup never redacted its own stdout secret")
		}
	}
	if err := proc.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if killed := proc.wait(t); killed.code != -1 {
		t.Fatalf("cleanup finished before it was killed: %+v", killed)
	}
	done := verilex(t, root, nil, "cleanup", kept)
	equal(t, done, output{2, "cleanup: done; " + kept + " is now inconclusive: secret pattern in evidence stdout\n", ""})
	equal(t, verilex(t, root, nil, "runs").stdout, kept+"  inconclusive  cleanup=done  store-open\n")
	frames := recordOf(t, root, kept).Frame
	equal(t, frames[len(frames)-1].Step, "cleanup")
	equal(t, frames[len(frames)-1].Cause(), "secret pattern in evidence stdout")
}

// leaveOlderCleanup leaves the state an older verilex's cleanup leaves when it fails to save the
// continued run: its frame-cleanup evidence, the secret in the kept doctor's log redacted, and
// the leak saved on that failed frame step. It edits them, so it needs no older build.
func leaveOlderCleanup(t *testing.T, root, kept, continued, log string) {
	t.Helper()
	cleanup := filepath.Join(recordOf(t, root, continued).Dir, "frame-cleanup")
	if err := os.MkdirAll(cleanup, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(cleanup, "stdout"), "teardown\n", 0o600)
	write(t, log, regexp.MustCompile(`ghp_[A-Z]{36}`).ReplaceAllString(read(t, log), "[redacted]"), 0o600)
	path := filepath.Join(recordOf(t, root, kept).Dir, "run.json")
	var record map[string]any
	if err := json.Unmarshal([]byte(read(t, path)), &record); err != nil {
		t.Fatal(err)
	}
	doctor := record["frame"].([]any)[1].(map[string]any)
	equal(t, doctor["step"], any("doctor"))
	doctor["leak"] = filepath.Base(log)
	saved, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(saved)+"\n", 0o600)
}

// A cleanup that an older verilex interrupted after it recorded a late leak on a kept frame step
// that had already failed (either from its own leak or from a non-zero exit) must end inconclusive
// when this verilex retries it. Issue #157.
func TestRetriedCleanupAfterOlderCleanupOnFailedFrame(t *testing.T) {
	t.Run("failed frame had own stdout leak and late stderr leak", func(t *testing.T) {
		root := product(t)
		doctor := filepath.Join(root, ".verilex", "frame", "doctor")
		mark := filepath.Join(t.TempDir(), "leak")
		write(t, doctor, strings.Replace(read(t, doctor), "from pathlib import Path\n", "from pathlib import Path\nif os.path.exists("+strconv.Quote(mark)+"): print(\"token ghp_\" + \"A\" * 36)\n", 1), 0o755)
		admitted(t, root, "store-open", "item-stored")
		write(t, mark, "", 0o600)
		first := verilex(t, root, nil, "run", "--keep", "store-open")
		_, id, found := strings.Cut(first.stdout, "kept: tear down with `verilex cleanup ")
		if first.code != 2 || !found {
			t.Fatalf("the kept run did not report its doctor's leak: %+v", first)
		}
		kept := strings.TrimSuffix(strings.TrimSpace(id), "`")
		if err := os.Remove(mark); err != nil {
			t.Fatal(err)
		}
		continued := keptRun(t, verilex(t, root, nil, "run", "--continue", kept, "--keep", "store-open | item-stored apple"))
		log := filepath.Join(recordOf(t, root, kept).Frame[1].Evidence, "stderr")
		appendTo(t, log, "late ghp_"+strings.Repeat("B", 36)+"\n")
		leaveOlderCleanup(t, root, kept, continued, log)
		if data := read(t, log); strings.Contains(data, "ghp_") || !strings.Contains(data, "[redacted]") {
			t.Fatalf("older cleanup did not redact doctor stderr: %q", data)
		}
		equal(t, recordOf(t, root, kept).Frame[1].Cause(), "secret pattern in evidence stderr")
		equal(t, recordOf(t, root, continued).Late, "")
		done := verilex(t, root, nil, "cleanup", continued)
		equal(t, done, output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence stderr\n", ""})
		if runs := verilex(t, root, nil, "runs").stdout; !strings.Contains(runs, continued+"  inconclusive  cleanup=done") {
			t.Fatalf("retry did not end inconclusive:\n%s", runs)
		}
	})

	t.Run("older cleanup after an interrupted cleanup of this verilex", func(t *testing.T) {
		root := product(t)
		doctor := filepath.Join(root, ".verilex", "frame", "doctor")
		mark := filepath.Join(t.TempDir(), "leak")
		write(t, doctor, strings.Replace(read(t, doctor), "from pathlib import Path\n", "from pathlib import Path\nif os.path.exists("+strconv.Quote(mark)+"): print(\"token ghp_\" + \"A\" * 36)\n", 1), 0o755)
		admitted(t, root, "store-open", "item-stored")
		write(t, mark, "", 0o600)
		first := verilex(t, root, nil, "run", "--keep", "store-open")
		_, id, found := strings.Cut(first.stdout, "kept: tear down with `verilex cleanup ")
		if first.code != 2 || !found {
			t.Fatalf("the kept run did not report its doctor's leak: %+v", first)
		}
		kept := strings.TrimSuffix(strings.TrimSpace(id), "`")
		if err := os.Remove(mark); err != nil {
			t.Fatal(err)
		}
		continued := keptRun(t, verilex(t, root, nil, "run", "--continue", kept, "--keep", "store-open | item-stored apple"))
		// This verilex starts the cleanup and fails on the missing launch evidence.
		launch := recordOf(t, root, kept).Frame[0].Evidence
		if err := os.Rename(launch, launch+".away"); err != nil {
			t.Fatal(err)
		}
		if failed := verilex(t, root, nil, "cleanup", continued); failed.code != 2 || !strings.Contains(failed.stderr, "frame-launch") {
			t.Fatalf("cleanup did not fail on the missing launch evidence: %+v", failed)
		}
		if err := os.Rename(launch+".away", launch); err != nil {
			t.Fatal(err)
		}
		// An older verilex then saves a late leak on the failed doctor frame step and fails.
		log := filepath.Join(recordOf(t, root, kept).Frame[1].Evidence, "stderr")
		appendTo(t, log, "late ghp_"+strings.Repeat("B", 36)+"\n")
		leaveOlderCleanup(t, root, kept, continued, log)
		equal(t, recordOf(t, root, kept).Frame[1].Cause(), "secret pattern in evidence stderr")
		done := verilex(t, root, nil, "cleanup", continued)
		equal(t, done, output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence stderr\n", ""})
	})

	t.Run("failed frame exited 1 without leak then late stdout leak", func(t *testing.T) {
		root := product(t)
		doctor := filepath.Join(root, ".verilex", "frame", "doctor")
		mark := filepath.Join(t.TempDir(), "fail")
		write(t, doctor, strings.Replace(read(t, doctor), "from pathlib import Path\n", "from pathlib import Path\nif os.path.exists("+strconv.Quote(mark)+"): sys.exit(1)\n", 1), 0o755)
		admitted(t, root, "store-open", "item-stored")
		write(t, mark, "", 0o600)
		first := verilex(t, root, nil, "run", "--keep", "store-open")
		_, id, found := strings.Cut(first.stdout, "kept: tear down with `verilex cleanup ")
		if first.code != 2 || !found {
			t.Fatalf("the kept run did not fail its doctor: %+v", first)
		}
		kept := strings.TrimSuffix(strings.TrimSpace(id), "`")
		if err := os.Remove(mark); err != nil {
			t.Fatal(err)
		}
		if f := recordOf(t, root, kept).Frame[1]; f.Exit == nil || *f.Exit != 1 || f.Cause() != "" {
			t.Fatalf("kept doctor frame: %+v", f)
		}
		continued := keptRun(t, verilex(t, root, nil, "run", "--continue", kept, "--keep", "store-open | item-stored apple"))
		log := filepath.Join(recordOf(t, root, kept).Frame[1].Evidence, "stdout")
		appendTo(t, log, "late ghp_"+strings.Repeat("A", 36)+"\n")
		leaveOlderCleanup(t, root, kept, continued, log)
		if data := read(t, log); strings.Contains(data, "ghp_") || !strings.Contains(data, "[redacted]") {
			t.Fatalf("older cleanup did not redact doctor stdout: %q", data)
		}
		equal(t, recordOf(t, root, kept).Frame[1].Cause(), "secret pattern in evidence stdout")
		equal(t, recordOf(t, root, continued).Late, "")
		done := verilex(t, root, nil, "cleanup", continued)
		equal(t, done, output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence stdout\n", ""})
		if runs := verilex(t, root, nil, "runs").stdout; !strings.Contains(runs, continued+"  inconclusive  cleanup=done") {
			t.Fatalf("retry did not end inconclusive:\n%s", runs)
		}
	})
}

// injectedSaveFault is the error the test build of verilex gives for a save failingSave blocks.
const injectedSaveFault = "run.json: injected save fault"

// failingSave is env with every record save into dir failing, as on a full disk: no entry a word
// or a test can plant makes a save fail, so the test build of verilex (see TestMain) fails it.
func failingSave(t *testing.T, env map[string]string, dir string) map[string]string {
	t.Helper()
	failing := map[string]string{"VERILEX_FAULT_SAVE": dir}
	for key, value := range env {
		failing[key] = value
	}
	return failing
}

// keptWithOwnDoctorLeak keeps a run whose own doctor printed a secret, so its doctor frame step
// failed with that leak, and continues it with clean evidence.
func keptWithOwnDoctorLeak(t *testing.T, root, stream string) (string, string) {
	t.Helper()
	doctor := filepath.Join(root, ".verilex", "frame", "doctor")
	mark := filepath.Join(t.TempDir(), "leak")
	write(t, doctor, strings.Replace(read(t, doctor), "from pathlib import Path\n", "from pathlib import Path\nif os.path.exists("+strconv.Quote(mark)+"): print(\"token ghp_\" + \"A\" * 36, file=sys."+stream+")\n", 1), 0o755)
	admitted(t, root, "store-open", "item-stored")
	write(t, mark, "", 0o600)
	first := verilex(t, root, nil, "run", "--keep", "store-open")
	_, id, found := strings.Cut(first.stdout, "kept: tear down with `verilex cleanup ")
	if first.code != 2 || !found {
		t.Fatalf("the kept run did not report its doctor's leak: %+v", first)
	}
	kept := strings.TrimSuffix(strings.TrimSpace(id), "`")
	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}
	return kept, keptRun(t, verilex(t, root, nil, "run", "--continue", kept, "--keep", "store-open | item-stored apple"))
}

// failCleanupOnMissingLaunch runs a cleanup of run that fails after its teardown, because the
// kept run's launch evidence is missing, and puts that evidence back.
func failCleanupOnMissingLaunch(t *testing.T, root, kept, run string) {
	t.Helper()
	launch := recordOf(t, root, kept).Frame[0].Evidence
	if err := os.Rename(launch, launch+".away"); err != nil {
		t.Fatal(err)
	}
	if failed := verilex(t, root, nil, "cleanup", run); failed.code != 2 || !strings.Contains(failed.stderr, "frame-launch") {
		t.Fatalf("cleanup did not fail on the missing launch evidence: %+v", failed)
	}
	if err := os.Rename(launch+".away", launch); err != nil {
		t.Fatal(err)
	}
}

// This verilex's cleanup fails, then an older verilex's cleanup redacts a late secret in the same
// log that already held the kept doctor's own leak, saves the same cause and fails. The stored
// cause looks known, but the evidence changed since, so the retry ends inconclusive. Issue #168 (S1).
func TestRetriedCleanupAfterOlderCleanupInTheSameEntry(t *testing.T) {
	for _, stream := range []string{"stdout", "stderr"} {
		t.Run(stream, func(t *testing.T) {
			root := product(t)
			kept, continued := keptWithOwnDoctorLeak(t, root, stream)
			equal(t, recordOf(t, root, kept).Frame[1].Cause(), "secret pattern in evidence "+stream)
			failCleanupOnMissingLaunch(t, root, kept, continued)
			log := filepath.Join(recordOf(t, root, kept).Frame[1].Evidence, stream)
			appendTo(t, log, "late ghp_"+strings.Repeat("B", 36)+"\n")
			leaveOlderCleanup(t, root, kept, continued, log)
			done := verilex(t, root, nil, "cleanup", continued)
			equal(t, done, output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence " + stream + "\n", ""})
			contains(t, verilex(t, root, nil, "runs").stdout, continued+"  inconclusive  cleanup=done")
		})
	}
}

// A cleanup whose teardown printed a secret once, and that failed before it scanned its own
// evidence, ends the run inconclusive on retry, although the retry's teardown prints nothing and
// rewrites that evidence. Issue #168 (S2).
func TestRetriedCleanupKeepsTeardownSecretItNeverScanned(t *testing.T) {
	root := product(t)
	mark := filepath.Join(t.TempDir(), "leak-once")
	appendTo(t, filepath.Join(root, ".verilex", "frame", "cleanup"), "if os.path.exists("+strconv.Quote(mark)+"):\n"+
		"    os.remove("+strconv.Quote(mark)+")\n"+
		"    print(\"leak ghp_\" + \"A\" * 36)\n")
	admitted(t, root, "store-open")
	kept := keptRun(t, verilex(t, root, nil, "run", "--keep", "store-open"))
	write(t, mark, "", 0o600)
	failCleanupOnMissingLaunch(t, root, kept, kept)
	contains(t, read(t, filepath.Join(recordOf(t, root, kept).Dir, "frame-cleanup", "stdout")), "ghp_")
	done := verilex(t, root, nil, "cleanup", kept)
	equal(t, done, output{2, "cleanup: done; " + kept + " is now inconclusive: secret pattern in evidence stdout\n", ""})
	equal(t, verilex(t, root, nil, "runs").stdout, kept+"  inconclusive  cleanup=done  store-open\n")
}

// A retry that recognizes a leak an older cleanup saved on a kept frame step, and then cannot scan
// that frame step's own evidence, already leaves the continued run inconclusive. Issue #168 (S3).
func TestRetriedCleanupHoldsStoredLeakBeforeItsOwnScanFails(t *testing.T) {
	root := product(t)
	env, kept, continued := lateSecretInKeptLaunch(t, root)
	log := keptLaunchLog(t, root, kept)
	write(t, log, regexp.MustCompile(`ghp_A{36}`).ReplaceAllString(read(t, log), "[redacted]"), 0o600)
	path := filepath.Join(recordOf(t, root, kept).Dir, "run.json")
	var record map[string]any
	if err := json.Unmarshal([]byte(read(t, path)), &record); err != nil {
		t.Fatal(err)
	}
	record["frame"].([]any)[0].(map[string]any)["leak"] = "stdout"
	saved, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(saved)+"\n", 0o600)
	launch := recordOf(t, root, kept).Frame[0].Evidence
	if err := os.Rename(launch, launch+".away"); err != nil {
		t.Fatal(err)
	}
	if failed := verilex(t, root, env, "cleanup", continued); failed.code != 2 {
		t.Fatalf("cleanup did not fail on the missing launch evidence: %+v", failed)
	}
	contains(t, verilex(t, root, nil, "runs").stdout, continued+"  inconclusive  cleanup=kept")
	if err := os.Rename(launch+".away", launch); err != nil {
		t.Fatal(err)
	}
	equal(t, verilex(t, root, env, "cleanup", continued), output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence stdout\n", ""})
}

// A retry after a held launch leak that finds a new leak in a later frame step names the new
// leak. Issue #168 (S4).
func TestRetriedCleanupNamesNewLeakInLaterFrame(t *testing.T) {
	root := product(t)
	env, kept, continued := lateSecretInKeptLaunch(t, root)
	if failed := verilex(t, root, failingSave(t, env, recordOf(t, root, kept).Dir), "cleanup", continued); failed.code != 2 || !strings.Contains(failed.stderr, injectedSaveFault) {
		t.Fatalf("cleanup did not fail on the kept run's record: %+v", failed)
	}
	write(t, filepath.Join(recordOf(t, root, kept).Frame[1].Evidence, "second.log"), "late ghp_"+strings.Repeat("B", 36)+"\n", 0o600)
	equal(t, verilex(t, root, env, "cleanup", continued), output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence second.log\n", ""})
	frames := recordOf(t, root, kept).Frame
	equal(t, frames[0].Cause(), "secret pattern in evidence stdout")
	equal(t, frames[1].Cause(), "secret pattern in evidence second.log")
}

// A retry keeps the newer leak an interrupted attempt saved on a kept frame step, not the older
// one the first attempt held for that frame step. The test leaves the second attempt's state by
// editing the kept run's record and evidence. Issue #168 (S5).
func TestRetriedCleanupKeepsNewerFrameLeak(t *testing.T) {
	root := product(t)
	env, kept, continued := lateSecretInKeptLaunch(t, root)
	if failed := verilex(t, root, failingSave(t, env, recordOf(t, root, kept).Dir), "cleanup", continued); failed.code != 2 || !strings.Contains(failed.stderr, injectedSaveFault) {
		t.Fatalf("the first cleanup did not fail on the kept run's record: %+v", failed)
	}
	write(t, filepath.Join(recordOf(t, root, kept).Frame[0].Evidence, "second.log"), "late [redacted]\n", 0o600)
	path := filepath.Join(recordOf(t, root, kept).Dir, "run.json")
	var record map[string]any
	if err := json.Unmarshal([]byte(read(t, path)), &record); err != nil {
		t.Fatal(err)
	}
	record["frame"].([]any)[0].(map[string]any)["leak"] = "second.log"
	saved, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(saved)+"\n", 0o600)
	if done := verilex(t, root, env, "cleanup", continued); done.code != 2 {
		t.Fatalf("the retry is not inconclusive: %+v", done)
	}
	equal(t, recordOf(t, root, kept).Frame[0].Cause(), "secret pattern in evidence second.log")
}

// A cleanup that cannot read a kept run's record fails before its teardown, so a retry once the
// record is readable again still knows the kept run's own leak and ends a clean run green.
// Issue #168 (S6).
func TestCleanupThatCannotReadKeptRecordFailsBeforeTeardown(t *testing.T) {
	root := product(t)
	kept, continued := keptWithOwnDoctorLeak(t, root, "stdout")
	path := filepath.Join(recordOf(t, root, kept).Dir, "run.json")
	if err := os.Rename(path, path+".away"); err != nil {
		t.Fatal(err)
	}
	if failed := verilex(t, root, nil, "cleanup", continued); failed.code != 2 || !strings.Contains(failed.stderr, "run.json") {
		t.Fatalf("cleanup did not fail on the unreadable kept record: %+v", failed)
	}
	if _, err := os.Lstat(filepath.Join(recordOf(t, root, continued).Dir, "frame-cleanup")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("cleanup tore down before it read the kept record: %v", err)
	}
	if err := os.Rename(path+".away", path); err != nil {
		t.Fatal(err)
	}
	equal(t, verilex(t, root, nil, "cleanup", continued), output{0, "cleanup: done\n", ""})
	contains(t, verilex(t, root, nil, "runs").stdout, continued+"  green  cleanup=done")
}

// A leftover rewrites the kept doctor's leaked log with a fresh secret after this verilex's
// cleanup failed, and an older verilex's cleanup redacts it back to the same bytes and fails.
// The log's content matches what the first cleanup knew, but it was rewritten, so the retry
// ends inconclusive. Issue #176 (S1, A1).
func TestRetriedCleanupAfterOlderRedactionRestoredTheBytes(t *testing.T) {
	root := product(t)
	kept, continued := keptWithOwnDoctorLeak(t, root, "stdout")
	failCleanupOnMissingLaunch(t, root, kept, continued)
	log := filepath.Join(recordOf(t, root, kept).Frame[1].Evidence, "stdout")
	before := read(t, log)
	contains(t, before, "[redacted]")
	info, err := os.Stat(log)
	if err != nil {
		t.Fatal(err)
	}
	// File times can be coarse: let the clock move past the log's time before the rewrites.
	for time.Since(info.ModTime()) < 20*time.Millisecond {
		time.Sleep(5 * time.Millisecond)
	}
	write(t, log, strings.Replace(before, "[redacted]", "ghp_"+strings.Repeat("B", 36), 1), 0o600)
	leaveOlderCleanup(t, root, kept, continued, log)
	equal(t, read(t, log), before)
	done := verilex(t, root, nil, "cleanup", continued)
	equal(t, done, output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence stdout\n", ""})
	contains(t, verilex(t, root, nil, "runs").stdout, continued+"  inconclusive  cleanup=done")
}

// An older verilex's cleanup redacted a secret its own teardown printed and failed to save the
// run. Its marker is the only trace, so the retry ends inconclusive and records no pass a plan
// could skip on. Issue #176 (S2, A2).
func TestRetriedCleanupAfterOlderCleanupRedactedItsTeardownLeak(t *testing.T) {
	root := product(t)
	admitted(t, root, "store-open")
	kept := keptRun(t, verilex(t, root, nil, "run", "--keep", "store-open"))
	cleanup := filepath.Join(recordOf(t, root, kept).Dir, "frame-cleanup")
	if err := os.MkdirAll(cleanup, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(cleanup, "stdout"), "teardown [redacted]\n", 0o600)
	done := verilex(t, root, nil, "cleanup", kept)
	equal(t, done, output{2, "cleanup: done; " + kept + " is now inconclusive: secret pattern in evidence stdout\n", ""})
	equal(t, verilex(t, root, nil, "runs").stdout, kept+"  inconclusive  cleanup=done  store-open\n")
	if plan := verilex(t, root, nil, "plan", "store-open"); strings.Contains(plan.stdout, "skip  store-open") {
		t.Fatalf("a plan skips on the inconclusive run:\n%s", plan.stdout)
	}
}

// The first cleanup's teardown leaves a file another user owns, as a container's root would, and
// the cleanup fails before it scans its own evidence. The retry cannot read that file and its
// teardown removes it, so the retry ends inconclusive instead of green. Issue #176 (S3, A4).
func TestRetriedCleanupKeepsTeardownFileItCouldNotRead(t *testing.T) {
	otherUser(t)
	root := product(t)
	mark := filepath.Join(t.TempDir(), "leak-once")
	appendTo(t, filepath.Join(root, ".verilex", "frame", "cleanup"), "import subprocess\n"+
		"p = os.path.join(os.environ['VERILEX_EVIDENCE'], 'prior.log')\n"+
		"if os.path.exists("+strconv.Quote(mark)+"):\n"+
		"    os.remove("+strconv.Quote(mark)+")\n"+
		"    subprocess.run(['unshare', '--map-auto', '--map-root-user', 'sh', '-c', 'echo fixture > ' + p + '; chown 1:1 ' + p + '; chmod 600 ' + p], check=True)\n"+
		"elif os.path.exists(p):\n"+
		"    os.remove(p)\n")
	admitted(t, root, "store-open")
	kept := keptRun(t, verilex(t, root, nil, "run", "--keep", "store-open"))
	write(t, mark, "", 0o600)
	prior := filepath.Join(recordOf(t, root, kept).Dir, "frame-cleanup", "prior.log")
	t.Cleanup(func() {
		if _, err := os.Lstat(prior); err == nil {
			nsExec(t, "rm", "-f", prior)
		}
	})
	failCleanupOnMissingLaunch(t, root, kept, kept)
	if _, err := os.ReadFile(prior); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("the teardown's file is not another user's: %v", err)
	}
	done := verilex(t, root, nil, "cleanup", kept)
	equal(t, done, output{2, "cleanup: done; " + kept + " is now inconclusive: cannot scan evidence prior.log: permission denied\n", ""})
	if _, err := os.Lstat(prior); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the retry's teardown did not remove the file: %v", err)
	}
	equal(t, verilex(t, root, nil, "runs").stdout, kept+"  inconclusive  cleanup=done  store-open\n")
}

// A retry after a modern cleanup held a newer leak over the cause an older cleanup saved on a
// kept frame step, and then failed to save that kept run, names the newer leak. Issue #176 (S4).
func TestRetriedCleanupKeepsHeldLeakNewerThanStoredCause(t *testing.T) {
	root := product(t)
	env, kept, continued := lateSecretInKeptLaunch(t, root)
	log := keptLaunchLog(t, root, kept)
	write(t, log, regexp.MustCompile(`ghp_A{36}`).ReplaceAllString(read(t, log), "[redacted]"), 0o600)
	path := filepath.Join(recordOf(t, root, kept).Dir, "run.json")
	var record map[string]any
	if err := json.Unmarshal([]byte(read(t, path)), &record); err != nil {
		t.Fatal(err)
	}
	record["frame"].([]any)[0].(map[string]any)["leak"] = "stdout"
	saved, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(saved)+"\n", 0o600)
	second := filepath.Join(recordOf(t, root, kept).Frame[0].Evidence, "second.log")
	write(t, second, "late ghp_"+strings.Repeat("B", 36)+"\n", 0o600)
	if failed := verilex(t, root, failingSave(t, env, recordOf(t, root, kept).Dir), "cleanup", continued); failed.code != 2 || !strings.Contains(failed.stderr, injectedSaveFault) {
		t.Fatalf("cleanup did not fail on the kept run's record: %+v", failed)
	}
	contains(t, read(t, second), "[redacted]")
	equal(t, recordOf(t, root, kept).Frame[0].Cause(), "secret pattern in evidence stdout")
	equal(t, verilex(t, root, env, "cleanup", continued), output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence second.log\n", ""})
	equal(t, recordOf(t, root, kept).Frame[0].Cause(), "secret pattern in evidence second.log")
}

// An older verilex's cleanup redacted a late secret in the passing kept launch frame and failed
// before it saved any record. Its marker is the only trace, so the retry ends inconclusive.
func TestRetriedCleanupAfterOlderCleanupRedactedAPassingFrameLeak(t *testing.T) {
	root := product(t)
	env, kept, continued := lateSecretInKeptLaunch(t, root)
	log := keptLaunchLog(t, root, kept)
	contains(t, read(t, log), "ghp_")
	cleanup := filepath.Join(recordOf(t, root, continued).Dir, "frame-cleanup")
	if err := os.MkdirAll(cleanup, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(cleanup, "stdout"), "teardown\n", 0o600)
	write(t, log, regexp.MustCompile(`ghp_[A-Z]{36}`).ReplaceAllString(read(t, log), "[redacted]"), 0o600)
	equal(t, recordOf(t, root, kept).Frame[0].Cause(), "")
	done := verilex(t, root, env, "cleanup", continued)
	equal(t, done, output{2, "cleanup: done; " + continued + " is now inconclusive: secret pattern in evidence stdout\n", ""})
	contains(t, verilex(t, root, nil, "runs").stdout, continued+"  inconclusive  cleanup=done")
}

// A cleanup of a kept run fails after its teardown printed a secret and before it scanned that
// teardown's evidence, and the run is then continued instead of cleaned up again. The continuing
// run's cleanup scans the kept run's teardown evidence, so it ends inconclusive and redacts it.
func TestCleanupOfRunContinuingAFailedCleanupScansItsTeardown(t *testing.T) {
	root := product(t)
	mark := filepath.Join(t.TempDir(), "leak-once")
	appendTo(t, filepath.Join(root, ".verilex", "frame", "cleanup"), "if os.path.exists("+strconv.Quote(mark)+"):\n"+
		"    os.remove("+strconv.Quote(mark)+")\n"+
		"    print('fixture ghp_' + 'A' * 36)\n")
	admitted(t, root, "store-open", "item-stored")
	kept := keptRun(t, verilex(t, root, nil, "run", "--keep", "store-open"))
	write(t, mark, "", 0o600)
	failCleanupOnMissingLaunch(t, root, kept, kept)
	teardown := filepath.Join(recordOf(t, root, kept).Dir, "frame-cleanup", "stdout")
	contains(t, read(t, teardown), "ghp_")
	continued := verilex(t, root, nil, "run", "--continue", kept, "store-open | item-stored apple")
	equal(t, continued.code, 2)
	contains(t, continued.stdout, "secret pattern in evidence stdout")
	if strings.Contains(read(t, teardown), "ghp_") {
		t.Fatalf("the kept run's teardown evidence still holds the secret: %q", read(t, teardown))
	}
}

// The marker an older verilex's cleanup left is found even when it straddles two of the bounded
// reads that look for it. Issue #193 (A7).
func TestRetriedCleanupFindsMarkerAcrossReadChunks(t *testing.T) {
	root := product(t)
	admitted(t, root, "store-open")
	kept := keptRun(t, verilex(t, root, nil, "run", "--keep", "store-open"))
	cleanup := filepath.Join(recordOf(t, root, kept).Dir, "frame-cleanup")
	if err := os.MkdirAll(cleanup, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(cleanup, "teardown.log"), strings.Repeat("x", 64<<10-4)+"[redacted]\n", 0o600)
	done := verilex(t, root, nil, "cleanup", kept)
	equal(t, done, output{2, "cleanup: done; " + kept + " is now inconclusive: secret pattern in evidence teardown.log\n", ""})
}

// An older verilex's cleanup of a kept run redacted a late secret in the run's passing launch
// frame step and failed before it saved the record. Continuing that kept run instead of cleaning
// it up again finds the marker, so the continuation ends inconclusive, not green. Issue #206.
func TestContinuingAKeptRunAfterOlderFailedCleanupFindsItsMarker(t *testing.T) {
	root := product(t)
	admitted(t, root, "store-open", "item-stored")
	kept := keptRun(t, verilex(t, root, nil, "run", "--keep", "store-open"))
	cleanup := filepath.Join(recordOf(t, root, kept).Dir, "frame-cleanup")
	if err := os.MkdirAll(cleanup, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(cleanup, "stdout"), "teardown\n", 0o600)
	appendTo(t, keptLaunchLog(t, root, kept), "late [redacted]\n")
	continued := verilex(t, root, nil, "run", "--continue", kept, "store-open | item-stored apple")
	equal(t, continued.code, 2)
	contains(t, continued.stdout, "secret pattern in evidence stdout")
}

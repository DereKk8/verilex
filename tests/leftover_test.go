package tests

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// leftover is a process a word starts and leaves running. It records its pid, waits until the
// test releases it, and then changes the word's evidence. Its mode says how it leaves the word:
// as a plain background child, in a process group or a session of its own, or as a daemon that
// forks twice so that no process the word started is its parent.
const leftover = `import os, sys, time
mode, action, out = sys.argv[1:4]
if mode == "group":
    os.setpgid(0, 0)
elif mode == "session":
    os.setsid()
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

// A process the word leaves behind ends before verilex reads the word's evidence, however it left
// the word, so it can never change evidence that verilex already judged: the run stays green on
// the evidence it read, the exit file stays, and no token appears after the scan.
func TestWordLeavesNoProcessToChangeItsEvidence(t *testing.T) {
	for _, tc := range []struct{ mode, action string }{
		{"background", "token"},
		{"background", "exit"},
		{"group", "token"},
		{"session", "token"},
		{"daemon", "exit"},
		{"daemon", "token"},
	} {
		t.Run(tc.mode+"-"+tc.action, func(t *testing.T) {
			root := product(t)
			env := startsLeftover(t, root, tc.mode, tc.action, `echo '{"verdict": "pass", "observation": "fine"}'`+"\n")
			done := verilex(t, root, env, "run", "store-open | store-watched")
			equal(t, done.code, 0)
			pid, err := strconv.Atoi(read(t, filepath.Join(env["LEFTOVER_OUT"], "pid")))
			if err != nil {
				t.Fatal(err)
			}
			if !waitGone(pid, 2*time.Second) {
				t.Errorf("process %d that the word started outlived the run", pid)
			}
			// Released, a process that outlived the run changes the evidence at once.
			write(t, filepath.Join(env["LEFTOVER_OUT"], "go"), "", 0600)
			waitGone(pid, 5*time.Second)
			record := lastRun(t, root)
			equal(t, verdicts(record), []string{"green", "green"})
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

// A word that times out also leaves nothing running, even a process in a session of its own.
func TestTimedOutWordLeavesNoProcess(t *testing.T) {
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

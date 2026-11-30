package runner

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// hiddenScript starts a process that leaves its session, hides its environment and writes its
// pid to the file in $1, then waits for the file in $2 for up to 10 s. Its parent waits for the
// pid and ends, so the process becomes a child of verilex.
const hiddenScript = `python3 -c 'import ctypes, os, sys, time
if os.fork() == 0:
    os.setsid()
    ctypes.CDLL(None).prctl(4, 0, 0, 0, 0)
    open(sys.argv[1] + ".tmp", "w").write(str(os.getpid()))
    os.rename(sys.argv[1] + ".tmp", sys.argv[1])
    for _ in range(500):
        if os.path.exists(sys.argv[2]):
            break
        time.sleep(0.02)
    os._exit(0)
while not os.path.exists(sys.argv[1]):
    time.sleep(0.02)' "$1" "$2" </dev/null >/dev/null 2>&1`

// hiddenChild reads the pid in path and checks that it names a child of this process that hides
// its environment, so a test never passes without the process it is about.
func hiddenChild(t *testing.T, path string) int {
	t.Helper()
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(written))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ"); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("process %d does not hide its environment: %v", pid, err)
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		t.Fatal(err)
	}
	if parent := string(bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])[1]); parent != strconv.Itoa(os.Getpid()) {
		t.Fatalf("process %d has parent %s, not this process", pid, parent)
	}
	return pid
}

// A frame step, such as launch in an onboarding trial, leaves a hidden process that becomes a
// child of verilex before the word starts. It is not the word's: the word ends with no error.
func TestHiddenProcessStartedBeforeTheWordIsNotTheWords(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every process's environment")
	}
	// An earlier word in this process made it the subreaper, as in onboarding.
	if err := adopt(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pidFile, release := filepath.Join(dir, "pid"), filepath.Join(dir, "release")
	t.Cleanup(func() { os.WriteFile(release, nil, 0600) })
	frame := filepath.Join(dir, "frame")
	if _, err := execute([]string{"/bin/sh", "-c", hiddenScript, "sh", pidFile, release}, frame, append(os.Environ(), "VERILEX_EVIDENCE="+frame), 10, "", false); err != nil {
		t.Fatal(err)
	}
	pid := hiddenChild(t, pidFile)
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL); syscall.Wait4(pid, nil, 0, nil) })
	// Start times count clock ticks, so the word starts a few ticks later.
	time.Sleep(50 * time.Millisecond)
	word := filepath.Join(dir, "word")
	if _, err := execute([]string{"/bin/sh", "-c", "exit 0"}, word, append(os.Environ(), "VERILEX_EVIDENCE="+word), 10, "", true); err != nil {
		t.Fatalf("word: %v", err)
	}
}

// Two words run at once in one verilex process, as onboarding trials do, and the second word's
// own process hides its environment. It is a child of verilex that started while the first word
// ran, yet it is the second word itself, which execute waits for: the first word ends with no
// error.
func TestConcurrentWordIsNotTheOtherWords(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every process's environment")
	}
	dir := t.TempDir()
	pidFile, release := filepath.Join(dir, "pid"), filepath.Join(dir, "release")
	t.Cleanup(func() { os.WriteFile(release, nil, 0600) })
	first := filepath.Join(dir, "first")
	firstDone := make(chan error, 1)
	go func() {
		// The first word runs until the second one hides.
		_, err := execute([]string{"/bin/sh", "-c", `while [ ! -f "$1" ]; do sleep 0.02; done`, "sh", pidFile}, first, append(os.Environ(), "VERILEX_EVIDENCE="+first), 10, "", true)
		firstDone <- err
	}()
	// Start times count clock ticks, so the second word starts a few ticks later.
	time.Sleep(50 * time.Millisecond)
	second := filepath.Join(dir, "second")
	secondDone := make(chan error, 1)
	go func() {
		_, err := execute([]string{"python3", "-c", `import ctypes, os, sys, time
ctypes.CDLL(None).prctl(4, 0, 0, 0, 0)
open(sys.argv[1] + ".tmp", "w").write(str(os.getpid()))
os.rename(sys.argv[1] + ".tmp", sys.argv[1])
while not os.path.exists(sys.argv[2]):
    time.sleep(0.02)`, pidFile, release}, second, append(os.Environ(), "VERILEX_EVIDENCE="+second), 10, "", true)
		secondDone <- err
	}()
	err := <-firstDone
	hiddenChild(t, pidFile)
	if err != nil {
		t.Errorf("first word: %v", err)
	}
	os.WriteFile(release, nil, 0600)
	if err := <-secondDone; err != nil {
		t.Errorf("second word: %v", err)
	}
}

// Once no word or frame step runs, StopStrays stops a hidden process a frame step left as a child
// of verilex, and reaps it, so it neither runs on nor stays a zombie.
func TestStopStraysStopsAndReapsAHiddenChild(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every process's environment")
	}
	if err := adopt(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pidFile, release := filepath.Join(dir, "pid"), filepath.Join(dir, "release")
	t.Cleanup(func() { os.WriteFile(release, nil, 0600) })
	frame := filepath.Join(dir, "frame")
	if _, err := execute([]string{"/bin/sh", "-c", hiddenScript, "sh", pidFile, release}, frame, append(os.Environ(), "VERILEX_EVIDENCE="+frame), 10, "", false); err != nil {
		t.Fatal(err)
	}
	pid := hiddenChild(t, pidFile)
	if err := StopStrays(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("/proc/" + strconv.Itoa(pid)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("process %d still exists after StopStrays: %v", pid, err)
	}
}

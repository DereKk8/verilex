//go:build unix

package runner

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A process of the word that verilex may not stop, such as init here or a setuid program, keeps
// running: execute still records the word's exit, and reports that its evidence may still change.
func TestExecuteReportsAProcessThatDidNotStop(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may stop init")
	}
	list = func(int, uint64, string) (procs, error) { return procs{kill: []int{1}}, nil }
	t.Cleanup(func() { list = leftovers })
	evidence := filepath.Join(t.TempDir(), "word")
	started := time.Now()
	code, err := execute([]string{"/bin/sh", "-c", "exit 0"}, evidence, os.Environ(), 10, "", true)
	if !errors.Is(err, errLeftover) {
		t.Fatalf("got %v, want errLeftover", err)
	}
	if code == nil || *code != 0 {
		t.Fatalf("got exit %v, want 0", code)
	}
	if took := time.Since(started); took < leftoverWait || took > leftoverWait+time.Second {
		t.Fatalf("gave up after %v, want about %v", took, leftoverWait)
	}
	exit, err := os.ReadFile(filepath.Join(evidence, "exit"))
	if err != nil || string(exit) != "0\n" {
		t.Fatalf("exit file %q, %v", exit, err)
	}
}

func BenchmarkLeftovers(b *testing.B) {
	born, err := started(os.Getpid())
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if _, err := leftovers(1<<30, born, "VERILEX_EVIDENCE=/nowhere"); err != nil {
			b.Fatal(err)
		}
	}
}

// One pass can miss a process of the word while it starts, because its environment does not show
// the marker yet (see leftoverSettle). stopLeftovers confirms a pass that found no process with
// another pass, so it still stops that process.
func TestStopLeftoversConfirmsAnEmptyPass(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
	})
	passes := 0
	list = func(int, uint64, string) (procs, error) {
		passes++
		if passes == 2 {
			return procs{kill: []int{cmd.Process.Pid}}, nil
		}
		return procs{}, nil
	}
	t.Cleanup(func() { list = leftovers })
	if err := stopLeftovers(0, 0, "VERILEX_RUN=confirm"); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	select {
	case err := <-ended:
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGKILL {
			t.Fatalf("the process ended with %v, want killed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("stopLeftovers returned after %d passes and left the process %d running", passes, cmd.Process.Pid)
	}
}

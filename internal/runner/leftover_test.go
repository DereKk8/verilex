//go:build unix

package runner

import (
	"errors"
	"os"
	"path/filepath"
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

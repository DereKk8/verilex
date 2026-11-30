package runner

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DereKk8/verilex/internal/dictionary"
)

// A scan whose hold fails, even with a permission error such as unreadable evidence gives, stops
// with that error before it changes the evidence: a leak nobody saved is never redacted.
func TestScanStopsWhenItsHoldFails(t *testing.T) {
	dir := t.TempDir()
	secret := "late ghp_" + strings.Repeat("A", 36) + "\n"
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(secret), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p, err := patterns(dictionary.Project{})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	_, err = scan(dir, p, func(found Scan) error {
		calls++
		return &fs.PathError{Op: "open", Path: "run.json.tmp", Err: fs.ErrPermission}
	})
	if err == nil || !strings.Contains(err.Error(), "run.json.tmp") || calls != 1 {
		t.Fatalf("got %v after %d holds, want the hold's error after one", err, calls)
	}
	for _, name := range []string{"a", "b"} {
		if data, _ := os.ReadFile(filepath.Join(dir, name)); string(data) != secret {
			t.Fatalf("%s changed although its leak was not held: %q", name, data)
		}
	}
}

// A scan with a hold calls it once, with the leak, before it redacts anything.
func TestScanHoldsTheLeakBeforeItRedacts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stdout")
	if err := os.WriteFile(path, []byte("late ghp_"+strings.Repeat("A", 36)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := patterns(dictionary.Project{})
	if err != nil {
		t.Fatal(err)
	}
	held := []string{}
	found, err := scan(dir, p, func(found Scan) error {
		data, _ := os.ReadFile(path)
		held = append(held, found.Leak+" "+strings.TrimSpace(string(data))[:9])
		return nil
	})
	if err != nil || found.Leak != "stdout" || strings.Join(held, ",") != "stdout late ghp_" {
		t.Fatalf("got %+v %v, held %q", found, err, held)
	}
}

//go:build unix && !linux

package runner

import (
	"os"
	"path/filepath"
	"testing"
)

// TestChmodFallbackRefuses checks that, where fchmodat cannot refuse a link, verilex refuses the
// chmod instead of running one that follows links.
func TestChmodFallbackRefuses(t *testing.T) {
	run := t.TempDir()
	dir := filepath.Join(run, "closed-dir")
	if err := os.Mkdir(dir, 0); err != nil {
		t.Fatal(err)
	}
	d, err := openDir(run)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if err := d.chmodFallback("closed-dir", 0o700); err == nil {
		t.Fatal("chmodFallback changed a mode it cannot change without following links")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0 {
		t.Fatalf("closed directory mode = %o, want 0", got)
	}
}

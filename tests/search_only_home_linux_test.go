package tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A VERILEX_HOME below a folder this user may search but not read works as before #178: verilex
// passes through ancestors with O_PATH, which needs search permission alone. Zero-trust
// re-check zt-178r2 of #178 (S4).
func TestHomeBelowSearchOnlyFolder(t *testing.T) {
	root := product(t)
	parent := filepath.Join(t.TempDir(), "so")
	home := filepath.Join(parent, "state")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	env := map[string]string{"VERILEX_HOME": home}
	done := verilex(t, root, env, "run", "store-open")
	equal(t, done.code, 0)
	contains(t, done.stdout, "green: 1 green; run ")
	run := strings.TrimSpace(done.stdout[strings.LastIndex(done.stdout, "run ")+len("run "):])
	listed := verilex(t, root, env, "runs")
	equal(t, listed.code, 0)
	contains(t, listed.stdout, run+"  green")
}

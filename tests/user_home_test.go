package tests

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DereKk8/verilex/internal/glob"
)

// realHome is the developer's own home. Only a go command a test runs still needs it, for its caches.
var realHome = os.Getenv("HOME")

// isolateUser gives this process, and so every verilex a test starts or runs in it, a scratch home
// below dir and none of the developer's verilex or tally settings. A verilex under test that ignores
// VERILEX_HOME then writes into the scratch home, never into the real state folder. Issue #286.
func isolateUser(dir string) error {
	home := filepath.Join(dir, "user-home")
	if err := os.Mkdir(home, 0o700); err != nil {
		return err
	}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "VERILEX_") || strings.HasPrefix(name, "TALLY_") || name == "XDG_CONFIG_HOME" {
			if err := os.Unsetenv(name); err != nil {
				return err
			}
		}
	}
	// python3 may be a version manager's shim that finds its Python below the real home, such as asdf's,
	// so the interpreter it runs comes first on PATH.
	out, err := exec.Command("python3", "-c", "import sys; print(sys.executable)").Output()
	if err != nil {
		return fmt.Errorf("find python3: %w", err)
	}
	bin := filepath.Join(home, "bin")
	if err = os.Mkdir(bin, 0o700); err != nil {
		return err
	}
	if err = os.Symlink(strings.TrimSpace(string(out)), filepath.Join(bin, "python3")); err != nil {
		return err
	}
	if err = os.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		return err
	}
	return os.Setenv("HOME", home)
}

// A verilex that does not get VERILEX_HOME, as a product that ignores it, leaves its run in the
// scratch home of this test process.
func TestDefaultStateHomeIsAScratchFolder(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// Checked before anything runs, so a missing isolation never writes into the real home.
	if home != filepath.Join(workRoot, "user-home") {
		t.Fatalf("the tests run verilex with the home %s, which is not their own scratch folder", home)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Join(home, ".local")) }) // so -count=2 counts only its own run
	root := product(t)
	// verilex reads an empty VERILEX_HOME as unset.
	equal(t, verilex(t, root, map[string]string{"VERILEX_HOME": ""}, "run", "store-open").code, 0)
	runs, err := glob.Under(filepath.Join(home, ".local", "state", "verilex", "tally", "runs"), "*/run.json")
	if err != nil {
		t.Fatal(err)
	}
	equal(t, len(runs), 1)
}

// The root help names the setting for the state path and its default. Issue #286.
func TestRootHelpNamesTheStatePath(t *testing.T) {
	root := product(t)
	for _, args := range [][]string{{"--help"}, {"-h"}} {
		help := verilex(t, root, nil, args...)
		equal(t, help.code, 0)
		contains(t, help.stdout, "\nenvironment:\n  VERILEX_HOME          state path for runs, ledger and usage (default: ~/.local/state/verilex)\n")
	}
}

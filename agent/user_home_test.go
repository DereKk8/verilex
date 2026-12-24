package e2e_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// realHome is the developer's own home. Only a go command a test runs still needs it, for its caches.
var realHome = os.Getenv("HOME")

// isolateUser gives this process, and so every launcher and verilex a test starts or runs in it, a
// scratch home below dir and none of the developer's verilex or tally settings. A build under test
// that ignores its state path then writes into the scratch home, never into the real state folder.
// The core's tests own the same rule in tests/, which this module cannot import. Issue #286.
func isolateUser(dir string) error {
	home := filepath.Join(dir, "user-home")
	if err := os.Mkdir(home, 0o700); err != nil {
		return err
	}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "VERILEX_") || strings.HasPrefix(name, "TALLY_") || name == "XDG_CONFIG_HOME" || name == "XDG_STATE_HOME" {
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
	t.Parallel()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// Checked before anything runs, so a missing isolation never writes into the real home.
	if home != filepath.Join(filepath.Dir(coreBin), "user-home") {
		t.Fatalf("the tests run verilex with the home %s, which is not their own scratch folder", home)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Join(home, ".local")) }) // so -count=2 counts only its own run
	p := admittedProduct(t)
	cmd := exec.Command(coreBin, "--project", p.product, "run", "store-open")
	cmd.Env = append(os.Environ(), p.env()...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	runs, err := globUnder(filepath.Join(home, ".local", "state", "verilex", "tally", "runs"), "*/run.json")
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs in the scratch home: %v %v, want one", runs, err)
	}
}

// Only --home moves the launcher's verilex home, so the refusal of a link there names --home, not
// only the VERILEX_HOME that the core's text names. Issue #286.
func TestLinkedHomeRefusalNamesTheHomeOption(t *testing.T) {
	t.Parallel()
	p := admittedProduct(t)
	home, target := filepath.Join(p.dir, "home"), t.TempDir()
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(home, "tally")); err != nil {
		t.Fatal(err)
	}
	brain := writeBrain(t, p.dir, "#!/bin/sh\nverilex run --claim store-opened\n")
	run := func(home string) (string, int) {
		t.Helper()
		_, stderr, code, err := launchEnv(p.dir, coreBin, brain, append(p.env(), "VERILEX_HOME="+t.TempDir()),
			"--project", p.product, "--home", home, "--intent", "prove the store opens", "--harness", "stub", "--model", "stub")
		if err != nil {
			t.Fatal(err)
		}
		return stderr, code
	}
	stderr, code := run(home)
	if code != 2 || !strings.Contains(stderr, "verilex runs in the run's home (--home sets it, not VERILEX_HOME): verilex: refused: ") || !strings.Contains(stderr, "tally is a link") {
		t.Fatalf("exit %d, want 2 with a refusal that names --home\nstderr: %s", code, stderr)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("the link's target holds %v (%v), want nothing", entries, err)
	}
	// The advice clears the refusal.
	if stderr, code = run(filepath.Join(p.dir, "other-home")); code != 0 {
		t.Fatalf("another --home: exit %d\nstderr: %s", code, stderr)
	}
}

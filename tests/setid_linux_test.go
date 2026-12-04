package tests

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DereKk8/verilex/internal/dictionary"
)

// A set-group-ID file runs as its group only when exec honours the bit: with group execute set,
// outside no_new_privs. A green recorded while the bit applied must not be reused once it no
// longer does, though the file's bytes, recorded mode, owner and group stay the same.
func TestSetIDThatExecIgnoresNeverReusesGreen(t *testing.T) {
	root := admittedSkippingCheckout(t)
	run := filepath.Join(root, ".verilex", "words", "item-stored", "run")
	if dictionary.SetIDExec(run) != "honoured" {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatalf("set-ID bits are ignored for %s on the CI runner", run)
		}
		t.Skipf("set-ID bits are ignored for %s here (no_new_privs or a nosuid mount)", run)
	}
	setgid := os.FileMode(0o755) | os.ModeSetgid
	if err := os.Chmod(run, setgid); err != nil {
		t.Fatal(err)
	}
	admitted(t, root, "item-stored")
	seeded := func() {
		t.Helper()
		used(t, root, chain)
		if plan := verilex(t, root, nil, "plan", chain).stdout; !strings.HasPrefix(plan, "plan: skip 3, run 0\n") {
			t.Fatalf("plan right after a green: %q", plan)
		}
	}

	t.Run("group execute removed", func(t *testing.T) {
		seeded()
		if err := os.Chmod(run, os.FileMode(0o745)|os.ModeSetgid); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(run, setgid) })
		equal(t, verilex(t, root, nil, "check").stdout, "check: no drift (3 admitted)\n")
		equal(t, verilex(t, root, nil, "plan", chain).stdout, "plan: skip 0, run 3; item-stored apple: word changed\n")
	})

	t.Run("no_new_privs", func(t *testing.T) {
		setpriv, err := exec.LookPath("setpriv")
		if err != nil {
			t.Skip("setpriv is not installed")
		}
		seeded()
		cmd, stdout, _ := command(root, nil, "plan", chain)
		cmd.Args = append([]string{setpriv, "--no-new-privs", "--", cmd.Path}, cmd.Args[1:]...)
		cmd.Path = setpriv
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		equal(t, stdout.String(), "plan: skip 0, run 3; item-stored apple: word changed\n")
	})
}

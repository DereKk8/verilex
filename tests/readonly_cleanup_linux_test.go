package tests

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ownMounts skips the test unless a command can mount in a namespace of its own. The Linux CI runner
// is set up for it, so there a failed probe fails the test.
func ownMounts(t *testing.T) {
	t.Helper()
	mapRootUser(t)
	if err := exec.Command("unshare", "--map-root-user", "--mount", "true").Run(); err != nil {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatalf("unshare --mount failed on the CI runner: %v", err)
		}
		t.Skipf("unshare --mount unavailable here (%v)", err)
	}
}

// Rule: when the filesystem that holds frame-cleanup turns read-only after cleanup checked it, as
// the kernel does after an I/O error, cleanup still tears the instance down; the run stays kept,
// with the read-only cause, because its record cannot be saved there. Issue #243 (S2).
func TestReadOnlyStateStillTearsDown(t *testing.T) {
	ownMounts(t)
	root := product(t)
	admitted(t, root, "store-open")
	kept := keptRecord(t, verilex(t, root, nil, "run", "--json", "--keep", "store-open"))
	// In a mount namespace of its own, the state folder becomes a mount the fault can remount.
	state := filepath.Join(filepath.Dir(root), "state")
	cmd, stdout, stderr := command(root, map[string]string{"VERILEX_FAULT_CLEANUP_READ_ONLY": state, "TMPDIR": t.TempDir()}, "cleanup", kept.Run)
	path, err := exec.LookPath("unshare")
	if err != nil {
		t.Fatal(err)
	}
	cmd.Args = append([]string{"unshare", "--map-root-user", "--mount", "sh", "-c", `mount --bind "$1" "$1" && shift && exec "$@"`, "sh", state, cmd.Path}, cmd.Args[1:]...)
	cmd.Path = path
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := (&process{cmd, stdout, stderr}).wait(t)
	equal(t, stores(t, root), []string{})
	equal(t, done.code, 2)
	if !strings.HasPrefix(done.stderr, "verilex: refused: ") || !strings.HasSuffix(done.stderr, ": read-only file system\n") {
		t.Fatalf("cleanup on a read-only state folder: %+v", done)
	}
	contains(t, verilex(t, root, nil, "runs").stdout, "cleanup=kept")
	// Once the filesystem is writable again, a retry finishes the cleanup.
	equal(t, verilex(t, root, nil, "cleanup", kept.Run), output{stdout: "cleanup: done\n"})
}

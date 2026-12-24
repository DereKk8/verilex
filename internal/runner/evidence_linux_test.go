//go:build linux

package runner

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/DereKk8/verilex/internal/dictionary"
	"golang.org/x/sys/unix"
)

// An evidence file that fails on read while its redacted copy is written holds only the marker and
// is both the leak and unread, and the scan goes on to z.log (issue #251). The hold runs between the
// scan of a.log and its copy, and there puts /proc/self/mem, whose first page fails with EIO, in
// place of the open a.log.
func TestReadErrorDuringTheRedactedCopyKeepsNoSecret(t *testing.T) {
	broken, err := os.Open("/proc/self/mem")
	if err != nil {
		t.Skipf("no file that fails on read: %v", err)
	}
	defer broken.Close()
	if _, err := broken.Read(make([]byte, 1)); err == nil {
		t.Skip("/proc/self/mem does not fail on read here")
	}
	p, err := patterns(dictionary.Project{})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	token := "ghp_" + strings.Repeat("A", 36)
	for _, name := range []string{"a.log", "z.log"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("config "+token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	found, err := scanPath(t, dir, p, func(Scan) error {
		calls++
		return unix.Dup3(int(broken.Fd()), openFD(t, filepath.Join(dir, "a.log")), unix.O_CLOEXEC)
	})
	if want := (Scan{Leak: "a.log", Unread: "a.log", Failure: syscall.EIO.Error()}); err != nil || found != want || calls != 1 {
		t.Fatalf("got %+v %v after %d holds, want %+v", found, err, calls, want)
	}
	for name, want := range map[string]string{"a.log": "[redacted]", "z.log": "config [redacted]\n"} {
		if data, _ := os.ReadFile(filepath.Join(dir, name)); string(data) != want {
			t.Fatalf("%s holds %q, want %q", name, data, want)
		}
	}
}

// openFD returns the descriptor on which this process has path open.
func openFD(t *testing.T, path string) int {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		if target, _ := os.Readlink("/proc/self/fd/" + fd.Name()); target == path {
			n, err := strconv.Atoi(fd.Name())
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	t.Fatalf("%s is not open", path)
	return -1
}

// A step's evidence folder that fails to list, here because it is gone, is named as unread, and the
// scan reports no error, so a cleanup goes on (issue #300, R1).
// Linux only, because macOS lists a removed folder as empty.
func TestAnEvidenceFolderThatFailsToListIsUnread(t *testing.T) {
	p, err := patterns(dictionary.Project{})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "frame-launch")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	d, err := openDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	found, err := scanDir(d, p, nil)
	if want := (Scan{Unread: "frame-launch", Failure: syscall.ENOENT.Error()}); err != nil || found != want {
		t.Fatalf("got %+v %v, want %+v", found, err, want)
	}
}

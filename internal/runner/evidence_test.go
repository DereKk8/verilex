package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
	_, err = scanPath(t, dir, p, func(found Scan) error {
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
	found, err := scanPath(t, dir, p, func(found Scan) error {
		data, _ := os.ReadFile(path)
		held = append(held, found.Leak+" "+strings.TrimSpace(string(data))[:9])
		return nil
	})
	if err != nil || found.Leak != "stdout" || strings.Join(held, ",") != "stdout late ghp_" {
		t.Fatalf("got %+v %v, held %q", found, err, held)
	}
}

// A scan whose hold fails stops before it renames an entry whose name holds a secret, and when
// the hold succeeds it is called once before the rename. Issue #140 (B1 m5).
func TestScanHoldsBeforeRenamingSecretName(t *testing.T) {
	p, err := patterns(dictionary.Project{})
	if err != nil {
		t.Fatal(err)
	}
	secretName := "late-ghp_" + strings.Repeat("A", 36) + ".log"
	redactedName := "late-[redacted].log"

	t.Run("hold fails", func(t *testing.T) {
		dir := t.TempDir()
		secretPath := filepath.Join(dir, secretName)
		if err := os.WriteFile(secretPath, []byte("clean\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		calls := 0
		_, err := scanPath(t, dir, p, func(found Scan) error {
			calls++
			if found.Leak != redactedName {
				t.Errorf("hold got leak %q, want %q", found.Leak, redactedName)
			}
			return &fs.PathError{Op: "open", Path: "run.json.tmp", Err: fs.ErrPermission}
		})
		if err == nil || !strings.Contains(err.Error(), "run.json.tmp") || calls != 1 {
			t.Fatalf("got %v after %d holds, want the hold's error after one", err, calls)
		}
		if _, statErr := os.Lstat(secretPath); statErr != nil {
			t.Fatalf("entry was renamed although its leak was not held: %v", statErr)
		}
		if _, statErr := os.Lstat(filepath.Join(dir, redactedName)); !os.IsNotExist(statErr) {
			t.Fatalf("redacted name appeared although the hold failed: %v", statErr)
		}
	})

	t.Run("hold succeeds before rename", func(t *testing.T) {
		dir := t.TempDir()
		secretPath := filepath.Join(dir, secretName)
		if err := os.WriteFile(secretPath, []byte("clean\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		heldBeforeRename := false
		calls := 0
		found, err := scanPath(t, dir, p, func(found Scan) error {
			calls++
			_, statErr := os.Lstat(secretPath)
			heldBeforeRename = statErr == nil && found.Leak == redactedName
			return nil
		})
		if err != nil || found.Leak != redactedName || calls != 1 || !heldBeforeRename {
			t.Fatalf("got %+v %v (calls=%d, heldBeforeRename=%v)", found, err, calls, heldBeforeRename)
		}
		if _, statErr := os.Lstat(filepath.Join(dir, redactedName)); statErr != nil {
			t.Fatalf("entry was not renamed after hold succeeded: %v", statErr)
		}
	})
}

// A scan whose hold fails stops before it replaces a symlink whose target path or content holds
// a secret, and when the hold succeeds it is called once before replacing the link. Issue #140 (B1 m6).
func TestScanHoldsBeforeReplacingSecretLink(t *testing.T) {
	p, err := patterns(dictionary.Project{})
	if err != nil {
		t.Fatal(err)
	}
	secretTarget := "/nonexistent/ghp_" + strings.Repeat("A", 36)

	t.Run("target path hold fails", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(dir, "late-link")
		if err := os.Symlink(secretTarget, link); err != nil {
			t.Fatal(err)
		}
		calls := 0
		_, err := scanPath(t, dir, p, func(found Scan) error {
			calls++
			if found.Leak != "late-link" {
				t.Errorf("hold got leak %q, want %q", found.Leak, "late-link")
			}
			return &fs.PathError{Op: "open", Path: "run.json.tmp", Err: fs.ErrPermission}
		})
		if err == nil || !strings.Contains(err.Error(), "run.json.tmp") || calls != 1 {
			t.Fatalf("got %v after %d holds, want the hold's error after one", err, calls)
		}
		if target, readErr := os.Readlink(link); readErr != nil || target != secretTarget {
			t.Fatalf("link changed although its leak was not held: target=%q err=%v", target, readErr)
		}
	})

	t.Run("target path hold succeeds before replace", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(dir, "late-link")
		if err := os.Symlink(secretTarget, link); err != nil {
			t.Fatal(err)
		}
		heldBeforeReplace := false
		calls := 0
		found, err := scanPath(t, dir, p, func(found Scan) error {
			calls++
			target, readErr := os.Readlink(link)
			heldBeforeReplace = readErr == nil && target == secretTarget && found.Leak == "late-link"
			return nil
		})
		if err != nil || found.Leak != "late-link" || calls != 1 || !heldBeforeReplace {
			t.Fatalf("got %+v %v (calls=%d, heldBeforeReplace=%v)", found, err, calls, heldBeforeReplace)
		}
		info, statErr := os.Lstat(link)
		if statErr != nil || info.Mode()&fs.ModeSymlink != 0 {
			t.Fatalf("link was not replaced by a regular file: info=%v err=%v", info, statErr)
		}
		if data, _ := os.ReadFile(link); string(data) != redacted {
			t.Fatalf("replaced link holds %q, want %q", data, redacted)
		}
	})

	t.Run("target content hold fails", func(t *testing.T) {
		outside := t.TempDir()
		secretFile := filepath.Join(outside, "secret.txt")
		if err := os.WriteFile(secretFile, []byte("late ghp_"+strings.Repeat("B", 36)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		link := filepath.Join(dir, "content-link")
		if err := os.Symlink(secretFile, link); err != nil {
			t.Fatal(err)
		}
		calls := 0
		_, err := scanPath(t, dir, p, func(found Scan) error {
			calls++
			return &fs.PathError{Op: "open", Path: "run.json.tmp", Err: fs.ErrPermission}
		})
		if err == nil || !strings.Contains(err.Error(), "run.json.tmp") || calls != 1 {
			t.Fatalf("got %v after %d holds, want the hold's error after one", err, calls)
		}
		if target, readErr := os.Readlink(link); readErr != nil || target != secretFile {
			t.Fatalf("content link changed although its leak was not held: target=%q err=%v", target, readErr)
		}
	})
}

// scanPath scans the directory at dir through its handle, as cleanup does.
func scanPath(t *testing.T, dir string, p secrets, hold func(Scan) error) (Scan, error) {
	t.Helper()
	d, err := openDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	return scanDir(d, p, hold)
}

// Any error that opening, listing, seeking or reading one evidence entry gives makes that entry
// unread, so the scan names it and goes on; an error on anything else, such as the redacted copy
// the scan writes or a hold, still stops the scan (issue #177, ZT S5).
func TestUnreadableIsAnyErrorReadingTheEntry(t *testing.T) {
	entry := "/evidence/a-link"
	for _, c := range []struct {
		err     error
		failure string
		unread  bool
	}{
		{unread(&fs.PathError{Op: "read", Path: entry, Err: syscall.EIO}), syscall.EIO.Error(), true},
		{unread(&fs.PathError{Op: "read", Path: entry, Err: syscall.EINVAL}), syscall.EINVAL.Error(), true},
		{unread(&fs.PathError{Op: "seek", Path: entry, Err: syscall.ESPIPE}), syscall.ESPIPE.Error(), true},
		{unread(&fs.PathError{Op: "open", Path: entry, Err: syscall.ENXIO}), syscall.ENXIO.Error(), true},
		{fmt.Errorf("scanning: %w", unread(&fs.PathError{Op: "read", Path: entry, Err: syscall.EIO})), syscall.EIO.Error(), true},
		{&fs.PathError{Op: "open", Path: entry, Err: syscall.EACCES}, "", true},
		{&fs.PathError{Op: "rename", Path: entry, Err: syscall.ENOSPC}, "", false},
		{holdError{unread(&fs.PathError{Op: "read", Path: entry, Err: syscall.EIO})}, "", false},
		{errors.New("regex timed out"), "", false},
	} {
		failure, ok := unreadable(c.err)
		if failure != c.failure || ok != c.unread {
			t.Errorf("%v: got %q %v, want %q %v", c.err, failure, ok, c.failure, c.unread)
		}
	}
}

// A live writer that changes a log after the scan read it, as a server a launch left running does,
// never gets a byte the scan did not read into the redacted file, and the scan goes on to the next
// entry: an appended line is left out, and a file that holds other bytes becomes the marker
// (issue #177, ZT S3, S4).
func TestRedactionKeepsOnlyTheBytesTheScanRead(t *testing.T) {
	token := func(c string) string { return "ghp_" + strings.Repeat(c, 36) }
	scanned := "start " + token("A") + "\n" + strings.Repeat("clean line\n", 10)
	p, err := patterns(dictionary.Project{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, want string
		change     func(f *os.File) error
	}{
		{"append", "start [redacted]\n" + strings.Repeat("clean line\n", 10), func(f *os.File) error {
			_, err := f.WriteString("late " + token("B") + "\n")
			return err
		}},
		{"truncate", "[redacted]", func(f *os.File) error { return f.Truncate(3) }},
		{"truncate and regrow", "[redacted]", func(f *os.File) error {
			if err := f.Truncate(0); err != nil {
				return err
			}
			_, err := f.WriteString(strings.Repeat("x", 60) + token("B") + "\n" + strings.Repeat("y", len(scanned)))
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, data := range map[string]string{"a.log": scanned, "z.log": "config " + token("C") + "\n"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			writer, err := os.OpenFile(filepath.Join(dir, "a.log"), os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			calls := 0
			found, err := scanPath(t, dir, p, func(Scan) error {
				calls++
				return c.change(writer)
			})
			if err != nil || found.Leak != "a.log" || calls != 1 {
				t.Fatalf("got %+v %v after %d holds", found, err, calls)
			}
			for name, want := range map[string]string{"a.log": c.want, "z.log": "config [redacted]\n"} {
				if data, _ := os.ReadFile(filepath.Join(dir, name)); string(data) != want {
					t.Fatalf("%s holds %q, want %q", name, data, want)
				}
			}
		})
	}
}

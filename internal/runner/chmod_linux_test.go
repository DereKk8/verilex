//go:build linux

package runner

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const noFchmodat2Env = "VERILEX_TEST_NO_FCHMODAT2"

// blockFchmodat2 makes fchmodat2 fail with ENOSYS in every thread of this process, as on a
// kernel older than Linux 6.6.
func blockFchmodat2() error {
	runtime.LockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 0, Jf: 1, K: unix.SYS_FCHMODAT2},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	if _, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&prog))); errno != 0 {
		return errno
	}
	return nil
}

func modeOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode()
}

// TestChmodWithoutFchmodat2 runs its checks in a child process where fchmodat2 is blocked, so
// chmodNoFollow takes the path a kernel without fchmodat2 takes.
func TestChmodWithoutFchmodat2(t *testing.T) {
	if os.Getenv(noFchmodat2Env) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestChmodWithoutFchmodat2$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), noFchmodat2Env+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("checks without fchmodat2 failed: %v\n%s", err, out)
		}
		if strings.Contains(string(out), "--- SKIP: TestChmodWithoutFchmodat2") {
			t.Skipf("the child process could not block fchmodat2:\n%s", out)
		}
		return
	}
	// Without seccomp (a kernel built without it, or a sandbox that refuses a filter) the
	// fallback cannot be forced, so there is nothing to check here.
	if err := blockFchmodat2(); err != nil {
		t.Skipf("seccomp is unavailable, so fchmodat2 cannot be blocked: %v", err)
	}

	setup := func(t *testing.T) (*dirFD, string, string) {
		root := t.TempDir()
		run := filepath.Join(root, "run")
		outside := filepath.Join(root, "outside")
		for _, dir := range []string{run, outside} {
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		d, err := openDir(run)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.close)
		return d, run, outside
	}

	t.Run("fchmodat2 is blocked", func(t *testing.T) {
		d, run, _ := setup(t)
		if err := os.Mkdir(filepath.Join(run, "entry"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := unix.Fchmodat(d.fd, "entry", 0o700, unix.AT_SYMLINK_NOFOLLOW); err != unix.EOPNOTSUPP {
			t.Fatalf("fchmodat with AT_SYMLINK_NOFOLLOW returned %v, want EOPNOTSUPP", err)
		}
	})

	t.Run("refuses a link", func(t *testing.T) {
		d, run, outside := setup(t)
		if err := os.Symlink(outside, filepath.Join(run, "run.json")); err != nil {
			t.Fatal(err)
		}
		if err := d.chmodNoFollow("run.json", 0o777); !errors.Is(err, errLink) {
			t.Fatalf("chmod of a link returned %v, want errLink", err)
		}
		if got := modeOf(t, outside).Perm(); got != 0o700 {
			t.Fatalf("outside directory mode = %o, want 700", got)
		}
	})

	t.Run("changes closed entries", func(t *testing.T) {
		d, run, _ := setup(t)
		dir := filepath.Join(run, "closed-dir")
		file := filepath.Join(run, "closed-file")
		if err := os.Mkdir(dir, 0); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0); err != nil {
			t.Fatal(err)
		}
		if err := d.chmodNoFollow("closed-dir", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := d.chmodNoFollow("closed-file", 0o600); err != nil {
			t.Fatal(err)
		}
		if got := modeOf(t, dir).Perm(); got != 0o700 {
			t.Fatalf("closed directory mode = %o, want 700", got)
		}
		if got := modeOf(t, file).Perm(); got != 0o600 {
			t.Fatalf("closed file mode = %o, want 600", got)
		}
	})

	t.Run("leaves a closed full directory closed", func(t *testing.T) {
		d, run, _ := setup(t)
		dir := filepath.Join(run, "run.json")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "left"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		// Giving it owner access back could change an outside file swapped in at its name.
		if err := d.removeAll("run.json"); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("removeAll of a closed full directory returned %v, want a permission error", err)
		}
		if got := modeOf(t, dir); got != os.ModeDir {
			t.Fatalf("closed full directory mode = %v, want d---------", got)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("never reaches a link swapped in", func(t *testing.T) {
		d, run, outside := setup(t)
		if err := os.Mkdir(filepath.Join(run, "run.json"), 0); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(run, "swap")); err != nil {
			t.Fatal(err)
		}
		stop := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			for {
				select {
				case <-stop:
					done <- nil
					return
				default:
				}
				if err := unix.Renameat2(d.fd, "run.json", d.fd, "swap", unix.RENAME_EXCHANGE); err != nil {
					done <- err
					return
				}
			}
		}()
		changed, refused := 0, 0
		deadline := time.Now().Add(10 * time.Second)
		for i := 0; i < 20000 || changed == 0 || refused == 0; i++ {
			if time.Now().After(deadline) {
				break
			}
			if err := d.chmodNoFollow("run.json", 0o777); err == nil {
				changed++
			} else if errors.Is(err, errLink) {
				refused++
			}
		}
		close(stop)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got := modeOf(t, outside).Perm(); got != 0o700 {
			t.Fatalf("outside directory mode = %o after %d changes and %d refusals, want 700", got, changed, refused)
		}
		if changed == 0 || refused == 0 {
			t.Fatalf("the swap never interleaved: %d changes, %d refusals", changed, refused)
		}
	})
}

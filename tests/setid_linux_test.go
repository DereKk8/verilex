package tests

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/DereKk8/verilex/internal/dictionary"
	"github.com/DereKk8/verilex/internal/report"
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

	// An unprivileged tracer, such as strace -f, makes exec ignore set-ID bits, and one that does
	// not follow children, such as strace without -f, leaves them applied. verilex cannot tell
	// which, so a traced call has no stamp for a set-ID file: an untraced green does not stand for
	// it, and neither does a green recorded under a tracer. Issues #192 (S2) and #209.
	t.Run("traced", func(t *testing.T) {
		seeded()
		want := "plan: skip 0, run 3; " + report.OneLine("item-stored apple: word files: verilex is traced, so it cannot tell whether exec applies the set-ID bits of "+run) + "\n"
		for range 2 {
			cmd, _, _ := command(root, nil, "run", chain)
			if _, stderr, err := traced(t, cmd); err != nil {
				t.Fatalf("%v: %s", err, stderr)
			}
			cmd, _, _ = command(root, nil, "plan", chain)
			stdout, stderr, err := traced(t, cmd)
			if err != nil {
				t.Fatalf("%v: %s", err, stderr)
			}
			equal(t, stdout, want)
		}
	})
}

// traced runs cmd to its end as a ptrace tracee of this test, as strace does without -f: every
// stop is resumed with the signal that caused it. ptrace requests must come from the thread that
// started the tracee. The test reaps the tracee itself, so cmd writes to files, which need no
// copying goroutine that only cmd.Wait would join.
func traced(t *testing.T, cmd *exec.Cmd) (stdout, stderr string, err error) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "stdout")
	errOut := filepath.Join(filepath.Dir(out), "stderr")
	files := make([]*os.File, 2)
	for i, path := range []string{out, errOut} {
		if files[i], err = os.Create(path); err != nil {
			t.Fatal(err)
		}
		defer files[i].Close()
	}
	cmd.Stdout, cmd.Stderr = files[0], files[1]
	err = trace(cmd)
	return read(t, out), read(t, errOut), err
}

func trace(cmd *exec.Cmd) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	for {
		var status syscall.WaitStatus
		if _, err := syscall.Wait4(pid, &status, 0, nil); err != nil {
			return err
		}
		switch {
		case status.Exited():
			if status.ExitStatus() != 0 {
				return fmt.Errorf("exit %d", status.ExitStatus())
			}
			return nil
		case status.Signaled():
			return fmt.Errorf("killed by %v", status.Signal())
		case status.Stopped():
			signal := status.StopSignal()
			if signal == syscall.SIGTRAP {
				signal = 0
			}
			if err := syscall.PtraceCont(pid, int(signal)); err != nil {
				return err
			}
		}
	}
}

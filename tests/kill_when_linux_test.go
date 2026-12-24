package tests

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// killSession is a verify-verilex session as kill-when sees it: a folder that holds bin/verilex.
type killSession struct {
	dir, script, ticket string
}

func newKillSession(t *testing.T) killSession {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("../.cursor/skills/verify-verilex/scripts/kill-when")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = writeNoFork(filepath.Join(dir, "bin", "verilex"), data, 0o700); err != nil {
		t.Fatal(err)
	}
	s := killSession{dir, script, filepath.Join(dir, "ticket")}
	if err = syscall.Mkfifo(s.ticket, 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

// child is a started process whose exit the test can wait for with a limit.
type child struct {
	cmd  *exec.Cmd
	out  *bytes.Buffer
	done chan struct{}
}

func startChild(t *testing.T, cmd *exec.Cmd) *child {
	t.Helper()
	c := &child{cmd, &bytes.Buffer{}, make(chan struct{})}
	cmd.Stdout, cmd.Stderr = c.out, c.out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait(); close(c.done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-c.done })
	return c
}

func (c *child) exited(limit time.Duration) bool {
	select {
	case <-c.done:
		return true
	case <-time.After(limit):
		return false
	}
}

// verilex starts the session's verilex and keeps it running: it waits to read a ticket from a pipe
// that no one writes.
func (s killSession) verilex(t *testing.T, root string) *child {
	t.Helper()
	cmd, _, _ := command(root, nil, "ticket", s.ticket)
	cmd.Path = filepath.Join(s.dir, "bin", "verilex")
	return startChild(t, cmd)
}

func (s killSession) killWhen(t *testing.T, file string) *child {
	t.Helper()
	return startChild(t, exec.Command(s.script, s.dir, file, "MARK"))
}

// startTick is when a process started, in the 10 ms ticks of /proc.
func startTick(t *testing.T, pid int) string {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(data[bytes.LastIndexByte(data, ')')+1:]))[19]
}

// kill-when kills only the verilex started after it, and spares one that started just before it, in
// the same tick of the clock /proc gives start times in. Issue #287.
func TestKillWhenSparesAVerilexStartedInTheSameTick(t *testing.T) {
	root, s := product(t), newKillSession(t)
	for range 100 {
		old := s.verilex(t, root)
		file := filepath.Join(t.TempDir(), "log")
		helper := s.killWhen(t, file)
		if startTick(t, old.cmd.Process.Pid) != startTick(t, helper.cmd.Process.Pid) {
			continue
		}
		tested := s.verilex(t, root)
		if err := os.WriteFile(file, []byte("MARK\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if !helper.exited(20 * time.Second) {
			t.Fatal("kill-when did not end")
		}
		equal(t, helper.out.String(), "killed: "+strconv.Itoa(tested.cmd.Process.Pid)+"\n")
		if !tested.exited(5 * time.Second) {
			t.Fatal("kill-when did not kill the verilex started after it")
		}
		if old.exited(200 * time.Millisecond) {
			t.Fatal("kill-when killed the verilex started before it")
		}
		return
	}
	t.Fatal("no verilex and kill-when started in the same tick in 100 tries")
}

// kill-when never blocks on a pipe with no writer, also when the pipe takes the place of the regular
// file it watches between two of its calls. Issue #287.
func TestKillWhenDoesNotBlockWhenItsFileTurnsIntoAPipe(t *testing.T) {
	root, s := product(t), newKillSession(t)
	dir := t.TempDir()
	file, next := filepath.Join(dir, "log"), filepath.Join(dir, "next")
	helper := s.killWhen(t, file)
	tested := s.verilex(t, root)
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
		if err := os.WriteFile(next, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, file); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(next, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, file); err != nil {
			t.Fatal(err)
		}
	}
	if err := tested.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatal(err)
	}
	if !helper.exited(10 * time.Second) {
		t.Fatal("kill-when is stuck on the pipe")
	}
	equal(t, helper.out.String(), "kill-when: verilex ended before the text appeared\n")
}

// kill-when never opens a pipe that is already at its FILE, because that would release the pipe's writer. Issue #291.
func TestKillWhenDoesNotReleaseAPipesWriter(t *testing.T) {
	root, s := product(t), newKillSession(t)
	file := filepath.Join(t.TempDir(), "log")
	if err := syscall.Mkfifo(file, 0o600); err != nil {
		t.Fatal(err)
	}
	writer := startChild(t, exec.Command("sh", "-c", `echo data > "$1"`, "sh", file))
	helper := s.killWhen(t, file)
	tested := s.verilex(t, root)
	if writer.exited(3 * time.Second) {
		t.Fatal("kill-when released the pipe's writer")
	}
	if err := tested.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatal(err)
	}
	if !helper.exited(10 * time.Second) {
		t.Fatal("kill-when did not end")
	}
	equal(t, helper.out.String(), "kill-when: verilex ended before the text appeared\n")
}

//go:build unix

package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// execute runs a frame step or a word in a session of its own, so a timeout also stops its
// children. With alone set, as for a word, execute returns only once no process the word started
// is left (see stopLeftovers), so none can change the evidence after verilex reads it. A frame
// step's children are left running, because launch and refresh start the instance. When a
// process of the word does not stop, execute still records the exit and returns errLeftover.
func execute(argv []string, evidence string, env []string, timeout int, stdin string, alone bool) (*int, error) {
	if _, err := inDirectory(filepath.Dir(evidence), filepath.Base(evidence)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		if errors.Is(err, fs.ErrPermission) {
			return ptr(2), nil
		}
		return nil, err
	}
	if err := os.Mkdir(evidence, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	for _, name := range []string{"", "stdout", "stderr"} {
		if _, err := inEvidence(evidence, name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			if errors.Is(err, fs.ErrPermission) {
				return ptr(2), nil
			}
			return nil, err
		}
	}
	out, err := os.Create(filepath.Join(evidence, "stdout"))
	if err != nil {
		return nil, err
	}
	defer out.Close()
	stderr, err := os.Create(filepath.Join(evidence, "stderr"))
	if err != nil {
		return nil, err
	}
	defer stderr.Close()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stdout = out
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if alone {
		if err = adopt(); err != nil {
			return nil, err
		}
	}
	// Start and the record of the started process happen under one lock, so reapEnded never
	// sees the process before execute counts it as its own to wait for.
	waited.Lock()
	err = cmd.Start()
	if err == nil {
		waited.pids[cmd.Process.Pid] = true
	}
	waited.Unlock()
	if err != nil {
		return nil, err
	}
	// The word cannot end before Wait reaps it, so its start time is still there to read.
	born, err := started(cmd.Process.Pid)
	if err != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
		waited.Lock()
		delete(waited.pids, cmd.Process.Pid)
		waited.Unlock()
		return nil, err
	}
	finished := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		waited.Lock()
		delete(waited.pids, cmd.Process.Pid)
		waited.Unlock()
		finished <- err
	}()
	timer := time.NewTimer(time.Duration(timeout) * time.Second)
	defer timer.Stop()
	var code *int
	select {
	case err = <-finished:
		if err != nil {
			if _, ok := err.(*exec.ExitError); !ok {
				return nil, err
			}
		}
		status := cmd.ProcessState.Sys().(syscall.WaitStatus)
		exit := status.ExitStatus()
		if status.Signaled() {
			exit = -int(status.Signal())
		}
		code = &exit
	case <-timer.C:
		err = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err != nil && err != syscall.ESRCH {
			return nil, err
		}
		<-finished
	}
	var lingering error
	if alone {
		if lingering = stopLeftovers(cmd.Process.Pid, born, "VERILEX_EVIDENCE="+evidence); lingering != nil && !errors.Is(lingering, errLeftover) {
			return nil, lingering
		}
	}
	// A step may have replaced its run directory, evidence directory or exit with a link.
	// Write nothing through it; the scan names the unreadable evidence.
	if _, err := inEvidence(evidence, "exit"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return code, lingering
	}
	text := "timeout\n"
	if code != nil {
		text = fmt.Sprintf("%d\n", *code)
	}
	if err = os.WriteFile(filepath.Join(evidence, "exit"), []byte(text), 0600); err != nil {
		return nil, err
	}
	return code, lingering
}

// errBusy means another verilex process holds a run's lock.
var errBusy = errors.New("busy")

// Lock modes: a run holds its lock exclusively while it lives, and so does a command that tears
// down or takes over its instance; a command that only reads the run shares it.
const (
	exclusive = syscall.LOCK_EX
	shared    = syscall.LOCK_SH
)

// tryLock takes an advisory lock on path without waiting; it returns errBusy while another
// process holds a lock that conflicts. The kernel drops the lock when the holder's process ends.
func tryLock(path string, mode int) (func(), error) {
	if _, err := inDirectory(filepath.Dir(path), filepath.Base(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errBusy
		}
		return nil, err
	}
	return func() {
		// A word may have replaced the lock file while the lock was held. Put a regular file back
		// in the run's own directory, so no later command is refused on what the word planted.
		if _, err := realDirectory(filepath.Dir(path)); err == nil {
			if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
				if os.RemoveAll(path) == nil {
					if g, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0600); err == nil {
						g.Close()
					}
				}
			}
		}
		f.Close()
	}, nil
}

// locked reports whether a process holds the lock at path exclusively. A missing lock file
// means no process does.
func locked(path string) bool {
	if _, err := inDirectory(filepath.Dir(path), filepath.Base(path)); err != nil {
		return false
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

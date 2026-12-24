//go:build unix

package runner

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// execute opens evidence without following links and runs executeIn. Unit tests call it directly;
// Run and cleanup open the evidence handle once from the run's directory handle and call executeIn.
func execute(argv []string, evidence string, env []string, timeout int, stdin string, alone bool) (*int, error) {
	evDir, err := mkdirAllOpen(evidence, 0700)
	if err != nil {
		if errors.Is(err, errLink) {
			return ptr(2), nil
		}
		return nil, err
	}
	defer evDir.close()
	return executeIn(argv, evDir, env, timeout, stdin, alone)
}

// errRecordRefused means evDir, or an entry at stdout or stderr inside it, was a link or another
// entry verilex does not write through, or could not be written (see refusesRecord), so the step
// did not start. It matches errLink.
var errRecordRefused = fmt.Errorf("evidence record refused: %w", errLink)

// refusesRecord reports whether err keeps verilex from writing a step's records: a permission
// refused, or a filesystem that turned read-only, as the kernel does after an I/O error.
func refusesRecord(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS)
}

// errExitUnsaved means verilex could not save the exit record of a step that ran, because the disk
// had no room for it or the step gave its evidence directory to another user. It comes with the
// step's exit code and the cause. The evidence can hold a secret, so it is still scanned.
var errExitUnsaved = errors.New("exit record not saved")

// executeIn runs a frame step or a word as executeOrRefuse does; a step whose records are refused
// does not start and ends with exit 2, which makes it inconclusive.
func executeIn(argv []string, evDir *dirFD, env []string, timeout int, stdin string, alone bool) (*int, error) {
	code, err := executeOrRefuse(argv, evDir, env, timeout, stdin, alone)
	if errors.Is(err, errRecordRefused) {
		return ptr(2), nil
	}
	return code, err
}

// executeOrRefuse runs a frame step or a word in a session of its own, so a timeout also stops its
// children. Every read and write of stdout, stderr and exit goes through evDir with O_NOFOLLOW;
// with no evDir the step's output goes to the null device, so no copy waits on a process that
// keeps it open. With alone set, as for a word, executeOrRefuse returns only once no process the
// word started is left (see stopLeftovers), so none can change the evidence after verilex reads
// it. A frame step's children are left running, because launch and refresh start the instance.
// When a process of the word does not stop, executeOrRefuse still records the exit and returns
// errLeftover, and errExitUnsaved when it cannot save that record. It returns
// errRecordRefused, without starting the step, when evDir or a record in it is refused.
func executeOrRefuse(argv []string, evDir *dirFD, env []string, timeout int, stdin string, alone bool) (*int, error) {
	// A nil writer connects the step to the null device; an *os.File connects it to that file.
	var stdoutWriter, stderrWriter io.Writer
	if evDir != nil {
		if err := evDir.verify(); err != nil {
			if refusesRecord(err) {
				return nil, errRecordRefused
			}
			return nil, err
		}
		out, err := evDir.createFileNoFollow("stdout", 0600)
		if err != nil {
			if refusesRecord(err) {
				return nil, errRecordRefused
			}
			return nil, err
		}
		defer out.Close()
		stderr, err := evDir.createFileNoFollow("stderr", 0600)
		if err != nil {
			if refusesRecord(err) {
				return nil, errRecordRefused
			}
			return nil, err
		}
		defer stderr.Close()
		stdoutWriter, stderrWriter = out, stderr
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if alone {
		if err := adopt(); err != nil {
			return nil, err
		}
	}
	// Start and the record of the started process happen under one lock, so reapEnded never
	// sees the process before executeIn counts it as its own to wait for.
	waited.Lock()
	err := cmd.Start()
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
	if alone && evDir != nil {
		if lingering = stopLeftovers(cmd.Process.Pid, born, "VERILEX_EVIDENCE="+evDir.path); lingering != nil && !errors.Is(lingering, errLeftover) {
			return nil, lingering
		}
	}
	if evDir == nil {
		return code, lingering
	}
	text := "timeout\n"
	if code != nil {
		text = fmt.Sprintf("%d\n", *code)
	}
	// A step may have made its evidence directory read-only: the record gets the owner's write
	// and search back on the open handle for this write only, and the directory keeps its mode.
	if err = evDir.withMode(0o300, func() error { return evDir.writeFileNoFollow("exit", []byte(text), 0600) }); err != nil {
		// A step may have removed its evidence directory: the replaced-directory check reports it.
		if errors.Is(err, fs.ErrNotExist) && evDir.verify() != nil {
			return code, lingering
		}
		// A link in place of exit stays untouched, and the scan names it. errLink matches
		// fs.ErrPermission.
		if errors.Is(err, fs.ErrPermission) || noSpace(err) {
			return code, errors.Join(errExitUnsaved, err, lingering)
		}
		return nil, err
	}
	return code, lingering
}

// exitUnsaved names, when err is errExitUnsaved, what kept the exit record from being saved: exit
// itself on a full disk, else the evidence directory evName, which refused it.
func (s *Scan) exitUnsaved(err error, evName string) {
	switch {
	case !errors.Is(err, errExitUnsaved):
	case noSpace(err):
		s.unreadEntry("exit", unix.ENOSPC.Error())
	default:
		s.unreadEntry(evName, "")
	}
}

// errBusy means another verilex process holds a run's lock.
var errBusy = errors.New("busy")

// Lock modes: a run holds its lock exclusively while it lives, and so does a command that tears
// down or takes over its instance; a command that only reads the run shares it.
const (
	exclusive = unix.LOCK_EX
	shared    = unix.LOCK_SH
)

// tryLockIn takes an advisory lock on name inside dir without waiting or following links; it
// returns errBusy while another process holds a lock that conflicts. The kernel drops the lock
// when the holder's process ends. The lock file is opened only for reading, because flock needs no
// more, so a word that makes it read-only cannot refuse a later command.
func tryLockIn(dir *dirFD, name string, mode int) (func(), error) {
	f, err := dir.openFileNoFollow(name, unix.O_CREAT|unix.O_RDONLY, 0600)
	if err != nil {
		return nil, err
	}
	if err = ignoringEINTR(func() error { return unix.Flock(int(f.Fd()), mode|unix.LOCK_NB) }); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errBusy
		}
		return nil, err
	}
	return func() {
		// A word may have replaced the lock file, or taken away its owner's read and write, while
		// the lock was held. Put verilex's own regular file back in the run's own directory, so no
		// later command is refused on what the word left.
		if st, err := dir.lstat(name); err == nil && uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
			if dir.removeAll(name) == nil {
				if g, err := dir.openFileNoFollow(name, unix.O_CREAT|unix.O_EXCL|unix.O_RDONLY, 0600); err == nil {
					g.Close()
				}
			}
		} else if err == nil && st.Mode&0o600 != 0o600 {
			var held unix.Stat_t
			// A run.lock with another name may be a hard link to an outside file: leave its mode.
			if fstatRaw(int(f.Fd()), &held) == nil && held.Dev == st.Dev && held.Ino == st.Ino && held.Nlink == 1 {
				_ = fchmodRaw(int(f.Fd()), uint32(held.Mode)&0o7777|0o600)
			}
		}
		f.Close()
	}, nil
}

// lockedIn reports whether a process holds the lock at name inside dir exclusively. A missing or
// refused lock file means no process does.
func lockedIn(dir *dirFD, name string) bool {
	f, err := dir.openFileNoFollow(name, unix.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	err = ignoringEINTR(func() error { return unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB) })
	return errors.Is(err, unix.EWOULDBLOCK)
}

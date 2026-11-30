//go:build unix

package runner

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// errLeftover means a process was still running when stopLeftovers gave up, so the evidence it
// could write may still change.
var errLeftover = errors.New("a process the word started did not stop")

// list finds a word's leftover processes; tests replace it to reach a process verilex may not stop.
var list = leftovers

// leftoverWait bounds stopLeftovers. A killed process ends at once unless it waits in the kernel,
// as on a hung network file system.
const leftoverWait = 2 * time.Second

// stopLeftovers kills every process the word left running: the word is the leader of its own
// session and process group, so every process it started is still in that session or group, or
// still carries marker (VERILEX_EVIDENCE=<its evidence>, which no other word or frame step gets)
// in its environment, even when it moved to a session of its own and its parent ended. It
// returns once no such process can run, or errLeftover after leftoverWait.
//
// A process that leaves the word's session and also drops marker from its environment is out of
// reach, because macOS cannot tell whose descendant it is. A word that does that on purpose could
// as well lie in its report.
//
// A leader of 0 stops only the processes that carry marker.
func stopLeftovers(leader int, marker string) error {
	if leader < 0 || leader == 1 {
		// kill(-1) would signal every process this user may signal.
		return errors.New("no process group to stop")
	}
	if leader > 0 {
		if err := syscall.Kill(-leader, syscall.SIGKILL); err != nil && err != syscall.ESRCH && err != syscall.EPERM {
			return err
		}
	}
	self := os.Getpid()
	deadline := time.Now().Add(leftoverWait)
	for {
		pids, err := list(leader, marker)
		if err != nil {
			return err
		}
		running := 0
		for _, pid := range pids {
			if pid == self {
				continue
			}
			// A process that ended in between is gone, and one that forked in between carries the
			// marker or the session too, so the next pass finds it. One that verilex may not
			// signal, such as a setuid program, keeps running until the deadline.
			if err = syscall.Kill(pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH && err != syscall.EPERM {
				return err
			}
			running++
		}
		if running == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return errLeftover
		}
		time.Sleep(time.Millisecond)
	}
}

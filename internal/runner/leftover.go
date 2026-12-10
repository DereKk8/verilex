//go:build unix

package runner

import (
	"errors"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"
)

// errLeftover means a process was still running when stopLeftovers gave up, so the evidence it
// could write may still change.
var errLeftover = errors.New("a process the word started did not stop")

// Lingered reports whether a word of the run ended inconclusive because a process it may have
// started did not stop (see stopLeftovers). Only verilex's own finding counts: a word that reports
// blocked with the same text in its detail did not linger.
func (r Record) Lingered() bool {
	return slices.ContainsFunc(r.Words, func(w WordRecord) bool { return w.lingered && w.Reason == errLeftover.Error() })
}

// StopStrays stops every process that is still a child of verilex although no word or frame step
// runs, as between onboarding trials: a process a word or a frame step left behind, such as a
// hidden one that cleanup could not tell was the run's (see stopLeftovers). Only on Linux does
// verilex adopt such processes (see adopt), so elsewhere there are none. It returns errLeftover
// if one still runs after leftoverWait.
func StopStrays() error {
	deadline := time.Now().Add(leftoverWait)
	reap := map[int]bool{}
	defer func() { reapEnded(reap) }()
	for {
		found, err := strays()
		if err != nil {
			return err
		}
		running := 0
		for _, pid := range found.kill {
			if err = syscall.Kill(pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH && err != syscall.EPERM {
				return err
			}
			running++
		}
		for _, pid := range found.ours {
			reap[pid] = true
		}
		reapEnded(reap)
		if running == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return errLeftover
		}
		time.Sleep(time.Millisecond)
	}
}

// list finds a word's leftover processes; tests replace it to reach a process verilex may not stop.
var list = leftovers

// procs is what leftovers finds.
type procs struct {
	// kill holds the processes to stop.
	kill []int
	// ours holds the children of verilex among kill, and those that already ended, which
	// verilex reaps.
	ours []int
	// hidden holds the processes that are the word's but hide their environment.
	hidden []int
}

// leftoverWait bounds stopLeftovers. A killed process ends at once unless it waits in the kernel,
// as on a hung network file system.
const leftoverWait = 2 * time.Second

// leftoverSettle is how long stopLeftovers waits before the pass that confirms no process is
// left. A process's environment is read from its own memory, which the kernel and the process
// itself change in place while it starts: during an exec the read fails or returns zeros, and a
// shell that imports its environment, as bash does, cuts each entry at its '=' for a moment. Such
// a window lasted under 1 ms on the macOS runner and comes once per exec, so one pass can miss a
// process that carries marker, and a second pass this much later sees it.
const leftoverSettle = 10 * time.Millisecond

// stopLeftovers kills every process the word left running: the word is the leader of its own
// session and process group, so every process it started is still in that session or group, or
// still carries marker (VERILEX_EVIDENCE=<its evidence>, which no other word or frame step gets)
// in its environment, even when it moved to a session of its own and its parent ended. It
// returns once two passes leftoverSettle apart find no such process, or errLeftover after
// leftoverWait.
//
// On Linux a process that left the word's session and is not dumpable hides its environment.
// verilex is a child subreaper there (see adopt), so a process the word started and left behind
// becomes a child of verilex. A hidden child of verilex that started since born (the word's
// start, see started) is the word's: stopLeftovers neither kills nor ignores it, but waits for it
// to end and returns errLeftover if it still runs at the deadline. A hidden process with another
// parent is not the word's and never counts.
//
// A process that leaves the word's session and also drops marker from its environment is out of
// reach, because macOS cannot tell whose descendant it is. A word that does that on purpose could
// as well lie in its report.
//
// A leader of 0 stops only the processes that carry marker, and a born of 0 waits for no hidden
// process. The children of verilex that stopLeftovers kills are reaped, so none is left a zombie.
func stopLeftovers(leader int, born uint64, marker string) error {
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
	// A child of verilex stays its child until verilex reaps it, so no other process reuses its pid.
	reap := map[int]bool{}
	defer func() { reapEnded(reap) }()
	// settled is set after a pass that found no process: the next pass confirms it (see
	// leftoverSettle).
	settled := false
	for {
		found, err := list(leader, born, marker)
		if err != nil {
			return err
		}
		// A word or frame step that execute started for another run at the same time is not
		// this word's, even when it hides.
		running := 0
		waited.Lock()
		for _, pid := range found.hidden {
			if !waited.pids[pid] {
				running++
			}
		}
		waited.Unlock()
		for _, pid := range found.kill {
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
		for _, pid := range found.ours {
			reap[pid] = true
		}
		reapEnded(reap)
		if running == 0 {
			if settled {
				return nil
			}
			settled = true
			time.Sleep(leftoverSettle)
			continue
		}
		settled = false
		if time.Now().After(deadline) {
			return errLeftover
		}
		time.Sleep(time.Millisecond)
	}
}

// reapEnded reaps the children in reap that have ended and drops them, and drops any that is no
// longer a child of verilex. It never reaps a process that execute waits for (see waited), so it
// never takes the exit of a word or frame step that runs at the same time, as in onboarding trials.
func reapEnded(reap map[int]bool) {
	waited.Lock()
	defer waited.Unlock()
	for pid := range reap {
		if waited.pids[pid] {
			delete(reap, pid)
			continue
		}
		var status syscall.WaitStatus
		if got, err := syscall.Wait4(pid, &status, syscall.WNOHANG, nil); got == pid || err == syscall.ECHILD {
			delete(reap, pid)
		}
	}
}

// waited holds the processes that execute started and waits for itself.
var waited = struct {
	sync.Mutex
	pids map[int]bool
}{pids: map[int]bool{}}

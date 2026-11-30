package runner

import (
	"bytes"
	"os"
	"slices"

	"golang.org/x/sys/unix"
)

// zombie is SZOMB, the p_stat of a process that ended and waits for its parent (sys/proc.h).
const zombie = 5

// leftovers lists the processes that can still run and are in the leader's session or process
// group (when leader is not 0) or carry marker in their environment. A process that ends while it
// is read is skipped, and so is one whose environment this user may not read. It counts no hidden
// process, so it ignores born.
func leftovers(leader int, _ uint64, marker string) ([]int, int, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, 0, err
	}
	uid := uint32(os.Getuid())
	var pids []int
	for _, p := range procs {
		pid := int(p.Proc.P_pid)
		if pid <= 0 || p.Proc.P_stat == zombie {
			continue
		}
		if leader > 0 && int(p.Eproc.Pgid) == leader {
			pids = append(pids, pid)
			continue
		}
		if session, err := unix.Getsid(pid); leader > 0 && err == nil && session == leader {
			pids = append(pids, pid)
			continue
		}
		// Only this user's processes show their environment; another user's cannot be the word's
		// unless it moved to that user, and then verilex could not stop it anyway.
		if p.Eproc.Ucred.Uid != uid {
			continue
		}
		if args, err := unix.SysctlRaw("kern.procargs2", pid); err == nil && carries(args, marker) {
			pids = append(pids, pid)
		}
	}
	return pids, 0, nil
}

// started returns 0: macOS shows the environment of every process of this user, so no process
// hides and stopLeftovers needs no start time.
func started(int) (uint64, error) { return 0, nil }

// carries reports whether a kern.procargs2 buffer holds marker as one of its NUL-terminated
// strings. After argc, the buffer holds the executable path, the arguments and the environment;
// an argument that is exactly marker names this word's evidence too.
func carries(args []byte, marker string) bool {
	if len(args) < 4 {
		return false
	}
	return bytes.Contains(slices.Concat([]byte{0}, args[4:], []byte{0}), []byte("\x00"+marker+"\x00"))
}

package runner

import (
	"bytes"
	"encoding/binary"
	"os"
	"slices"

	"golang.org/x/sys/unix"
)

// zombie is SZOMB, the p_stat of a process that ended and waits for its parent (sys/proc.h).
const zombie = 5

// leftovers lists the processes that can still run and are in the leader's session or process
// group (when leader is not 0) or carry marker in their environment. A process that ends while it
// is read is skipped, and so is one whose environment this user may not read. It lists no hidden
// process, so it ignores born.
func leftovers(leader int, _ uint64, marker string) (procs, error) {
	all, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return procs{}, err
	}
	uid := uint32(os.Getuid())
	var pids []int
	for _, p := range all {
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
	return procs{kill: pids}, nil
}

// started returns 0: macOS shows the environment of every process of this user, so no process
// hides and stopLeftovers needs no start time.
func started(int) (uint64, error) { return 0, nil }

// adopt does nothing: macOS has no child subreaper, and no process hides there.
func adopt() error { return nil }

// carries reports whether the environment in a kern.procargs2 buffer holds marker as one of its
// entries. The buffer holds argc, the executable path, NUL padding, the argc arguments and then
// the environment, each string NUL-terminated. An argument is not matched, so a process that only
// names marker, such as `pgrep -f VERILEX_RUN=<id>` watching a run, is not taken for the run's.
// The padding cannot be told from an empty first argument, which this reads as padding, as ps does.
func carries(args []byte, marker string) bool {
	if len(args) < 4 {
		return false
	}
	argc := int(binary.NativeEndian.Uint32(args[:4]))
	rest := args[4:]
	// The executable path, then the padding after it.
	end := bytes.IndexByte(rest, 0)
	if end < 0 {
		return false
	}
	rest = bytes.TrimLeft(rest[end:], "\x00")
	for range argc {
		end = bytes.IndexByte(rest, 0)
		if end < 0 {
			return false
		}
		rest = rest[end+1:]
	}
	return bytes.Contains(slices.Concat([]byte{0}, rest, []byte{0}), []byte("\x00"+marker+"\x00"))
}

// strays lists nothing: macOS has no child subreaper, so verilex adopts no process (see adopt).
func strays() (procs, error) { return procs{}, nil }

package runner

import (
	"bytes"
	"errors"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// leftovers lists the processes that can still run and are in the leader's session or process
// group (when leader is not 0) or carry marker in their environment. It reads /proc, a few readers
// at once because the kernel builds each file on demand; a process that ends while it is read is
// skipped, and so is one whose environment verilex may not read and that does not hide (see
// hides).
//
// It also lists the hidden processes (see hides): children of verilex that show their environment
// to no other process, because they are not dumpable (they called prctl(PR_SET_DUMPABLE, 0) or
// run a setuid program), and that started at born or later. born is when the leader started, in
// clock ticks since boot; a born of 0 lists none. A hidden process may carry marker, so it is
// neither stopped nor taken to be another's.
func leftovers(leader int, born uint64, marker string) (procs, error) {
	names, err := procNames()
	if err != nil {
		return procs{}, err
	}
	scan := scanner{leader: leader, born: born, entry: []byte("\x00" + marker + "\x00"), self: os.Getpid()}
	readers := min(4, runtime.GOMAXPROCS(0))
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		all procs
	)
	for part := range slices.Chunk(names, max(1, (len(names)+readers-1)/readers)) {
		wg.Go(func() {
			found := scan.list(part)
			mu.Lock()
			all.kill = append(all.kill, found.kill...)
			all.ours = append(all.ours, found.ours...)
			all.hidden = append(all.hidden, found.hidden...)
			mu.Unlock()
		})
	}
	wg.Wait()
	return all, nil
}

type scanner struct {
	leader int
	born   uint64
	entry  []byte
	self   int
}

func (s scanner) list(names []string) procs {
	buf := make([]byte, 16<<10)
	var found procs
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		stat, err := readProc(&buf, "/proc/"+name+"/stat", 0)
		if err != nil {
			continue
		}
		// The fields after the command name, which is in parentheses and may hold any byte:
		// state, ppid, pgrp, session, and at index 19 the start time (proc_pid_stat(5)).
		end := bytes.LastIndexByte(stat, ')')
		if end < 0 {
			continue
		}
		fields := bytes.Fields(stat[end+1:])
		if len(fields) < 20 {
			continue
		}
		parent, _ := strconv.Atoi(string(fields[1]))
		group, _ := strconv.Atoi(string(fields[2]))
		session, _ := strconv.Atoi(string(fields[3]))
		kill := s.leader > 0 && (group == s.leader || session == s.leader)
		if fields[0][0] == 'Z' || fields[0][0] == 'X' {
			// An orphan that ended is a zombie child of verilex until verilex reaps it.
			if parent == s.self {
				found.ours = append(found.ours, pid)
			}
			continue
		}
		if !kill {
			// The environment's entries each end in NUL; a NUL around it lets the first and the
			// last one match too. A process whose environment verilex may read and that carries
			// marker is the word's, whoever owns it; one verilex may not signal, such as a setuid
			// program, keeps running until stopLeftovers gives up.
			env, err := readProc(&buf, "/proc/"+name+"/environ", 1)
			kill = err == nil && bytes.Contains(append(env, 0), s.entry)
			if err == syscall.EACCES && s.hides(fields, parent) {
				found.hidden = append(found.hidden, pid)
			}
		}
		if kill {
			found.kill = append(found.kill, pid)
			if parent == s.self {
				found.ours = append(found.ours, pid)
			}
		}
	}
	return found
}

// hides reports whether a process whose environment verilex may not read is the leader's. Linux
// hides the environment of a process that is not dumpable from every other process. verilex is a
// child subreaper (see adopt), so a process the leader started that outlives its parent becomes
// a child of verilex; one that is a child of verilex and started since born is the leader's. Any
// other process, such as an ssh-agent another terminal starts, is not, and neither is a server
// that a frame step started before the leader.
func (s scanner) hides(fields [][]byte, parent int) bool {
	if s.born == 0 || parent != s.self {
		return false
	}
	start, err := strconv.ParseUint(string(fields[19]), 10, 64)
	return err == nil && start >= s.born
}

// strays lists the children of verilex that execute does not wait for (see waited): kill holds
// those that can still run, and ours all of them, the zombies too, for verilex to reap.
func strays() (procs, error) {
	names, err := procNames()
	if err != nil {
		return procs{}, err
	}
	self := strconv.Itoa(os.Getpid())
	buf := make([]byte, 4<<10)
	var found procs
	waited.Lock()
	defer waited.Unlock()
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil || waited.pids[pid] {
			continue
		}
		stat, err := readProc(&buf, "/proc/"+name+"/stat", 0)
		if err != nil {
			continue
		}
		fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
		if len(fields) < 2 || string(fields[1]) != self {
			continue
		}
		found.ours = append(found.ours, pid)
		if fields[0][0] != 'Z' && fields[0][0] != 'X' {
			found.kill = append(found.kill, pid)
		}
	}
	return found, nil
}

// procNames lists the entries of /proc.
func procNames() ([]string, error) {
	dir, err := os.Open("/proc")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return dir.Readdirnames(-1)
}

// subreaper makes verilex a child subreaper once, so every process a word leaves behind becomes
// a child of verilex instead of init or a subreaper above it.
var subreaper = sync.OnceValue(func() error { return unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) })

// adopt makes verilex the parent of every process a word leaves behind (see hides).
func adopt() error { return subreaper() }

// started is when the process pid started, in clock ticks since boot, as /proc/<pid>/stat says.
func started(pid int) (uint64, error) {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, err
	}
	fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
	if len(fields) < 20 {
		return 0, errors.New("short /proc/" + strconv.Itoa(pid) + "/stat")
	}
	return strconv.ParseUint(string(fields[19]), 10, 64)
}

// readProc reads a whole /proc file into *buf after skip leading NULs, growing it as needed, with
// plain system calls: os.File costs several calls more for each of hundreds of files. It returns
// the error when the file cannot be read.
func readProc(buf *[]byte, path string, skip int) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer syscall.Close(fd)
	b := *buf
	clear(b[:skip])
	n := skip
	for {
		if n == len(b) {
			b = append(b, make([]byte, len(b))...)
			*buf = b
		}
		m, err := syscall.Read(fd, b[n:])
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return nil, err
		}
		if m == 0 {
			return b[:n], nil
		}
		n += m
	}
}

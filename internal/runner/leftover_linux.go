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
)

// leftovers lists the processes that can still run and are in the leader's session or process
// group (when leader is not 0) or carry marker in their environment. It reads /proc, a few readers
// at once because the kernel builds each file on demand; a process that ends while it is read is
// skipped, and so is one of another user.
//
// It also counts the hidden processes (see hides): those that run as this user but show their
// environment to no other process, because they are not dumpable (they called
// prctl(PR_SET_DUMPABLE, 0) or run a setuid program), and that may have started from the leader.
// born is when the leader started, in clock ticks since boot; a born of 0 counts none. A hidden
// process may carry marker, so it is neither stopped nor taken to be another's.
func leftovers(leader int, born uint64, marker string) ([]int, int, error) {
	dir, err := os.Open("/proc")
	if err != nil {
		return nil, 0, err
	}
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return nil, 0, err
	}
	scan := scanner{leader: leader, born: born, entry: []byte("\x00" + marker + "\x00"), uid: uint32(os.Getuid())}
	readers := min(4, runtime.GOMAXPROCS(0))
	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		pids   []int
		hidden int
	)
	for part := range slices.Chunk(names, max(1, (len(names)+readers-1)/readers)) {
		wg.Go(func() {
			found, unseen := scan.list(part)
			mu.Lock()
			pids = append(pids, found...)
			hidden += unseen
			mu.Unlock()
		})
	}
	wg.Wait()
	return pids, hidden, nil
}

type scanner struct {
	leader int
	born   uint64
	entry  []byte
	uid    uint32
}

func (s scanner) list(names []string) ([]int, int) {
	buf := make([]byte, 16<<10)
	var pids []int
	hidden := 0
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
		if len(fields) < 20 || fields[0][0] == 'Z' || fields[0][0] == 'X' {
			continue
		}
		group, _ := strconv.Atoi(string(fields[2]))
		session, _ := strconv.Atoi(string(fields[3]))
		if s.leader > 0 && (group == s.leader || session == s.leader) {
			pids = append(pids, pid)
			continue
		}
		// The environment's entries each end in NUL; a NUL around it lets the first and the last
		// one match too. Only this user's processes show their environment: another user's
		// cannot be the word's unless it also left the word's session, and then verilex could
		// not stop it anyway.
		env, err := readProc(&buf, "/proc/"+name+"/environ", 1)
		if err == nil && bytes.Contains(append(env, 0), s.entry) {
			pids = append(pids, pid)
		}
		if err == syscall.EACCES && s.hides(&buf, name, fields, session) {
			hidden++
		}
	}
	return pids, hidden
}

// hides reports whether a process whose environment verilex may not read may be the leader's.
// Linux hides the environment of a process that is not dumpable from every other process, so one
// may be when it runs as this user, started since born, and is in a session that no earlier
// process leads: a process that left the leader's session leads a session of its own or is in
// one that a later process started.
func (s scanner) hides(buf *[]byte, name string, fields [][]byte, session int) bool {
	if s.born == 0 {
		return false
	}
	if start, err := strconv.ParseUint(string(fields[19]), 10, 64); err != nil || start < s.born {
		return false
	}
	status, err := readProc(buf, "/proc/"+name+"/status", 0)
	if err != nil {
		return false
	}
	_, line, found := bytes.Cut(status, []byte("\nUid:"))
	if ids := bytes.Fields(line); !found || len(ids) == 0 || string(ids[0]) != strconv.FormatUint(uint64(s.uid), 10) {
		return false
	}
	// A session leader that has ended may hide it as well, so only a living earlier one clears it.
	leader, err := started(session)
	return err != nil || leader >= s.born
}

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

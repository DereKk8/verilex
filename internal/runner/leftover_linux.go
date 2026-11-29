package runner

import (
	"bytes"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"syscall"
)

// leftovers lists the processes that can still run and are in the leader's session or process
// group (when leader is not 0) or carry marker in their environment. It reads /proc, a few readers at once because the
// kernel builds each file on demand; a process that ends while it is read is skipped, and so is
// one whose environment this user may not read.
func leftovers(leader int, marker string) ([]int, error) {
	dir, err := os.Open("/proc")
	if err != nil {
		return nil, err
	}
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return nil, err
	}
	scan := scanner{leader: leader, entry: []byte("\x00" + marker + "\x00"), uid: uint32(os.Getuid())}
	readers := min(4, runtime.GOMAXPROCS(0))
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		pids []int
	)
	for part := range slices.Chunk(names, max(1, (len(names)+readers-1)/readers)) {
		wg.Go(func() {
			found := scan.list(part)
			mu.Lock()
			pids = append(pids, found...)
			mu.Unlock()
		})
	}
	wg.Wait()
	return pids, nil
}

type scanner struct {
	leader int
	entry  []byte
	uid    uint32
}

func (s scanner) list(names []string) []int {
	buf := make([]byte, 16<<10)
	var pids []int
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		stat, ok := readProc(&buf, "/proc/"+name+"/stat", 0)
		if !ok {
			continue
		}
		// The fields after the command name, which is in parentheses and may hold any byte:
		// state, ppid, pgrp, session.
		end := bytes.LastIndexByte(stat, ')')
		if end < 0 {
			continue
		}
		fields := bytes.Fields(stat[end+1:])
		if len(fields) < 4 || fields[0][0] == 'Z' || fields[0][0] == 'X' {
			continue
		}
		group, _ := strconv.Atoi(string(fields[2]))
		session, _ := strconv.Atoi(string(fields[3]))
		if s.leader > 0 && (group == s.leader || session == s.leader) {
			pids = append(pids, pid)
			continue
		}
		// Only this user's processes show their environment; another user's cannot be the word's
		// unless it also left the word's session, and then verilex could not stop it anyway.
		var owner syscall.Stat_t
		if syscall.Stat("/proc/"+name, &owner) != nil || owner.Uid != s.uid {
			continue
		}
		// The environment's entries each end in NUL; a NUL around it lets the first and the last
		// one match too.
		if env, ok := readProc(&buf, "/proc/"+name+"/environ", 1); ok && bytes.Contains(append(env, 0), s.entry) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// readProc reads a whole /proc file into *buf after skip leading NULs, growing it as needed, with
// plain system calls: os.File costs several calls more for each of hundreds of files. It reports
// false when the file cannot be read.
func readProc(buf *[]byte, path string, skip int) ([]byte, bool) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, false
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
			return nil, false
		}
		if m == 0 {
			return b[:n], true
		}
		n += m
	}
}

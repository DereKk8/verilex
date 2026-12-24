//go:build linux && (amd64 || arm64)

// Command failsyscall runs a command under a seccomp filter that fails one system call with
// ENOSYS, as Linux before 5.8 does for faccessat2 or a launcher's filter does for any call, or
// that fails each read of exactly <count> bytes with EIO, as a failing disk does, then execs the
// command. It keeps the caller's identity and capabilities. It sets no_new_privs, which
// an unprivileged filter needs, unless it runs as root, which may install the filter without it,
// as a root service manager or container runtime does.
//
// usage: failsyscall faccessat2|statfs|read:<count> <command> [args...]
package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

func main() {
	calls := map[string]uint32{"faccessat2": unix.SYS_FACCESSAT2, "statfs": unix.SYS_STATFS}
	name := os.Args[min(len(os.Args)-1, 1)]
	call, known := calls[name]
	count := uint64(0)
	if text, isRead := strings.CutPrefix(name, "read:"); isRead {
		var err error
		count, err = strconv.ParseUint(text, 10, 32)
		call, known = unix.SYS_READ, err == nil
	}
	if len(os.Args) < 3 || !known {
		fmt.Fprintln(os.Stderr, "usage: failsyscall faccessat2|statfs|read:<count> <command> [args...]")
		os.Exit(2)
	}
	path, err := exec.LookPath(os.Args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	// The filter and no_new_privs are per thread; exec keeps the calling thread's.
	runtime.LockOSThread()
	arch := uint32(unix.AUDIT_ARCH_X86_64)
	if runtime.GOARCH == "arm64" {
		arch = unix.AUDIT_ARCH_AARCH64
	}
	const (
		ld   = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		jeq  = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		ret  = unix.BPF_RET | unix.BPF_K
		nrAt = 0  // seccomp_data.nr
		arAt = 4  // seccomp_data.arch
		szAt = 32 // the low half of seccomp_data.args[2], a read's count
	)
	filter := []unix.SockFilter{
		{Code: ld, K: arAt},
		{Code: jeq, Jt: 0, Jf: 3, K: arch},
		{Code: ld, K: nrAt},
		{Code: jeq, Jt: 0, Jf: 1, K: call},
		{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
		{Code: ret, K: unix.SECCOMP_RET_ALLOW},
	}
	if call == unix.SYS_READ {
		filter = []unix.SockFilter{
			{Code: ld, K: arAt},
			{Code: jeq, Jt: 0, Jf: 5, K: arch},
			{Code: ld, K: nrAt},
			{Code: jeq, Jt: 0, Jf: 3, K: call},
			{Code: ld, K: szAt},
			{Code: jeq, Jt: 0, Jf: 1, K: uint32(count)},
			{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EIO)},
			{Code: ret, K: unix.SECCOMP_RET_ALLOW},
		}
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	if os.Geteuid() != 0 {
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			fmt.Fprintln(os.Stderr, "no_new_privs:", err)
			os.Exit(2)
		}
	}
	if err := unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&prog)), 0, 0); err != nil {
		fmt.Fprintln(os.Stderr, "seccomp:", err)
		os.Exit(2)
	}
	if err := unix.Exec(path, os.Args[2:], os.Environ()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

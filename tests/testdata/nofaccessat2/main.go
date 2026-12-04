//go:build linux && (amd64 || arm64)

// Command nofaccessat2 runs a command as a kernel without faccessat2 would: it sets no_new_privs
// and a seccomp filter that fails faccessat2 with ENOSYS, as Linux before 5.8 or a container
// runtime's filter does, then execs the command. It keeps the caller's identity and capabilities.
//
// usage: nofaccessat2 <command> [args...]
package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: nofaccessat2 <command> [args...]")
		os.Exit(2)
	}
	path, err := exec.LookPath(os.Args[1])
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
		nrAt = 0 // seccomp_data.nr
		arAt = 4 // seccomp_data.arch
	)
	filter := []unix.SockFilter{
		{Code: ld, K: arAt},
		{Code: jeq, Jt: 0, Jf: 3, K: arch},
		{Code: ld, K: nrAt},
		{Code: jeq, Jt: 0, Jf: 1, K: unix.SYS_FACCESSAT2},
		{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
		{Code: ret, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		fmt.Fprintln(os.Stderr, "no_new_privs:", err)
		os.Exit(2)
	}
	if err := unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&prog)), 0, 0); err != nil {
		fmt.Fprintln(os.Stderr, "seccomp:", err)
		os.Exit(2)
	}
	if err := unix.Exec(path, os.Args[1:], os.Environ()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

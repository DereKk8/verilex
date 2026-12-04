package dictionary

import (
	"os"
	"syscall"
)

// Executable reports whether the identity verilex runs as can execute path, as the kernel decides
// when that identity execs it: its effective user and groups, its capabilities, ACLs and noexec
// mounts. It asks the kernel about the effective identity first. Where the kernel cannot answer
// for it, access(2) answers for the real identity, which is exact only when the real and the
// effective identity are the same, so Executable returns an error when they differ.
func Executable(path string) (bool, error) {
	if ok, exact := effectiveExecutable(path); exact {
		return ok, nil
	}
	if os.Getuid() == os.Geteuid() && os.Getgid() == os.Getegid() {
		return syscall.Access(path, 1) == nil, nil
	}
	return false, unknownEffective(path)
}

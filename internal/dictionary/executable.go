package dictionary

import (
	"os"
	"syscall"
)

// Executable reports whether the identity verilex runs as can execute path, as the kernel decides
// when that identity execs it: its effective user and groups, ACLs and noexec mounts. When the real
// and the effective identity are the same, access(2) answers exactly. When they differ, access(2)
// would answer for the real user, so Executable asks the kernel about the effective one, and
// returns an error when the kernel cannot answer for it exactly.
func Executable(path string) (bool, error) {
	if os.Getuid() == os.Geteuid() && os.Getgid() == os.Getegid() {
		return syscall.Access(path, 1) == nil, nil
	}
	return effectiveExecutable(path)
}

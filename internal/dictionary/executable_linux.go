package dictionary

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// effectiveExecutable asks faccessat2 with AT_EACCESS, which checks the calling thread's
// effective identity and capabilities, as exec does. Without faccessat2 (Linux before 5.8, or a
// seccomp filter that refuses it) it has no exact answer.
func effectiveExecutable(path string) (ok, exact bool) {
	err := unix.Faccessat2(unix.AT_FDCWD, path, unix.X_OK, unix.AT_EACCESS)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		return false, false
	}
	return err == nil, true
}

func unknownEffective(path string) error {
	return fmt.Errorf("cannot check whether the effective user can execute %s: faccessat2 is unavailable", path)
}

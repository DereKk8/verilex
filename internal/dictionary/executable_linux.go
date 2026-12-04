package dictionary

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// effectiveExecutable asks faccessat2 with AT_EACCESS. Without faccessat2 (Linux before 5.8, or a
// seccomp filter that refuses it) the answer would be a mode-bit guess that misses ACLs and noexec
// mounts, so it is an error instead.
func effectiveExecutable(path string) (bool, error) {
	err := unix.Faccessat2(unix.AT_FDCWD, path, unix.X_OK, unix.AT_EACCESS)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		return false, fmt.Errorf("cannot check whether the effective user can execute %s: faccessat2: %w", path, err)
	}
	return err == nil, nil
}

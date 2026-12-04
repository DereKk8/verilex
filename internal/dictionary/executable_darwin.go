package dictionary

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// effectiveExecutable asks the kernel through faccessat with AT_EACCESS.
func effectiveExecutable(path string) (ok, exact bool) {
	return unix.Faccessat(unix.AT_FDCWD, path, unix.X_OK, unix.AT_EACCESS) == nil, true
}

// accessSeesCapabilities is never asked: faccessat always answers exactly here.
func accessSeesCapabilities() bool { return true }

func unknownEffective(path string) error {
	return fmt.Errorf("cannot check whether the effective user can execute %s", path)
}

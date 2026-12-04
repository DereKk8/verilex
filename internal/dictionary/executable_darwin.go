package dictionary

import "golang.org/x/sys/unix"

// effectiveExecutable asks the kernel through faccessat with AT_EACCESS.
func effectiveExecutable(path string) (bool, error) {
	return unix.Faccessat(unix.AT_FDCWD, path, unix.X_OK, unix.AT_EACCESS) == nil, nil
}

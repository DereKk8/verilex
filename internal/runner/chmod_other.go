//go:build unix && !linux

package runner

import (
	"io/fs"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// chmodFallback runs only when fchmodat with AT_SYMLINK_NOFOLLOW is unsupported. A chmod that
// follows links could reach a link swapped in after a check, so verilex refuses the chmod; the
// caller then reports the entry as unreadable instead of changing another file.
func (d *dirFD) chmodFallback(name string, _ uint32) error {
	return &fs.PathError{Op: "chmod", Path: filepath.Join(d.path, name), Err: unix.EOPNOTSUPP}
}

//go:build linux

package runner

import (
	"io/fs"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// chmodFallback changes the mode of the entry name inside d on a kernel without fchmodat2, and
// never follows a link. It opens the entry itself with O_PATH|O_NOFOLLOW, refuses a link, and
// changes the mode of that open inode through /proc/self/fd, so a link swapped in after the open
// is never reached. Without /proc the chmod fails and the caller keeps its first error.
func (d *dirFD) chmodFallback(name string, mode uint32) error {
	full := filepath.Join(d.path, name)
	fd, err := openatRaw(d.fd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return &fs.PathError{Op: "chmod", Path: full, Err: err}
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := fstatRaw(fd, &st); err != nil {
		return &fs.PathError{Op: "chmod", Path: full, Err: err}
	}
	if uint32(st.Mode)&unix.S_IFMT == unix.S_IFLNK {
		return &fs.PathError{Op: "chmod", Path: full, Err: errLink}
	}
	if err := ignoringEINTR(func() error { return unix.Chmod("/proc/self/fd/"+strconv.Itoa(fd), mode) }); err != nil {
		return &fs.PathError{Op: "chmod", Path: full, Err: err}
	}
	return nil
}

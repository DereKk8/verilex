//go:build unix

package runner

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// errLink marks a refused symlink, non-directory, non-regular record or moved handle. It matches
// fs.ErrPermission so callers report the same unreadable-evidence reason without confusing a
// refused link with a plain mode-permission refusal.
type linkErr struct{}

func (linkErr) Error() string { return fs.ErrPermission.Error() }
func (linkErr) Unwrap() error { return fs.ErrPermission }

var errLink error = linkErr{}

// linkOnPathErr names a user-owned link walkDir found on the state path. It matches errLink and
// fs.ErrPermission, so callers treat it as every other refused link.
type linkOnPathErr struct{ path string }

func (e linkOnPathErr) Error() string {
	return e.path + " is a link, and verilex does not follow links on its state path; put the real folder back in its place, or use a path without links (TMPDIR sets the cleanup fallback, VERILEX_HOME the state path)"
}
func (linkOnPathErr) Unwrap() error { return errLink }

// maxSystemLinkHops bounds OS-owned ancestor symlink resolution (such as /var -> private/var on macOS).
const maxSystemLinkHops = 8

// dirID identifies a directory inode across renames.
type dirID struct {
	dev uint64
	ino uint64
}

// dirFD is an open directory handle opened with O_DIRECTORY|O_NOFOLLOW. Every operation on it
// stays on this directory inode via *at syscalls and never follows links on records or subdirs.
type dirFD struct {
	fd   int
	path string
	id   dirID
}

func (d *dirFD) close() {
	if d != nil && d.fd >= 0 {
		_ = unix.Close(d.fd)
		d.fd = -1
	}
}

func validName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsRune(name, '/') && !strings.ContainsRune(name, 0)
}

func ignoringEINTR(fn func() error) error {
	for {
		err := fn()
		if err != unix.EINTR {
			return err
		}
	}
}

func openatRaw(dirfd int, name string, flags int, mode uint32) (int, error) {
	var fd int
	err := ignoringEINTR(func() error {
		var e error
		fd, e = unix.Openat(dirfd, name, flags, mode)
		return e
	})
	return fd, err
}

func mkdiratRaw(dirfd int, name string, mode uint32) error {
	return ignoringEINTR(func() error { return unix.Mkdirat(dirfd, name, mode) })
}

func fstatRaw(fd int, st *unix.Stat_t) error {
	return ignoringEINTR(func() error { return unix.Fstat(fd, st) })
}

func fstatatRaw(dirfd int, name string, st *unix.Stat_t, flags int) error {
	return ignoringEINTR(func() error { return unix.Fstatat(dirfd, name, st, flags) })
}

func fchmodRaw(fd int, mode uint32) error {
	return ignoringEINTR(func() error { return unix.Fchmod(fd, mode) })
}

func renameatRaw(oldfd int, oldname string, newfd int, newname string) error {
	return ignoringEINTR(func() error { return unix.Renameat(oldfd, oldname, newfd, newname) })
}

func unlinkatRaw(dirfd int, name string, flags int) error {
	return ignoringEINTR(func() error { return unix.Unlinkat(dirfd, name, flags) })
}

func readlinkatRaw(dirfd int, name string) (string, error) {
	for size := 128; ; size *= 2 {
		buf := make([]byte, size)
		var n int
		err := ignoringEINTR(func() error {
			var e error
			n, e = unix.Readlinkat(dirfd, name, buf)
			return e
		})
		if err == unix.ERANGE {
			continue
		}
		if err != nil {
			return "", err
		}
		if n < size {
			return string(buf[:n]), nil
		}
	}
}

func isSymlinkErr(err error) bool {
	return err == unix.ELOOP || err == unix.EMLINK
}

func isSymlinkOrNotDir(err error) bool {
	return isSymlinkErr(err) || err == unix.ENOTDIR
}

// isSystemLink reports whether name inside parentFD is an OS-owned symlink in a root-owned
// directory that non-root users cannot write (for example /var -> private/var on macOS, or
// /home -> var/home on immutable Linux). A word running as the user can never create or replace
// such a link; any user-owned or user-writable ancestor link is refused.
func isSystemLink(parentFD int, parentPath, name string) (string, bool) {
	var pst, lst unix.Stat_t
	if fstatRaw(parentFD, &pst) != nil || fstatatRaw(parentFD, name, &lst, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return "", false
	}
	if uint32(lst.Mode)&unix.S_IFMT != unix.S_IFLNK {
		return "", false
	}
	if pst.Uid != 0 || lst.Uid != 0 || uint32(pst.Mode)&0o022 != 0 {
		return "", false
	}
	if os.Geteuid() == 0 && !(runtime.GOOS == "darwin" && parentPath == "/" && (name == "var" || name == "tmp" || name == "etc")) {
		return "", false
	}
	target, err := readlinkatRaw(parentFD, name)
	if err != nil || target == "" {
		return "", false
	}
	return target, true
}

// openDir opens path component by component from / with O_DIRECTORY|O_NOFOLLOW, refusing any
// non-system link or non-directory anywhere along the path.
func openDir(path string) (*dirFD, error) {
	return walkDir(path, false, 0)
}

// mkdirAllOpen creates any missing components of path and returns a handle to it, refusing any
// non-system link or non-directory anywhere along the path.
func mkdirAllOpen(path string, perm uint32) (*dirFD, error) {
	return walkDir(path, true, perm)
}

func walkDir(path string, create bool, perm uint32) (*dirFD, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	cur, err := openatRaw(unix.AT_FDCWD, "/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: "/", Err: err}
	}
	curPath := "/"
	parts := splitPath(abs)
	hops := 0
	for len(parts) > 0 {
		name := parts[0]
		parts = parts[1:]
		nextPath := filepath.Join(curPath, name)
		// An ancestor is only passed through, so it needs search permission alone, as with a
		// path lookup; the final directory is opened for reading.
		flags := walkFlags
		if len(parts) == 0 {
			flags = unix.O_RDONLY
		}
		next, err := openatRaw(cur, name, flags|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err == nil {
			_ = unix.Close(cur)
			cur, curPath = next, nextPath
			continue
		}
		if err == unix.ENOENT && create {
			if mkErr := mkdiratRaw(cur, name, perm); mkErr != nil && mkErr != unix.EEXIST {
				_ = unix.Close(cur)
				return nil, &fs.PathError{Op: "mkdir", Path: nextPath, Err: mkErr}
			}
			next, err = openatRaw(cur, name, flags|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err == nil {
				_ = unix.Close(cur)
				cur, curPath = next, nextPath
				continue
			}
		}
		if isSymlinkOrNotDir(err) {
			if len(parts) > 0 && hops < maxSystemLinkHops {
				if target, ok := isSystemLink(cur, curPath, name); ok {
					hops++
					resolved := target
					if !strings.HasPrefix(resolved, "/") {
						resolved = filepath.Clean(filepath.Join(curPath, target))
					} else {
						resolved = filepath.Clean(resolved)
					}
					rootFD, rootErr := openatRaw(unix.AT_FDCWD, "/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
					if rootErr != nil {
						_ = unix.Close(cur)
						return nil, &fs.PathError{Op: "open", Path: "/", Err: rootErr}
					}
					_ = unix.Close(cur)
					cur, curPath = rootFD, "/"
					parts = append(splitPath(resolved), parts...)
					continue
				}
			}
			var lst unix.Stat_t
			isLink := fstatatRaw(cur, name, &lst, unix.AT_SYMLINK_NOFOLLOW) == nil && uint32(lst.Mode)&unix.S_IFMT == unix.S_IFLNK
			_ = unix.Close(cur)
			if isLink {
				return nil, linkOnPathErr{path: nextPath}
			}
			return nil, &fs.PathError{Op: "open", Path: nextPath, Err: errLink}
		}
		_ = unix.Close(cur)
		return nil, &fs.PathError{Op: "open", Path: nextPath, Err: err}
	}
	var st unix.Stat_t
	if err := fstatRaw(cur, &st); err != nil {
		_ = unix.Close(cur)
		return nil, &fs.PathError{Op: "stat", Path: abs, Err: err}
	}
	return &dirFD{fd: cur, path: abs, id: dirID{dev: uint64(st.Dev), ino: uint64(st.Ino)}}, nil
}

func splitPath(abs string) []string {
	trimmed := strings.TrimPrefix(filepath.Clean(abs), "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

// verify confirms d.path still resolves without non-system links to the exact directory inode d
// holds. Using Fstatat on the parent also succeeds when a word stripped read bits from d itself.
func (d *dirFD) verify() error {
	parent, err := openDir(filepath.Dir(d.path))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &fs.PathError{Op: "verify", Path: d.path, Err: errLink}
		}
		return err
	}
	defer parent.close()
	var st unix.Stat_t
	if err := fstatatRaw(parent.fd, filepath.Base(d.path), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if err == unix.ENOENT || isSymlinkOrNotDir(err) {
			return &fs.PathError{Op: "lstat", Path: d.path, Err: errLink}
		}
		return &fs.PathError{Op: "lstat", Path: d.path, Err: err}
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFDIR || uint64(st.Dev) != d.id.dev || uint64(st.Ino) != d.id.ino {
		return &fs.PathError{Op: "verify", Path: d.path, Err: errLink}
	}
	return nil
}

func (d *dirFD) openSubdir(name string) (*dirFD, error) {
	full := filepath.Join(d.path, name)
	if !validName(name) {
		return nil, &fs.PathError{Op: "open", Path: full, Err: errLink}
	}
	fd, err := openatRaw(d.fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if isSymlinkOrNotDir(err) {
			return nil, &fs.PathError{Op: "open", Path: full, Err: errLink}
		}
		return nil, &fs.PathError{Op: "open", Path: full, Err: err}
	}
	var st unix.Stat_t
	if err := fstatRaw(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, &fs.PathError{Op: "stat", Path: full, Err: err}
	}
	return &dirFD{fd: fd, path: full, id: dirID{dev: uint64(st.Dev), ino: uint64(st.Ino)}}, nil
}

// mkdirNewOpen creates a brand-new child directory and returns its handle. If name already
// exists, it returns fs.ErrExist so reserve can pick a new run id.
func (d *dirFD) mkdirNewOpen(name string, perm uint32) (*dirFD, error) {
	full := filepath.Join(d.path, name)
	if !validName(name) {
		return nil, &fs.PathError{Op: "mkdir", Path: full, Err: errLink}
	}
	if err := mkdiratRaw(d.fd, name, perm); err != nil {
		return nil, &fs.PathError{Op: "mkdir", Path: full, Err: err}
	}
	return d.openSubdir(name)
}

// mkdirOpen ensures child directory name exists and opens it with O_DIRECTORY|O_NOFOLLOW.
func (d *dirFD) mkdirOpen(name string, perm uint32) (*dirFD, error) {
	full := filepath.Join(d.path, name)
	if !validName(name) {
		return nil, &fs.PathError{Op: "mkdir", Path: full, Err: errLink}
	}
	if err := mkdiratRaw(d.fd, name, perm); err != nil && err != unix.EEXIST {
		return nil, &fs.PathError{Op: "mkdir", Path: full, Err: err}
	}
	return d.openSubdir(name)
}

func (d *dirFD) fstat() (unix.Stat_t, error) {
	var st unix.Stat_t
	if err := fstatRaw(d.fd, &st); err != nil {
		return st, &fs.PathError{Op: "stat", Path: d.path, Err: err}
	}
	return st, nil
}

func (d *dirFD) lstat(name string) (unix.Stat_t, error) {
	var st unix.Stat_t
	full := filepath.Join(d.path, name)
	if !validName(name) {
		return st, &fs.PathError{Op: "lstat", Path: full, Err: errLink}
	}
	if err := fstatatRaw(d.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return st, &fs.PathError{Op: "lstat", Path: full, Err: err}
	}
	return st, nil
}

// restoreOwnerAccess gives the owner back read, write and search on d, a directory verilex made,
// when a word took them away, so a read-only run directory cannot stop a later step or cleanup.
func (d *dirFD) restoreOwnerAccess() {
	st, err := d.fstat()
	if err != nil || int(st.Uid) != os.Geteuid() {
		return
	}
	if mode := uint32(st.Mode) & 0o7777; mode&0o700 != 0o700 {
		_ = d.fchmod(mode | 0o700)
	}
}

// ownEntry reports whether name inside d is absent, or a real directory its owner can write
// that holds a regular file or nothing at each of records: never a link, another kind of entry,
// a directory a word made read-only, or one another user owns.
func (d *dirFD) ownEntry(name string, records ...string) bool {
	st, err := d.lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil || uint32(st.Mode)&unix.S_IFMT != unix.S_IFDIR || uint32(st.Mode)&0o700 != 0o700 || int(st.Uid) != os.Geteuid() {
		return false
	}
	sub, err := d.openSubdir(name)
	if err != nil {
		return false
	}
	defer sub.close()
	for _, record := range records {
		rst, err := sub.lstat(record)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !soleRegular(rst) {
			return false
		}
	}
	return true
}

// holds reports whether name inside d is still the directory sub has open.
func (d *dirFD) holds(name string, sub *dirFD) bool {
	st, err := d.lstat(name)
	return err == nil && uint32(st.Mode)&unix.S_IFMT == unix.S_IFDIR && uint64(st.Dev) == sub.id.dev && uint64(st.Ino) == sub.id.ino
}

func (d *dirFD) hasRegularFile(name string) bool {
	st, err := d.lstat(name)
	return err == nil && uint32(st.Mode)&unix.S_IFMT == unix.S_IFREG
}

func (d *dirFD) fchmod(mode uint32) error {
	if err := fchmodRaw(d.fd, mode); err != nil {
		return &fs.PathError{Op: "chmod", Path: d.path, Err: err}
	}
	return nil
}

func (d *dirFD) chmodNoFollow(name string, mode uint32) error {
	full := filepath.Join(d.path, name)
	if !validName(name) {
		return &fs.PathError{Op: "chmod", Path: full, Err: errLink}
	}
	err := ignoringEINTR(func() error {
		return unix.Fchmodat(d.fd, name, mode, unix.AT_SYMLINK_NOFOLLOW)
	})
	if err == unix.EOPNOTSUPP || err == unix.ENOTSUP {
		// Linux fchmodat2 returns EOPNOTSUPP for a symlink, or when the kernel lacks fchmodat2.
		// A plain fchmodat follows links, so the fallback changes only the inode it opened.
		return d.chmodFallback(name, mode)
	}
	if err != nil {
		return &fs.PathError{Op: "chmod", Path: full, Err: err}
	}
	return nil
}

// withMode runs change, and when d refuses it with a mode permission error, adds bits directly
// on d.fd for the retry and restores d's original mode afterwards.
func (d *dirFD) withMode(bits uint32, change func() error) error {
	err := change()
	if !errors.Is(err, fs.ErrPermission) || errors.Is(err, errLink) {
		return err
	}
	st, statErr := d.fstat()
	if statErr != nil {
		return err
	}
	orig := uint32(st.Mode) & 0o7777
	if orig&bits == bits {
		return err
	}
	if chmodErr := d.fchmod(orig | bits); chmodErr != nil {
		return err
	}
	err = change()
	if restoreErr := d.fchmod(orig); err == nil {
		err = restoreErr
	}
	return err
}

// readDir lists the entries in d sorted by name without disturbing d.fd's offset. When the listing
// fails part way, it returns the entries read before the error with it.
func (d *dirFD) readDir() ([]fs.DirEntry, error) {
	dup, err := openatRaw(d.fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: d.path, Err: err}
	}
	f := os.NewFile(uintptr(dup), d.path)
	defer f.Close()
	entries, err := f.ReadDir(-1)
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})
	return entries, err
}

func (d *dirFD) readlink(name string) (string, error) {
	full := filepath.Join(d.path, name)
	if !validName(name) {
		return "", &fs.PathError{Op: "readlink", Path: full, Err: errLink}
	}
	target, err := readlinkatRaw(d.fd, name)
	if err != nil {
		return "", &fs.PathError{Op: "readlink", Path: full, Err: err}
	}
	return target, nil
}

// openFileNoFollow opens a regular file inside d without following symlinks.
func (d *dirFD) openFileNoFollow(name string, flags int, perm uint32) (*os.File, error) {
	full := filepath.Join(d.path, name)
	if !validName(name) {
		return nil, &fs.PathError{Op: "open", Path: full, Err: errLink}
	}
	fd, err := openatRaw(d.fd, name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, perm)
	if err != nil {
		if isSymlinkErr(err) || err == unix.EISDIR || err == unix.ENXIO {
			return nil, &fs.PathError{Op: "open", Path: full, Err: errLink}
		}
		return nil, &fs.PathError{Op: "open", Path: full, Err: err}
	}
	var st unix.Stat_t
	if err := fstatRaw(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, &fs.PathError{Op: "stat", Path: full, Err: err}
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, &fs.PathError{Op: "open", Path: full, Err: errLink}
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		_ = unix.Close(fd)
		return nil, &fs.PathError{Op: "open", Path: full, Err: err}
	}
	return os.NewFile(uintptr(fd), full), nil
}

// createFileNoFollow makes name inside d a new empty regular file. A regular file of verilex's own
// already there, such as an earlier cleanup's record, is removed first and never opened. Any
// other entry, such as a link, a FIFO, a directory or a hard link to a file outside the run, is
// refused as errLink without being opened or written through, and so is an entry another process
// plants between the removal and the creation.
func (d *dirFD) createFileNoFollow(name string, perm uint32) (*os.File, error) {
	full := filepath.Join(d.path, name)
	if !validName(name) {
		return nil, &fs.PathError{Op: "open", Path: full, Err: errLink}
	}
	if st, err := d.lstat(name); err == nil {
		if !soleRegular(st) {
			return nil, &fs.PathError{Op: "open", Path: full, Err: errLink}
		}
		if err := unlinkatRaw(d.fd, name, 0); err != nil && err != unix.ENOENT {
			return nil, &fs.PathError{Op: "unlink", Path: full, Err: err}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	f, err := d.openFileNoFollow(name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, perm)
	if errors.Is(err, unix.EEXIST) {
		return nil, &fs.PathError{Op: "open", Path: full, Err: errLink}
	}
	return f, err
}

// soleRegular reports whether st is a regular file with no other name, so writing it cannot
// change a file outside the directory that holds it.
func soleRegular(st unix.Stat_t) bool {
	return uint32(st.Mode)&unix.S_IFMT == unix.S_IFREG && st.Nlink == 1
}

func (d *dirFD) writeFileNoFollow(name string, data []byte, perm uint32) error {
	f, err := d.createFileNoFollow(name, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (d *dirFD) readFileNoFollow(name string) ([]byte, error) {
	f, err := d.openFileNoFollow(name, unix.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// empty truncates name inside d, a regular file with no other name, to give its bytes back to a full
// disk. It leaves any other entry, and one it cannot open, as it is.
func (d *dirFD) empty(name string) {
	f, err := d.openFileNoFollow(name, unix.O_WRONLY, 0)
	if err != nil {
		return
	}
	defer f.Close()
	var st unix.Stat_t
	if fstatRaw(int(f.Fd()), &st) == nil && soleRegular(st) {
		_ = f.Truncate(0)
	}
}

// unlink removes name, which is no directory, from d.
func (d *dirFD) unlink(name string) error {
	full := filepath.Join(d.path, name)
	if !validName(name) {
		return &fs.PathError{Op: "unlink", Path: full, Err: errLink}
	}
	return d.withMode(0o300, func() error {
		if err := unlinkatRaw(d.fd, name, 0); err != nil && err != unix.ENOENT {
			return &fs.PathError{Op: "unlink", Path: full, Err: err}
		}
		return nil
	})
}

// swapFile atomically replaces name inside d with a regular file holding data and mode. Renameat
// replaces a symlink entry itself without ever writing through it.
func (d *dirFD) swapFile(name string, data []byte, mode fs.FileMode) error {
	return d.swapFileFrom(name, mode, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// swapFileFrom is swapFile with the new file's content written by write.
func (d *dirFD) swapFileFrom(name string, mode fs.FileMode, write func(io.Writer) error) error {
	full := filepath.Join(d.path, name)
	if !validName(name) {
		return &fs.PathError{Op: "rename", Path: full, Err: errLink}
	}
	return d.withMode(0o300, func() error {
		var suffix [8]byte
		var tmpName string
		var fd int
		var err error
		for {
			if _, err = rand.Read(suffix[:]); err != nil {
				return err
			}
			tmpName = ".redacted-" + hex.EncodeToString(suffix[:])
			fd, err = openatRaw(d.fd, tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(mode.Perm()))
			if err != unix.EEXIST {
				break
			}
		}
		if err != nil {
			return &fs.PathError{Op: "open", Path: filepath.Join(d.path, tmpName), Err: err}
		}
		f := os.NewFile(uintptr(fd), filepath.Join(d.path, tmpName))
		err = write(f)
		if err == nil {
			err = f.Chmod(mode.Perm())
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			err = renameatRaw(d.fd, tmpName, d.fd, name)
		}
		if err != nil {
			_ = unlinkatRaw(d.fd, tmpName, 0)
			return &fs.PathError{Op: "rename", Path: full, Err: err}
		}
		return nil
	})
}

func (d *dirFD) rename(oldName, newName string) error {
	if !validName(oldName) || !validName(newName) {
		return &fs.PathError{Op: "rename", Path: filepath.Join(d.path, oldName), Err: errLink}
	}
	return d.withMode(0o300, func() error {
		if err := renameatRaw(d.fd, oldName, d.fd, newName); err != nil {
			return &fs.PathError{Op: "rename", Path: filepath.Join(d.path, newName), Err: err}
		}
		return nil
	})
}

// removeAll removes child name inside d without following symlinks at any depth.
func (d *dirFD) removeAll(name string) error {
	if !validName(name) {
		return &fs.PathError{Op: "remove", Path: filepath.Join(d.path, name), Err: errLink}
	}
	st, err := d.lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFDIR {
		if err := unlinkatRaw(d.fd, name, 0); err != nil && err != unix.ENOENT {
			return &fs.PathError{Op: "remove", Path: filepath.Join(d.path, name), Err: err}
		}
		return nil
	}
	// Removing an empty directory needs only write access on d, so a directory a word left
	// without owner access goes at once; only one that holds entries is opened.
	if err := unlinkatRaw(d.fd, name, unix.AT_REMOVEDIR); err == nil || err == unix.ENOENT {
		return nil
	} else if err != unix.ENOTEMPTY && err != unix.EEXIST {
		return &fs.PathError{Op: "remove", Path: filepath.Join(d.path, name), Err: err}
	}
	sub, err := d.openSubdir(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	// A directory a word made read-only is emptied through its open handle, which can only be that
	// directory, never a file a process swaps in at its name.
	err = sub.withMode(0o700, sub.removeContents)
	sub.close()
	if err != nil {
		return err
	}
	if err := unlinkatRaw(d.fd, name, unix.AT_REMOVEDIR); err != nil && err != unix.ENOENT {
		return &fs.PathError{Op: "remove", Path: filepath.Join(d.path, name), Err: err}
	}
	return nil
}

// removeContents removes every entry inside d without following symlinks.
func (d *dirFD) removeContents() error {
	entries, err := d.readDir()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := d.removeAll(entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

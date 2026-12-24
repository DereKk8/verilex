package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/DereKk8/verilex/internal/verdict"
	"golang.org/x/sys/unix"
)

// Scan is what the scan of a step's evidence found, each entry by its redacted name.
type Scan struct {
	// Leak is the first entry that held a secret.
	Leak string `json:"leak,omitempty"`
	// Unread is the first entry verilex could not read, such as a file another user owns, and
	// Failure is why, when that was not a permission error.
	Unread  string `json:"unread,omitempty"`
	Failure string `json:"failure,omitempty"`
	// Large is the first file too large for the project secret patterns, which Unchecked names.
	Large     string `json:"large,omitempty"`
	Unchecked string `json:"unchecked,omitempty"`
}

// Cause is why the scan makes its step inconclusive, or "" when nothing does. Evidence verilex
// cannot read, or cannot scan for a project pattern, may hold a secret, so it never passes as
// clean.
func (s Scan) Cause() string {
	if s.Leak != "" {
		return "secret pattern in evidence " + s.Leak
	}
	if s.Unread != "" {
		failure := s.Failure
		if failure == "" {
			failure = "permission denied"
		}
		return "cannot scan evidence " + s.Unread + ": " + failure
	}
	if s.Large != "" {
		return fmt.Sprintf("cannot scan evidence %s for %s: over the %d MiB cap", s.Large, s.Unchecked, projectCap>>20)
	}
	return ""
}

// unreadErr is an evidence entry refusing to be opened, listed, sought or read. The scan names
// such an entry and goes on to every other one, because it cannot show the entry holds no secret,
// and a later entry may hold one. An error on anything else, such as the redacted copy the scan
// writes or a hold, still stops the scan.
type unreadErr struct{ err error }

func (e unreadErr) Error() string { return e.err.Error() }
func (e unreadErr) Unwrap() error { return e.err }

// unread wraps err, when set, as an entry verilex cannot read.
func unread(err error) error {
	if err == nil {
		return nil
	}
	return unreadErr{err}
}

// unreadable reports whether err is an entry verilex cannot read, and why when that is not a
// permission error.
func unreadable(err error) (string, bool) {
	if errors.Is(err, fs.ErrPermission) {
		return "", true
	}
	var e unreadErr
	if !errors.As(err, &e) {
		return "", false
	}
	var pathErr *fs.PathError
	if errors.As(e.err, &pathErr) {
		return pathErr.Err.Error(), true
	}
	return e.err.Error(), true
}

// unreadEntry names, unless an entry already is, the entry the scan could not read.
func (s *Scan) unreadEntry(name, failure string) {
	if s.Unread == "" {
		s.Unread, s.Failure = name, failure
	}
}

// scanDir redacts every secret pattern match in the names and files under dir and names,
// redacted, the first entry that held one. Every open, read, chmod, redaction and rename stays
// on directory handles opened with O_DIRECTORY|O_NOFOLLOW, so a concurrent swap of any folder on
// the path cannot steer it outside. A link in place of verilex's own top-level records (stdout,
// stderr, exit) is refused and marked unreadable. A directory the word left closed is opened via
// its handle for the scan and restored before returning; an entry verilex cannot open even so is
// named and skipped, and the rest is still scanned.
// A file over projectCap is named and not scanned for the project patterns.
// When hold is set, scanDir calls it once with the leak found, before the first redaction: a
// caller that must not lose the leak saves it there, because a redacted secret is no longer found.
func scanDir(dir *dirFD, patterns secrets, hold func(Scan) error) (found Scan, err error) {
	// An error names a path, and a path not yet renamed can hold a secret.
	defer func() {
		if err != nil {
			err = redactError(err, patterns)
		}
	}()
	s := &scanState{patterns: patterns, hold: hold}
	err = s.tree(dir, true)
	return s.found, err
}

// scanState is one scan's findings and its hold.
type scanState struct {
	patterns secrets
	found    Scan
	hold     func(Scan) error
	held     bool
}

// redacting is called before each change to the evidence, with the name of the entry it hides.
func (s *scanState) redacting(name string) error {
	if s.found.Leak == "" {
		s.found.Leak = name
	}
	if s.held || s.hold == nil {
		return nil
	}
	if err := s.hold(s.found); err != nil {
		// The scan skips entries that refuse it, so a failed hold must not pass for one.
		return holdError{err}
	}
	s.held = true
	return nil
}

// holdError is a scan's hold that failed. It wraps nothing, so the scan stops on it even when the
// cause is a permission error, which the scan skips in the evidence.
type holdError struct{ err error }

func (e holdError) Error() string { return e.err.Error() }

func (s *scanState) tree(dir *dirFD, isRoot bool) (err error) {
	patterns, found := s.patterns, &s.found
	st, err := dir.fstat()
	if err != nil {
		return unread(err)
	}
	origMode := uint32(st.Mode) & 0o7777
	if origMode&0o500 != 0o500 {
		if err = dir.fchmod(origMode | 0o500); err != nil {
			return err
		}
		defer func() {
			if restoreErr := dir.fchmod(origMode); err == nil {
				err = restoreErr
			}
		}()
	}
	entries, err := dir.readDir()
	if err != nil {
		return unread(err)
	}
	renames := []string{}
	for _, entry := range entries {
		origName := entry.Name()
		name := origName
		clean, redactErr := redact([]byte(name), patterns)
		if redactErr != nil {
			return redactErr
		}
		if clean != nil {
			if name = string(clean); len(name) > nameMax {
				name = redacted
			}
			renames = append(renames, origName)
			if found.Leak == "" {
				found.Leak = name
			}
		}
		est, statErr := dir.lstat(origName)
		if statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			// Only the bare error: its path can hold a secret that name hides.
			failure, _ := unreadable(unread(statErr))
			found.unreadEntry(name, failure)
			continue
		}
		kind := uint32(est.Mode) & unix.S_IFMT
		if isRoot && !soleRegular(est) && (origName == "stdout" || origName == "stderr" || origName == "exit") {
			found.unreadEntry(name, "")
			continue
		}
		if kind == unix.S_IFDIR {
			sub, subOrigMode, subChmodded, openErr := openDirForScan(dir, origName, uint32(est.Mode)&0o7777)
			if openErr != nil {
				if failure, ok := unreadable(unread(openErr)); ok {
					found.unreadEntry(name, failure)
					continue
				}
				return openErr
			}
			scanErr := s.tree(sub, false)
			if subChmodded {
				if restoreErr := sub.fchmod(subOrigMode); scanErr == nil {
					scanErr = restoreErr
				}
			}
			sub.close()
			if scanErr != nil {
				if failure, ok := unreadable(scanErr); ok {
					found.unreadEntry(name, failure)
					continue
				}
				return scanErr
			}
			continue
		}
		held, large, fileErr := scanEntry(dir, origName, est, patterns, func() error { return s.redacting(name) })
		if held && found.Leak == "" {
			found.Leak = name
		}
		if large && found.Large == "" {
			found.Large, found.Unchecked = name, patterns.unchecked()
		}
		var readErr unreadErr
		if held && errors.Is(fileErr, fs.ErrPermission) && !errors.As(fileErr, &readErr) {
			// Evidence another user owns, such as a container's root, cannot be rewritten: the
			// leak is still named, so the run stays inconclusive.
			continue
		}
		if failure, ok := unreadable(fileErr); ok {
			found.unreadEntry(name, failure)
			continue
		}
		if fileErr != nil {
			return fileErr
		}
	}
	if len(renames) > 0 {
		if err = s.redacting(found.Leak); err != nil {
			return err
		}
	}
	// Rename secret-named entries inside dir after scanning its children, in reverse order.
	for _, origName := range slices.Backward(renames) {
		cleanName, redactErr := redact([]byte(origName), patterns)
		if redactErr != nil {
			return redactErr
		}
		if renameErr := renameInDir(dir, origName, string(cleanName)); errors.Is(renameErr, fs.ErrPermission) {
			// A name in a directory another user owns cannot change: the leak is still named.
			continue
		} else if renameErr != nil {
			return renameErr
		}
	}
	return nil
}

// openDirForScan opens a child directory with O_DIRECTORY|O_NOFOLLOW. When the word left it
// without owner read+exec bits (0o500), it temporarily adds those bits without following links
// and returns the original mode so the caller restores it on the open fd.
func openDirForScan(parent *dirFD, name string, origMode uint32) (*dirFD, uint32, bool, error) {
	chmodded := false
	if origMode&0o500 != 0o500 {
		if err := parent.chmodNoFollow(name, origMode|0o500); err != nil {
			return nil, 0, false, err
		}
		chmodded = true
	}
	sub, err := parent.openSubdir(name)
	if err != nil {
		if chmodded {
			_ = parent.chmodNoFollow(name, origMode)
		}
		return nil, 0, false, err
	}
	return sub, origMode, chmodded, nil
}

// scanEntry redacts the secrets in one non-directory entry inside dir and reports whether it held
// any, and whether it was too large for the project patterns. A link stays a link unless its
// target path or content holds a secret: then it becomes a file holding only the marker, because
// the target lies outside what the word wrote and none of it is copied into the evidence. A link
// that leads nowhere holds nothing anyone could read, and a link to a directory is not followed:
// its target lies outside the evidence and can be of any size. A link whose target verilex cannot
// look up, open or read is unread, as such a file in the evidence is. An entry that fails on read
// after a secret was found in it, by the scan or while its redacted copy is written, holds only
// the marker and is unread too. It calls redacting before it changes an entry that held a secret.
// A file that changed on every scan (errChanged) holds no secret it found, so it becomes the
// marker without a call, and is unread.
func scanEntry(dir *dirFD, name string, est unix.Stat_t, patterns secrets, redacting func() error) (held, large bool, err error) {
	kind := uint32(est.Mode) & unix.S_IFMT
	if kind == unix.S_IFLNK {
		target, err := dir.readlink(name)
		if err != nil {
			return false, false, unread(err)
		}
		named, err := redact([]byte(target), patterns)
		if err != nil {
			return false, false, err
		}
		if named != nil {
			if err = redacting(); err != nil {
				return true, false, err
			}
			return true, false, dir.swapFile(name, []byte(redacted), 0o600)
		}
		full := filepath.Join(dir.path, name)
		fd, err := openatRaw(dir.fd, name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			var tst unix.Stat_t
			statErr := fstatatRaw(dir.fd, name, &tst, 0)
			if leadsNowhere(statErr) || statErr == nil && uint32(tst.Mode)&unix.S_IFMT != unix.S_IFREG {
				return false, false, nil
			}
			return false, false, unread(&fs.PathError{Op: "open", Path: full, Err: err})
		}
		var tst unix.Stat_t
		if err = fstatRaw(fd, &tst); err != nil {
			_ = unix.Close(fd)
			return false, false, unread(&fs.PathError{Op: "stat", Path: full, Err: err})
		}
		if uint32(tst.Mode)&unix.S_IFMT != unix.S_IFREG {
			_ = unix.Close(fd)
			return false, false, nil
		}
		_ = unix.SetNonblock(fd, false)
		f := os.NewFile(uintptr(fd), full)
		defer f.Close()
		found, readErr := patterns.find(f, tst.Size)
		if !found.found() {
			return false, found.large, unread(readErr)
		}
		if err = redacting(); err != nil {
			return true, found.large, err
		}
		return true, found.large, leaveMarker(dir, name, 0o600, readErr)
	}
	if kind != unix.S_IFREG {
		return false, false, nil
	}
	f, err := openRegularForScan(dir, name, uint32(est.Mode)&0o7777)
	if err != nil {
		return false, false, unread(err)
	}
	defer f.Close()
	mode := fs.FileMode(est.Mode & 0o777)
	found, readErr := patterns.find(f, est.Size)
	if errors.Is(readErr, errChanged) {
		// A live writer kept changing the file while every scan of it read it, so no scan
		// covered what it holds, which can be a secret only a later read would find: only the
		// marker stays, and the entry is unread.
		return false, found.large, leaveMarker(dir, name, mode, readErr)
	}
	if !found.found() {
		return false, found.large, unread(readErr)
	}
	if err = redacting(); err != nil {
		return true, found.large, err
	}
	if found.whole || readErr != nil {
		return true, found.large, leaveMarker(dir, name, mode, readErr)
	}
	err = dir.swapFileFrom(name, mode, func(w io.Writer) error {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return unread(err)
		}
		return writeRedacted(w, f, found)
	})
	var copyErr unreadErr
	if errors.Is(err, errChanged) {
		// A live writer changed the file after the scan read it, so what it holds now was never
		// scanned: only the marker stays.
		err = leaveMarker(dir, name, mode, nil)
	} else if errors.As(err, &copyErr) {
		err = leaveMarker(dir, name, mode, copyErr.err)
	}
	return true, found.large, err
}

// leaveMarker replaces name inside dir with a file holding only the marker. The entry is unread
// when readErr is set.
func leaveMarker(dir *dirFD, name string, mode fs.FileMode, readErr error) error {
	if err := dir.swapFile(name, []byte(redacted), mode); err != nil {
		return err
	}
	return unread(readErr)
}

// leadsNowhere reports whether err, from looking up a link's target, means that no user can open a
// file through the link: the target or a folder on its path is missing, a folder on its path is
// not one, a name is too long, or the links on it form a loop. Any other error,
// such as a folder verilex cannot search, can hide a file.
func leadsNowhere(err error) bool {
	return slices.Contains([]error{unix.ENOENT, unix.ENOTDIR, unix.ENAMETOOLONG, unix.ELOOP}, err)
}

// openRegularForScan opens a regular file inside dir without following a link. A file the word
// left without its owner's read bit gets it for the open, and its mode back at once.
func openRegularForScan(dir *dirFD, name string, origMode uint32) (*os.File, error) {
	f, err := dir.openFileNoFollow(name, unix.O_RDONLY, 0)
	if !errors.Is(err, fs.ErrPermission) || errors.Is(err, errLink) || origMode&0o400 == 0o400 {
		return f, err
	}
	if chmodErr := dir.chmodNoFollow(name, origMode|0o400); chmodErr != nil {
		return nil, err
	}
	f, openErr := dir.openFileNoFollow(name, unix.O_RDONLY, 0)
	if openErr != nil {
		_ = dir.chmodNoFollow(name, origMode)
		return nil, openErr
	}
	if restoreErr := fchmodRaw(int(f.Fd()), origMode); restoreErr != nil {
		_ = f.Close()
		return nil, restoreErr
	}
	return f, nil
}

// nameMax is the longest redacted name kept: NAME_MAX, less room for a numbered suffix.
const nameMax = 255 - len("-9999")

// renameInDir gives origName a new name inside dir, numbered when the name is taken. A redacted
// name can outgrow the name it replaces; past nameMax the marker alone stands in for it.
func renameInDir(dir *dirFD, origName, name string) error {
	if len(name) > nameMax {
		name = redacted
	}
	target := name
	for n := 2; ; n++ {
		_, err := dir.lstat(target)
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		target = fmt.Sprintf("%s-%d", name, n)
	}
	return dir.rename(origName, target)
}

// redactJudgment redacts the values a word reported, judged from stdout as written, and replaces
// the whole of stdout, redacted by the scan, when decoding it still shows a secret, as with a
// project pattern anchored to a whole value, whose place in the file is unknown. It reports
// whether that happened.
func redactJudgment(j *verdict.Judgment, stdout []byte, evDir *dirFD, patterns secrets) (bool, error) {
	// Every field counts, not only those verilex records: a secret in any of them stays in stdout.
	var report any
	_ = json.Unmarshal(stdout, &report)
	_, found, err := redactValue(report, patterns)
	if err != nil {
		return false, err
	}
	for _, value := range []*any{&j.Reason, &j.Observation, &j.Detail} {
		clean, _, err := redactValue(*value, patterns)
		if err != nil {
			return false, err
		}
		*value = clean
	}
	if !found {
		return false, nil
	}
	return true, replaceWholeIn(evDir, "stdout")
}

// redactError returns err with every secret in its text replaced.
func redactError(err error, patterns secrets) error {
	if clean, redactErr := redact([]byte(err.Error()), patterns); redactErr == nil && clean != nil {
		return errors.New(string(clean))
	}
	return err
}

// replaceWholeIn replaces the content of a regular file inside dir whose secret verilex cannot locate.
func replaceWholeIn(dir *dirFD, name string) error {
	st, err := dir.lstat(name)
	if err != nil {
		return err
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		return &fs.PathError{Op: "open", Path: filepath.Join(dir.path, name), Err: errLink}
	}
	return dir.swapFile(name, []byte(redacted), fs.FileMode(st.Mode&0o777))
}

// redactValue returns a decoded JSON value with every pattern match in its strings and keys
// replaced, and whether anything matched.
func redactValue(v any, patterns secrets) (any, bool, error) {
	switch v := v.(type) {
	case string:
		clean, err := redact([]byte(v), patterns)
		if err != nil || clean == nil {
			return v, false, err
		}
		return string(clean), true, nil
	case []any:
		result, found := make([]any, len(v)), false
		for i, item := range v {
			clean, hit, err := redactValue(item, patterns)
			if err != nil {
				return v, false, err
			}
			result[i], found = clean, found || hit
		}
		return result, found, nil
	case map[string]any:
		result, found := make(map[string]any, len(v)), false
		// Sorted keys number alike keys the same way on every run.
		for _, key := range slices.Sorted(maps.Keys(v)) {
			item := v[key]
			cleanKey, keyHit, err := redactValue(key, patterns)
			if err != nil {
				return v, false, err
			}
			clean, hit, err := redactValue(item, patterns)
			if err != nil {
				return v, false, err
			}
			// Keys that redact alike keep every value under a numbered name.
			name := cleanKey.(string)
			for n := 2; ; n++ {
				if _, taken := result[name]; !taken {
					break
				}
				name = fmt.Sprintf("%s-%d", cleanKey, n)
			}
			result[name], found = clean, found || keyHit || hit
		}
		return result, found, nil
	}
	return v, false, nil
}

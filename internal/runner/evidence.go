package runner

import (
	"cmp"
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
	// Unread is the first entry verilex could not read, such as a file another user owns, or could
	// not search in time, and Failure is why, when that was not a permission error.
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

// withLeak is s, or, when s has a cause that is no leak, s with the first leak earlier scans of the
// same step found: a redacted secret is not found again, and its name must not be lost.
func (s Scan) withLeak(earlier ...Scan) Scan {
	if s.Cause() == "" {
		return s
	}
	for _, e := range earlier {
		s.Leak = cmp.Or(s.Leak, e.Leak)
	}
	return s
}

// unreadErr is an evidence entry refusing to be opened, listed, sought or read. The scan names
// such an entry and goes on to every other one, because it cannot show the entry holds no secret,
// and a later entry may hold one. An entry a project pattern did not finish on is one too. An error on
// anything else, such as the redacted copy the scan writes or a hold, still stops the scan.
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
// named and skipped, and the rest is still scanned. When dir itself fails to list, it is the named
// entry, and what verilex could list of it, and its own records, are still scanned.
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
	if failure, ok := unreadable(err); ok {
		s.found.unreadEntry(filepath.Base(dir.path), failure)
		err = nil
	}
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
			return unread(err)
		}
		defer func() {
			if restoreErr := dir.fchmod(origMode); err == nil {
				err = restoreErr
			}
		}()
	}
	entries, listErr := dir.readDir()
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name()
	}
	if listErr != nil && isRoot {
		// verilex knows its own records without the list.
		for _, record := range ownRecords {
			if !slices.Contains(names, record) {
				names = append(names, record)
			}
		}
	}
	type rename struct{ from, to string }
	renames := []rename{}
	for _, origName := range names {
		name := origName
		clean, slow := redact([]byte(name), patterns)
		if clean != nil {
			if name = string(clean); len(name) > nameMax {
				name = redacted
			}
			renames = append(renames, rename{origName, name})
		}
		if slow != nil {
			// What the pattern did not check may be a secret, so no cause quotes the name.
			name = redacted
			failure, _ := unreadable(slow)
			found.unreadEntry(name, failure)
		}
		if clean != nil && found.Leak == "" {
			found.Leak = name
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
		if isRoot && !soleRegular(est) && slices.Contains(ownRecords, origName) {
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
	for _, r := range slices.Backward(renames) {
		if renameErr := renameInDir(dir, r.from, r.to); errors.Is(renameErr, fs.ErrPermission) || noSpace(renameErr) {
			// A name in a directory another user owns, or one a full disk cannot grow, cannot
			// change: the leak is still named.
			continue
		} else if renameErr != nil {
			return renameErr
		}
	}
	return unread(listErr)
}

// ownRecords are the files verilex itself writes in a step's evidence folder.
var ownRecords = []string{"stdout", "stderr", "exit"}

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
// the marker and is unread too, and one whose redacted copy the disk has no room for holds only the
// marker. An entry a project pattern did not finish on is unread, and keeps its bytes but for the
// secrets the other patterns found. It calls redacting before it changes an entry that held a secret.
// A file that changed on every scan (errChanged) holds no secret it found, so it becomes the
// marker without a call, and is unread.
func scanEntry(dir *dirFD, name string, est unix.Stat_t, patterns secrets, redacting func() error) (held, large bool, err error) {
	kind := uint32(est.Mode) & unix.S_IFMT
	if kind == unix.S_IFLNK {
		target, linkErr := dir.readlink(name)
		if linkErr != nil {
			return false, false, unread(linkErr)
		}
		named, slow := redact([]byte(target), patterns)
		if named != nil {
			if err = redacting(); err != nil {
				return true, false, err
			}
			return true, false, leaveMarker(dir, name, 0o600, nil)
		}
		// The link's content is still scanned when a pattern did not finish on its target path.
		defer func() { err = cmp.Or(err, slow) }()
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
			return false, found.large, unread(cmp.Or(readErr, found.slow))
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
		return false, found.large, unread(cmp.Or(readErr, found.slow))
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
	} else if noSpace(err) {
		// The disk has no room for the copy.
		err = leaveMarker(dir, name, mode, nil)
	} else if err == nil {
		err = unread(found.slow)
	}
	return true, found.large, err
}

// leaveMarker replaces name inside dir with a file holding only the marker. The entry is unread
// when readErr is set. On a disk with no room for even the marker, the entry's own bytes, which the
// marker replaces anyway, make room for it, and an entry that cannot make room is removed.
func leaveMarker(dir *dirFD, name string, mode fs.FileMode, readErr error) error {
	err := dir.swapFile(name, []byte(redacted), mode)
	if noSpace(err) {
		dir.empty(name)
		err = dir.swapFile(name, []byte(redacted), mode)
	}
	if noSpace(err) {
		err = dir.unlink(name)
	}
	if err != nil {
		return err
	}
	return unread(readErr)
}

// noSpace reports whether err is a write the disk, a quota or a file size limit has no room for.
func noSpace(err error) bool {
	return errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) || errors.Is(err, unix.EFBIG)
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

// readReport reads a step's stdout after the scan, which also reads a log the step closed. When a
// read fails, it returns the bytes read before it with the error.
func readReport(evDir *dirFD) ([]byte, error) {
	st, err := evDir.lstat("stdout")
	if err != nil {
		return nil, err
	}
	mode := uint32(st.Mode) & 0o7777
	if !soleRegular(st) {
		// Another name of the file can lie outside the evidence, so its mode stays as it is.
		mode |= 0o400
	}
	f, err := openRegularForScan(evDir, "stdout", mode)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// redactReport redacts the values a word reported, judged from stdout as written, and replaces the
// whole of stdout, redacted by the scan, when decoding report still shows a secret, as with a project
// pattern anchored to a whole value, whose place in the file is unknown. It names in found such a
// secret, a stdout that is no longer there to replace, and a pattern that did not finish.
func redactReport(j *verdict.Judgment, report []byte, evDir *dirFD, patterns secrets, found *Scan) error {
	// Every field counts, not only those verilex records: a secret in any of them stays in stdout.
	var decoded any
	_ = json.Unmarshal(report, &decoded)
	_, hidden, slow := redactValue(decoded, patterns)
	for _, value := range []*any{&j.Reason, &j.Observation, &j.Detail} {
		clean, _, valueSlow := redactValue(*value, patterns)
		*value, slow = clean, cmp.Or(slow, valueSlow)
	}
	if failure, ok := unreadable(slow); ok {
		found.unreadEntry("stdout", failure)
	}
	if !hidden {
		return nil
	}
	if found.Leak == "" {
		found.Leak = "stdout"
	}
	err := replaceWholeIn(evDir, "stdout")
	if errors.Is(err, errLink) || errors.Is(err, fs.ErrNotExist) {
		failure, _ := unreadable(unread(err))
		found.unreadEntry("stdout", failure)
		return nil
	}
	return err
}

// redactError returns err with every secret in its text replaced, or only the marker when a pattern
// did not finish on it.
func redactError(err error, patterns secrets) error {
	clean, slow := redact([]byte(err.Error()), patterns)
	if slow != nil {
		return errors.New(redacted)
	}
	if clean != nil {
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
	return leaveMarker(dir, name, fs.FileMode(st.Mode&0o777), nil)
}

// redactValue returns a decoded JSON value with every pattern match in its strings and keys
// replaced, and whether anything matched. A string a pattern did not finish on is replaced whole, and
// the error names the first such pattern.
func redactValue(v any, patterns secrets) (clean any, found bool, slow error) {
	inner := func(v any) any {
		clean, innerFound, innerSlow := redactValue(v, patterns)
		found, slow = found || innerFound, cmp.Or(slow, innerSlow)
		return clean
	}
	switch v := v.(type) {
	case string:
		clean, slow := redact([]byte(v), patterns)
		if slow != nil {
			return redacted, clean != nil, slow
		}
		if clean != nil {
			return string(clean), true, nil
		}
	case []any:
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = inner(item)
		}
		return result, found, slow
	case map[string]any:
		result := make(map[string]any, len(v))
		// Sorted keys number alike keys the same way on every run.
		for _, key := range slices.Sorted(maps.Keys(v)) {
			cleanKey := inner(key).(string)
			// Keys that redact alike keep every value under a numbered name.
			name := cleanKey
			for n := 2; ; n++ {
				if _, taken := result[name]; !taken {
					break
				}
				name = fmt.Sprintf("%s-%d", cleanKey, n)
			}
			result[name] = inner(v[key])
		}
		return result, found, slow
	}
	return v, false, nil
}

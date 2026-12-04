package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/DereKk8/verilex/internal/dictionary"
	"github.com/DereKk8/verilex/internal/verdict"
	"github.com/dlclark/regexp2"
	"golang.org/x/sys/unix"
)

// Each pattern matches the whole secret, because redact replaces what it matches: a private key
// block runs to its END line, or to the end of the file when that line is missing. A token starts
// where an identifier cannot go on: `\b` would miss one after `_` or a non-ASCII letter, as in
// MY_ghp_... or éghp_..., and an encoded byte ends in a letter or digit: a URL escape, once or
// more (%3D, %253D), a quoted-printable one (=3D), or a backslash escape (\n, \x3d, \075,
// \u003c, \U0000003c).
const tokenStart = `(?:(?<![A-Za-z0-9])|(?<=%(?:25)*[0-9A-Fa-f]{2})|(?<==[0-9A-F]{2})|(?<=\\(?:[abefnrtv]|[0-7]{1,3}|x[0-9A-Fa-f]{1,2}|u[0-9A-Fa-f]{4}|U[0-9A-Fa-f]{8})))`

var secretPatterns = []string{
	`-----BEGIN [A-Z ]*PRIVATE KEY-----(?:[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----|[\s\S]*)`,
	tokenStart + `gh[pousr]_[A-Za-z0-9]{36,}`,
	tokenStart + `github_pat_[A-Za-z0-9_]{22,}`,
	tokenStart + `AKIA[0-9A-Z]{16}(?![A-Za-z0-9])`,
	tokenStart + `xox[abprs]-[A-Za-z0-9-]{10,}`,
	tokenStart + `sk-ant-[A-Za-z0-9_-]{20,}`,
}

// redacted stands in for every secret verilex finds in evidence.
const redacted = "[redacted]"

func patterns(project dictionary.Project) ([]*regexp2.Regexp, error) {
	result := []*regexp2.Regexp{}
	for _, pattern := range secretPatterns {
		r, err := dictionary.CompilePattern(pattern)
		if err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return append(result, project.SecretPatterns...), nil
}

// Scan is what the scan of a step's evidence found, each entry by its redacted name.
type Scan struct {
	// Leak is the first entry that held a secret.
	Leak string `json:"leak,omitempty"`
	// Unread is the first entry verilex could not read, such as a file another user owns.
	Unread string `json:"unread,omitempty"`
}

// Cause is why the scan makes its step inconclusive, or "" when nothing does. Evidence verilex
// cannot read may hold a secret, so it never passes as clean.
func (s Scan) Cause() string {
	if s.Leak != "" {
		return "secret pattern in evidence " + s.Leak
	}
	if s.Unread != "" {
		return "cannot scan evidence " + s.Unread + ": permission denied"
	}
	return ""
}

// scanDir redacts every secret pattern match in the names and files under dir and names,
// redacted, the first entry that held one. Every open, read, chmod, redaction and rename stays
// on directory handles opened with O_DIRECTORY|O_NOFOLLOW, so a concurrent swap of any folder on
// the path cannot steer it outside. A link in place of verilex's own top-level records (stdout,
// stderr, exit) is refused and marked unreadable. A directory the word left closed is opened via
// its handle for the scan and restored before returning; an entry verilex cannot open even so is
// named and skipped, and the rest is still scanned.
// When hold is set, scanDir calls it once with the leak found, before the first redaction: a
// caller that must not lose the leak saves it there, because a redacted secret is no longer found.
func scanDir(dir *dirFD, patterns []*regexp2.Regexp, hold func(Scan) error) (found Scan, err error) {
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
	patterns []*regexp2.Regexp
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
		return err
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
		return err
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
			return statErr
		}
		kind := uint32(est.Mode) & unix.S_IFMT
		if isRoot && !soleRegular(est) && (origName == "stdout" || origName == "stderr" || origName == "exit") {
			if found.Unread == "" {
				found.Unread = name
			}
			continue
		}
		if kind == unix.S_IFDIR {
			sub, subOrigMode, subChmodded, openErr := openDirForScan(dir, origName, uint32(est.Mode)&0o7777)
			if openErr != nil {
				if errors.Is(openErr, fs.ErrPermission) {
					if found.Unread == "" {
						found.Unread = name
					}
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
				if errors.Is(scanErr, fs.ErrPermission) {
					if found.Unread == "" {
						found.Unread = name
					}
					continue
				}
				return scanErr
			}
			continue
		}
		held, fileErr := scanEntry(dir, origName, est, patterns, func() error { return s.redacting(name) })
		if held && found.Leak == "" {
			found.Leak = name
		}
		if held && errors.Is(fileErr, fs.ErrPermission) {
			// Evidence another user owns, such as a container's root, cannot be rewritten: the
			// leak is still named, so the run stays inconclusive.
			continue
		}
		if errors.Is(fileErr, fs.ErrPermission) {
			if found.Unread == "" {
				found.Unread = name
			}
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
// any. A link stays a link unless its target path or content holds a secret: then it becomes a
// file holding only the marker, because the target lies outside what the word wrote and none of
// it is copied into the evidence. A link verilex cannot follow holds nothing it could read, and a
// link to a directory is not followed: its target lies outside the evidence and can be of any size.
// It calls redacting before it changes the entry.
func scanEntry(dir *dirFD, name string, est unix.Stat_t, patterns []*regexp2.Regexp, redacting func() error) (bool, error) {
	kind := uint32(est.Mode) & unix.S_IFMT
	if kind == unix.S_IFLNK {
		target, err := dir.readlink(name)
		if err != nil {
			return false, err
		}
		named, err := redact([]byte(target), patterns)
		if err != nil {
			return false, err
		}
		if named != nil {
			if err = redacting(); err != nil {
				return true, err
			}
			return true, dir.swapFile(name, []byte(redacted), 0o600)
		}
		fd, err := openatRaw(dir.fd, name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return false, nil
		}
		var tst unix.Stat_t
		if fstatRaw(fd, &tst) != nil || uint32(tst.Mode)&unix.S_IFMT != unix.S_IFREG {
			_ = unix.Close(fd)
			return false, nil
		}
		_ = unix.SetNonblock(fd, false)
		f := os.NewFile(uintptr(fd), filepath.Join(dir.path, name))
		data, readErr := io.ReadAll(f)
		_ = f.Close()
		if readErr != nil {
			return false, nil
		}
		clean, err := redact(data, patterns)
		if err != nil || clean == nil {
			return false, err
		}
		if err = redacting(); err != nil {
			return true, err
		}
		return true, dir.swapFile(name, []byte(redacted), 0o600)
	}
	if kind != unix.S_IFREG {
		return false, nil
	}
	data, err := readRegularForScan(dir, name, uint32(est.Mode)&0o7777)
	if err != nil {
		return false, err
	}
	clean, err := redact(data, patterns)
	if err != nil || clean == nil {
		return false, err
	}
	if err = redacting(); err != nil {
		return true, err
	}
	return true, dir.swapFile(name, clean, fs.FileMode(est.Mode&0o777))
}

func readRegularForScan(dir *dirFD, name string, origMode uint32) ([]byte, error) {
	data, err := dir.readFileNoFollow(name)
	if !errors.Is(err, fs.ErrPermission) || errors.Is(err, errLink) || origMode&0o400 == 0o400 {
		return data, err
	}
	if chmodErr := dir.chmodNoFollow(name, origMode|0o400); chmodErr != nil {
		return nil, err
	}
	f, openErr := dir.openFileNoFollow(name, unix.O_RDONLY, 0)
	if openErr != nil {
		_ = dir.chmodNoFollow(name, origMode)
		return nil, openErr
	}
	data, err = io.ReadAll(f)
	if restoreErr := fchmodRaw(int(f.Fd()), origMode); err == nil {
		err = restoreErr
	}
	_ = f.Close()
	return data, err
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
func redactJudgment(j *verdict.Judgment, stdout []byte, evDir *dirFD, patterns []*regexp2.Regexp) (bool, error) {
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
func redactError(err error, patterns []*regexp2.Regexp) error {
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
func redactValue(v any, patterns []*regexp2.Regexp) (any, bool, error) {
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

// redact returns data with every pattern match replaced, or nil when nothing matched. Bytes
// that are not UTF-8 match as U+FFFD and are kept outside a match. The patterns also run on data
// with its JSON escapes decoded, as decoding would show it, so a token written as ghp\u005f... is
// found in any file and in a report verilex cannot decode whole, and the escapes it spans are
// replaced. A match of no text marks a secret whose extent is unknown, so the whole file is
// replaced.
func redact(data []byte, patterns []*regexp2.Regexp) ([]byte, error) {
	spans := [][2]int{}
	var t text
	for _, unescape := range []bool{false, true} {
		if unescape && bytes.IndexByte(data, '\\') < 0 {
			break
		}
		// The decoded text is never longer than the one as written, so it takes over its memory.
		t = decode(data, unescape, t)
		if unescape && !t.escaped {
			break
		}
		for _, pattern := range patterns {
			m, err := pattern.FindRunesMatch(t.runes)
			for ; m != nil && err == nil; m, err = pattern.FindNextMatch(m) {
				if m.Length == 0 {
					return []byte(redacted), nil
				}
				spans = append(spans, [2]int{t.offsets[m.Index], t.offsets[m.Index+m.Length]})
			}
			if err != nil {
				return nil, err
			}
		}
	}
	if len(spans) == 0 {
		return nil, nil
	}
	slices.SortFunc(spans, func(a, b [2]int) int { return a[0] - b[0] })
	clean, at := []byte{}, 0
	for _, span := range spans {
		if span[1] <= at {
			continue
		}
		if span[0] >= at {
			clean = append(append(clean, data[at:span[0]]...), redacted...)
		}
		at = span[1]
	}
	return append(clean, data[at:]...), nil
}

// text is data as runes, with the offset in data where each rune starts and, last, len(data).
type text struct {
	runes   []rune
	offsets []int
	// escaped reports that at least one rune stands for a JSON escape.
	escaped bool
}

// decode returns data as text, in the memory of reuse when it has room. With unescape, each JSON
// escape becomes the rune it stands for, as encoding/json decodes it, and its offset is where the
// escape starts.
func decode(data []byte, unescape bool, reuse text) text {
	t := text{runes: reuse.runes[:0], offsets: reuse.offsets[:0]}
	if cap(t.offsets) < len(data)+1 {
		t = text{runes: make([]rune, 0, len(data)), offsets: make([]int, 0, len(data)+1)}
	}
	for i := 0; i < len(data); {
		r, size := utf8.DecodeRune(data[i:])
		if unescape && r == '\\' {
			if e, n := unescapeAt(data[i:]); n > 0 {
				r, size, t.escaped = e, n, true
			}
		}
		t.runes, t.offsets = append(t.runes, r), append(t.offsets, i)
		i += size
	}
	t.offsets = append(t.offsets, len(data))
	return t
}

// unescapeAt returns the rune the JSON escape at the start of data stands for and the escape's
// length, or a length of 0 when data does not start with one. Two escaped UTF-16 surrogates make
// one rune, and a lone surrogate stands for U+FFFD.
func unescapeAt(data []byte) (rune, int) {
	if len(data) < 2 {
		return 0, 0
	}
	if i := strings.IndexByte(`"\/bfnrt`, data[1]); i >= 0 {
		return rune("\"\\/\b\f\n\r\t"[i]), 2
	}
	r := utf16Unit(data)
	if r < 0 {
		return 0, 0
	}
	if !utf16.IsSurrogate(r) {
		return r, 6
	}
	if pair := utf16.DecodeRune(r, utf16Unit(data[6:])); pair != utf8.RuneError {
		return pair, 12
	}
	return utf8.RuneError, 6
}

// utf16Unit returns the code unit of the \uXXXX escape at the start of data, or -1.
func utf16Unit(data []byte) rune {
	if len(data) < 6 || data[0] != '\\' || data[1] != 'u' {
		return -1
	}
	n, err := strconv.ParseUint(string(data[2:6]), 16, 16)
	if err != nil {
		return -1
	}
	return rune(n)
}

package runner

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/DereKk8/verilex/internal/dictionary"
	"github.com/dlclark/regexp2"
)

// Each built-in pattern matches the whole secret, because redact replaces what it matches: a
// private key block runs to its END line, or to the end of the text when that line is missing. A
// token starts where an identifier cannot go on: `\b` would miss one after `_` or a non-ASCII
// letter, as in MY_ghp_... or éghp_..., and an encoded byte ends in a letter or digit: a URL
// escape, once or more (%3D, %253D), a quoted-printable one (=3D, =3d), or a backslash escape (\n,
// \x3d, \075, \u003c, \U0000003c). A URL escape encoded more than once is one `%` here, because
// fill reads the '5' that ends each `%25` as another '%'.
const tokenStart = `(?:(?<![A-Za-z0-9])|(?<=%[0-9A-Fa-f]{2})|(?<==[0-9A-Fa-f]{2})|(?<=\\(?:[abefnrtv]|[0-7]{1,3}|x[0-9A-Fa-f]{1,2}|u[0-9A-Fa-f]{4}|U[0-9A-Fa-f]{8})))`

// builtinParts are the built-in patterns in the parts a scan needs to find them in a text of any
// size, one window at a time. A match starts with head, which never spans more than guard runes.
// A token then goes on over every rune of its tail class. In a key block, head and end are how its
// first and last lines start, and each line goes on over a run of [A-Z ] that ends in keyLine; the
// block runs to the end of the first such end line, or to the end of the text. As one pattern, a
// token is head+tail+`*`, and a key block is
// `-----BEGIN [A-Z ]*PRIVATE KEY-----(?:[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----|[\s\S]*)`.
var builtinParts = []struct{ head, tail, end string }{
	{head: `-----BEGIN `, end: `-----END `},
	{head: tokenStart + `gh[pousr]_[A-Za-z0-9]{36}`, tail: `[A-Za-z0-9]`},
	{head: tokenStart + `github_pat_[A-Za-z0-9_]{22}`, tail: `[A-Za-z0-9_]`},
	{head: tokenStart + `AKIA[0-9A-Z]{16}(?![A-Za-z0-9])`},
	{head: tokenStart + `xox[abprs]-[A-Za-z0-9-]{10}`, tail: `[A-Za-z0-9-]`},
	{head: tokenStart + `sk-ant-[A-Za-z0-9_-]{20}`, tail: `[A-Za-z0-9_-]`},
}

// keyLine ends the first and the last line of a key block; its letters end the line's run of
// [A-Z ].
const keyLine = "PRIVATE KEY-----"

const (
	// window is about how many runes of a text a scan holds at once for the built-in patterns.
	window = 1 << 20
	// guard is how far past its start a built-in head, with its lookahead, or the dashes that end
	// a key line can reach.
	guard = 64
	// context is how far before the place where its search goes on a built-in pattern can read:
	// the longest escape tokenStart looks back over, or the letters of keyLine.
	context = 16
	// projectCap is the largest file a project pattern scans. A project pattern can depend on the
	// whole text, so it never runs in windows.
	projectCap = 16 << 20
	// searchFloor is the shortest limit a project pattern gets for one text.
	searchFloor = time.Second / 4
)

// searchLimit is how long a project pattern may search one text. A pattern that backtracks can take
// longer than anyone waits, and a pattern that ends in time must not be cut off, also on a busy
// machine: on a 16 MiB file the usual ones take under 4 s, and one that reads every word of a
// base64 file twice takes 23 s. Only the test build changes it (faults.go).
var searchLimit = time.Minute

// redacted stands in for every secret verilex finds in evidence.
const redacted = "[redacted]"

// builtin is one built-in pattern, compiled from its parts.
type builtin struct {
	head *regexp2.Regexp
	// tail matches the run of a token's last character class at its start, or is nil.
	tail *regexp2.Regexp
	// end matches the start of a key block's end line, or is nil.
	end *regexp2.Regexp
}

// secrets is what the scan looks for: the built-in patterns, which it finds in a text of any size,
// and a project's, which run on a whole text of at most limit bytes.
type secrets struct {
	builtin []builtin
	project []*projectPattern
	// window is how many runes the built-in patterns read at once.
	window int
	// limit is projectCap for a file, and the text's own length for one already in memory.
	limit int64
}

// projectPattern is one project pattern. Each text it does not finish halves the limit for the next
// one, and once such texts took it budget in all, it searches no other, so a run ends however many
// texts the pattern backtracks on without end.
type projectPattern struct {
	re *regexp2.Regexp
	// limit is how long it may search the next text.
	limit, budget time.Duration
}

func newProjectPattern(re *regexp2.Regexp) *projectPattern {
	return &projectPattern{re: re, limit: searchLimit, budget: 3 * searchLimit}
}

// search calls match with each match in text, until match returns false, and reports whether the
// pattern finished in time. The library's own timeout error quotes the whole text, so it goes nowhere.
func (p *projectPattern) search(text []rune, match func(*regexp2.Match) bool) bool {
	if p.budget <= 0 {
		return false
	}
	var m *regexp2.Match
	start := time.Now()
	for {
		p.re.MatchTimeout = p.limit - time.Since(start)
		if p.re.MatchTimeout <= 0 {
			break
		}
		var err error
		if m == nil {
			m, err = p.re.FindRunesMatch(text)
		} else {
			m, err = p.re.FindNextMatch(m)
		}
		if err != nil {
			break
		}
		if m == nil || !match(m) {
			return true
		}
	}
	p.limit, p.budget = max(p.limit/2, searchFloor), p.budget-time.Since(start)
	return false
}

func patterns(project dictionary.Project) (secrets, error) {
	s := secrets{window: window, limit: projectCap}
	for _, shared := range project.SecretPatterns {
		// A search sets the pattern's time limit, and runs that share a project run at once.
		own, err := dictionary.CompilePattern(shared.String())
		if err != nil {
			return secrets{}, err
		}
		s.project = append(s.project, newProjectPattern(own))
	}
	for _, parts := range builtinParts {
		b, err := builtin{}, error(nil)
		compile := func(pattern string) *regexp2.Regexp {
			r, compileErr := dictionary.CompilePattern(pattern)
			err = errors.Join(err, compileErr)
			return r
		}
		b.head = compile(parts.head)
		if parts.tail != "" {
			b.tail = compile(`\G` + parts.tail + `*`)
		}
		if parts.end != "" {
			b.end = compile(parts.end)
		}
		if err != nil {
			return secrets{}, err
		}
		s.builtin = append(s.builtin, b)
	}
	return s, nil
}

// tooLarge reports whether a text of n bytes is too large for the project patterns.
func (s secrets) tooLarge(n int64) bool { return len(s.project) > 0 && n > s.limit }

// unchecked names the project patterns a file over projectCap is not scanned for, by their place
// in secret_patterns: a pattern may be the secret itself, written literally.
func (s secrets) unchecked() string {
	name := "project secret_patterns[0]"
	if more := len(s.project) - 1; more > 0 {
		name += fmt.Sprintf(" and %d more", more)
	}
	return name
}

// span is where a secret lies in the bytes as written: from its first byte up to its end.
type span [2]int64

// finding is what find found in a text.
type finding struct {
	spans []span
	// whole is a secret whose extent is unknown: a project pattern match of no text, or a text that
	// changed after the scan found a secret in it.
	whole bool
	// large is a file over projectCap, which the project patterns did not scan.
	large bool
	// slow, when set, names a project pattern that did not finish in time. Every other pattern
	// searched the text, and spans holds what each one found.
	slow error
	// again reports that a read after the first one failed, so a pattern missed bytes the first got.
	again bool
	// size and sum are the length and SHA-256 of the bytes the scan read: every pattern read the
	// same ones, and a rewrite copies no other byte.
	size int64
	sum  [sha256.Size]byte
}

// errChanged is a text whose bytes changed between two reads of one scan, so what it holds now
// was never scanned.
var errChanged = errors.New("changed while verilex scanned it")

// scanAttempts is how many times find scans a text that changes between its reads, or that only
// failed after its first read, before it gives up.
const scanAttempts = 3

// reread reads the bytes of r that the scan read first, hashed into the returned hash.
func (f finding) reread(r io.Reader) (io.Reader, hash.Hash) {
	h := sha256.New()
	return io.TeeReader(io.LimitReader(r, f.size), h), h
}

// same reports whether n bytes hashed into h are the ones the scan read first.
func (f finding) same(h hash.Hash, n int64) bool {
	return n == f.size && [sha256.Size]byte(h.Sum(nil)) == f.sum
}

func (f finding) found() bool { return f.whole || len(f.spans) > 0 }

// changed is the result for a text that a later read of the scan found changed: the whole text
// when the scan found a secret in any read of it, so no byte of the file survives a redaction,
// and errChanged otherwise, so find scans it again.
func (f finding) changed() (finding, error) {
	if !f.found() {
		return f, errChanged
	}
	f.whole = true
	return f, nil
}

// find returns where the secret patterns match in the text r reads from its start. Bytes that are
// not UTF-8 match as U+FFFD and are kept outside a match. The patterns also run on the text with
// its JSON escapes decoded, as decoding would show it, so a token written as ghp\u005f... is found
// in any file and in a report verilex cannot decode whole, and a match spans the escapes it covers.
// size is the text's length as its file reports it, only to size the buffers: a procfs file
// reports 0 and cannot seek to its end, so the scan never asks the text itself.
//
// The text is the bytes the first read finds, up to where a file ended when that read began (see
// firstRead): a later read sees only that many, so bytes a live writer appends are not part of it.
// When a later read finds those bytes changed, as when a live writer truncates or rewrites the
// file, a text in which any read found a secret is whole, and any other text is scanned again from
// its start, up to scanAttempts times in all, and is then errChanged. When a read fails, every
// pattern still searches the bytes read before it, and find returns its error with the secrets found.
// When a read after the first one fails and no secret was found, find scans the text again, as often
// as one that changes, because a pattern missed bytes that can be read.
func (s secrets) find(r io.ReadSeeker, size int64) (finding, error) {
	for attempt := 1; ; attempt++ {
		f, err := s.findOnce(r, size)
		if !errors.Is(err, errChanged) && (!f.again || f.found()) || attempt == scanAttempts {
			return f, err
		}
	}
}

// findOnce is one attempt of find.
func (s secrets) findOnce(r io.ReadSeeker, size int64) (finding, error) {
	f := finding{}
	var readErr error
	length := int64(64 << 10)
	if size > 0 {
		length = size
	}
	escaped, chunk := false, make([]byte, max(escapeMax, min(64<<10, length)))
	for _, unescape := range []bool{false, true} {
		if unescape && !escaped {
			break
		}
		if _, err := r.Seek(0, io.SeekStart); err != nil {
			return f, err
		}
		d, h := &decoder{unescape: unescape, chunk: chunk}, sha256.New()
		if unescape {
			d.r, h = f.reread(r)
		} else if first, err := newFirstRead(r); err != nil {
			return f, err
		} else {
			d.r = io.TeeReader(first, h)
		}
		spans, err := findBuiltins(d, s.builtin, s.window, int(min(length, int64(s.window)+2*guard)))
		f.spans, readErr = append(f.spans, spans...), cmp.Or(readErr, err)
		if !unescape {
			f.size, f.sum = d.at, [sha256.Size]byte(h.Sum(nil))
			if err != nil && f.size == 0 {
				return f, err
			}
		} else if err != nil {
			f.again = true
		} else if !f.same(h, d.at) {
			return f.changed()
		}
		length, escaped = d.at, d.escaped
	}
	if len(s.project) == 0 {
		return f, readErr
	}
	if s.tooLarge(f.size) {
		f.large = true
		return f, readErr
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return f, cmp.Or(readErr, err)
	}
	reader, h := f.reread(r)
	data, err := io.ReadAll(reader)
	if err != nil {
		f.again = true
	} else if !f.same(h, int64(len(data))) {
		return f.changed()
	}
	if readErr = cmp.Or(readErr, err); len(data) == 0 && readErr != nil {
		return f, readErr
	}
	spans, whole, slow := findWhole(data, s.project)
	f.spans, f.whole, f.slow = append(f.spans, spans...), whole, slow
	return f, readErr
}

// firstRead reads a file up to where it ended when the read began, so a writer that appends faster
// than the patterns run cannot keep the scan from ending.
type firstRead struct {
	r    io.Reader
	stat func() (fs.FileInfo, error)
	// at is how many bytes were read, and end is where the read ends, or 0 while no stat has given
	// the file a length.
	at, end int64
}

// newFirstRead returns the first read of r, which is r itself when r is not a file.
func newFirstRead(r io.Reader) (io.Reader, error) {
	file, ok := r.(interface{ Stat() (fs.FileInfo, error) })
	if !ok {
		return r, nil
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return &firstRead{r: r, stat: file.Stat, end: info.Size()}, nil
}

func (f *firstRead) Read(p []byte) (int, error) {
	if f.end > 0 {
		if f.at >= f.end {
			return 0, io.EOF
		}
		p = p[:min(int64(len(p)), f.end-f.at)]
	}
	n, err := f.r.Read(p)
	f.at += int64(n)
	if f.end > 0 || n == 0 || err != nil {
		return n, err
	}
	// A file without a length gave bytes: a writer has started to fill it, and it has a length now,
	// or it is one that never reports a length, as in procfs, and is read to its end.
	info, err := f.stat()
	if err != nil {
		return n, err
	}
	if info.Size() > 0 {
		f.end = max(f.at, info.Size())
	}
	return n, nil
}

// findWhole returns where patterns match in data read as one text, and whether one matched no
// text. The error names, by its place in the list, a pattern that did not finish in time.
func findWhole(data []byte, patterns []*projectPattern) (spans []span, whole bool, slow error) {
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
		for i, pattern := range patterns {
			finished := pattern.search(t.runes, func(m *regexp2.Match) bool {
				if whole = m.Length == 0; !whole {
					spans = append(spans, span{int64(t.offsets[m.Index]), int64(t.offsets[m.Index+m.Length])})
				}
				return !whole
			})
			if whole {
				return nil, true, nil
			}
			if !finished && slow == nil {
				slow = fmt.Errorf("project secret_patterns[%d] timed out", i)
			}
		}
	}
	return spans, false, slow
}

// progress is how far one built-in pattern has searched a text.
type progress struct {
	// at is the rune where its search goes on.
	at int64
	// open is a match whose end is not found yet; start is its first byte.
	open  bool
	start int64
	// line is a key line whose start matched and whose run of [A-Z ] goes on at at: the block's
	// first line, or its end line when the match is open.
	line bool
}

// findBuiltins returns where the built-in patterns match in the text d decodes, holding about
// size runes of it at a time, in room for that many to start with. Each pattern searches the text
// as one: a match counts only when every attempt that could start before it was decided in the
// window, so the matches are those the pattern finds in the whole text. When a read of the text
// fails, it returns the error with the matches in the bytes read before it.
func findBuiltins(d *decoder, builtins []builtin, size, room int) ([]span, error) {
	w := &runes{size: size, text: make([]rune, 0, room), offsets: make([]int64, 0, room)}
	state := make([]progress, len(builtins))
	spans := []span{}
	for {
		w.fill(d)
		hi := w.lo + int64(len(w.text))
		// An attempt that starts before cut never reads past the window.
		cut := hi - guard
		if d.done {
			cut = hi
		}
		for i, b := range builtins {
			search := w.searchToken
			if b.end != nil {
				search = w.searchKey
			}
			found, err := search(&state[i], b, cut, d.done)
			if err != nil {
				return nil, err
			}
			spans = append(spans, found...)
		}
		if d.done {
			return spans, d.err
		}
		keep := hi
		for _, st := range state {
			keep = min(keep, max(w.lo, st.at-context))
		}
		w.drop(keep)
	}
}

// runes is the window of a text a scan holds: text[i] is rune lo+i, which starts at byte
// offsets[i]; end is the byte offset just past the window.
type runes struct {
	text    []rune
	offsets []int64
	lo, end int64
	size    int
	// percent is how much of a `%25` escape the last rune read ends: '%', "%2", or none of it.
	percent int
}

// fill reads runes into the window: up to size of them, or half that more than it keeps. It
// reads the '5' that ends a `%25` as the '%' the escape stands for, so a token after a byte that is
// URL-encoded any number of times starts after `%` and two hex digits, a bounded distance: in
// `%25253Dghp_...` the token follows `%3D`. No other pattern reads that '5': it can neither be
// part of a token or a key line, which have no '%', nor hide where a token starts.
func (w *runes) fill(d *decoder) {
	limit := max(w.size, len(w.text)+w.size/2)
	for len(w.text) < limit {
		r, at := d.next()
		if d.done {
			break
		}
		switch {
		case r == '%':
			w.percent = 1
		case w.percent == 1 && r == '2':
			w.percent = 2
		case w.percent == 2 && r == '5':
			r, w.percent = '%', 1
		default:
			w.percent = 0
		}
		w.text, w.offsets = append(w.text, r), append(w.offsets, at)
	}
	w.end = d.at
}

// offset is the byte offset where rune i starts, or the end of the window.
func (w *runes) offset(i int64) int64 {
	if i-w.lo < int64(len(w.text)) {
		return w.offsets[i-w.lo]
	}
	return w.end
}

// searchToken finds the matches of one token pattern that the window decides, from where st left
// off.
func (w *runes) searchToken(st *progress, b builtin, cut int64, done bool) ([]span, error) {
	hi := w.lo + int64(len(w.text))
	found := []span{}
	for {
		if st.open {
			m, err := b.tail.FindRunesMatchStartingAt(w.text, int(st.at-w.lo))
			if err != nil {
				return nil, err
			}
			if m != nil {
				st.at += int64(m.Length)
			}
			if st.at == hi && !done {
				// The token may go on past the window.
				return found, nil
			}
			found, st.open = append(found, span{st.start, w.offset(st.at)}), false
			continue
		}
		m, err := b.head.FindRunesMatchStartingAt(w.text, int(st.at-w.lo))
		if err != nil {
			return nil, err
		}
		if m == nil || (!done && w.lo+int64(m.Index) >= cut) {
			st.at = max(st.at, cut)
			return found, nil
		}
		st.start, st.at = w.offset(w.lo+int64(m.Index)), w.lo+int64(m.Index+m.Length)
		if b.tail == nil {
			found = append(found, span{st.start, w.offset(st.at)})
			continue
		}
		st.open = true
	}
}

// searchKey finds the key blocks that the window decides, from where st left off. A line that
// starts like a key line and does not end like one holds no other line's start, because its run of
// [A-Z ] has no dash, so the search goes on after the run.
func (w *runes) searchKey(st *progress, b builtin, cut int64, done bool) ([]span, error) {
	hi := w.lo + int64(len(w.text))
	found := []span{}
	for {
		if st.line {
			for st.at < hi && isKeyLetter(w.text[st.at-w.lo]) {
				st.at++
			}
			if st.at >= cut && !done {
				// The run, or the dashes after it, may go on past the window.
				return found, nil
			}
			st.line = false
			// The window holds keyLine's letters: it keeps context runes before at.
			dashes := st.at + int64(len("-----"))
			if dashes > hi || string(w.text[dashes-int64(len(keyLine))-w.lo:dashes-w.lo]) != keyLine {
				continue
			}
			st.at = dashes
			if st.open {
				found = append(found, span{st.start, w.offset(st.at)})
			}
			st.open = !st.open
			continue
		}
		start := b.head
		if st.open {
			start = b.end
		}
		m, err := start.FindRunesMatchStartingAt(w.text, int(st.at-w.lo))
		if err != nil {
			return nil, err
		}
		if m == nil || (!done && w.lo+int64(m.Index) >= cut) {
			st.at = max(st.at, cut)
			if st.open && done {
				// A key block without an end line runs to the end of the text.
				found, st.open = append(found, span{st.start, w.end}), false
			}
			return found, nil
		}
		if !st.open {
			st.start = w.offset(w.lo + int64(m.Index))
		}
		st.line, st.at = true, w.lo+int64(m.Index+m.Length)
	}
}

// isKeyLetter reports whether r is in [A-Z ], the class a key line goes on over.
func isKeyLetter(r rune) bool { return r == ' ' || 'A' <= r && r <= 'Z' }

// drop forgets the runes before keep.
func (w *runes) drop(keep int64) {
	n := keep - w.lo
	w.text = w.text[:copy(w.text, w.text[n:])]
	w.offsets = w.offsets[:copy(w.offsets, w.offsets[n:])]
	w.lo = keep
}

// decoder reads a text rune by rune. With unescape, each JSON escape becomes the rune it stands
// for, as encoding/json decodes it, at the offset where the escape starts.
type decoder struct {
	r        io.Reader
	unescape bool
	// buf holds the bytes read but not yet decoded, from byte offset at, in chunk, which has
	// room for escapeMax bytes at least.
	buf   []byte
	chunk []byte
	at    int64
	eof   bool
	// err is the read error that ended the text early, if any.
	err error
	// done is set once the text has no rune left.
	done bool
	// escaped reports that the text holds an escape that unescape decodes.
	escaped bool
}

// escapeMax is the longest JSON escape: a UTF-16 surrogate pair.
const escapeMax = 12

func (d *decoder) next() (rune, int64) {
	if len(d.buf) < escapeMax && !d.eof {
		n := copy(d.chunk, d.buf)
		for n < escapeMax && !d.eof {
			read, err := d.r.Read(d.chunk[n:])
			n += read
			if err != nil {
				d.eof = true
				if !errors.Is(err, io.EOF) {
					d.err = err
				}
			}
		}
		d.buf = d.chunk[:n]
	}
	if len(d.buf) == 0 {
		d.done = true
		return 0, d.at
	}
	r, size := utf8.DecodeRune(d.buf)
	if r == '\\' {
		if e, n := unescapeAt(d.buf); n > 0 {
			d.escaped = true
			if d.unescape {
				r, size = e, n
			}
		}
	}
	at := d.at
	d.buf, d.at = d.buf[size:], d.at+int64(size)
	return r, at
}

// redact returns data with every secret pattern match replaced, or nil when nothing matched. A
// match of no text marks a secret whose extent is unknown, so the whole of data is replaced.
// data is in memory already, so the project patterns scan it whatever its length. An error is a
// pattern that did not finish: data, and what redact returns, can then still hold a secret, so a
// caller must not record or print either.
func redact(data []byte, s secrets) ([]byte, error) {
	s.limit = int64(len(data))
	f, err := s.find(bytes.NewReader(data), s.limit)
	if err != nil || !f.found() {
		return nil, unread(cmp.Or(err, f.slow))
	}
	if f.whole {
		return []byte(redacted), nil
	}
	clean := &bytes.Buffer{}
	err = writeRedacted(clean, bytes.NewReader(data), f)
	return clean.Bytes(), unread(cmp.Or(err, f.slow))
}

// copyBlock is how many bytes writeRedacted reads and writes at once, so a text dense with
// secrets costs no system call per secret.
const copyBlock = 64 << 10

// writeRedacted copies the bytes f scanned from r to w with each span replaced by the marker.
// Spans that overlap or touch share one marker. Bytes past those the scan read are not copied,
// and r holding other bytes is errChanged, so w gets no byte the scan did not read. An error
// reading r is an unreadErr, and one writing w is not.
func writeRedacted(w io.Writer, r io.Reader, f finding) error {
	src, h := f.reread(entryReader{r})
	// The writer is hidden behind a plain io.Writer so the buffer never hands a copy to w whole.
	out, in := bufio.NewWriterSize(struct{ io.Writer }{w}, copyBlock), bufio.NewReaderSize(src, copyBlock)
	slices.SortFunc(f.spans, func(a, b span) int { return cmp.Compare(a[0], b[0]) })
	at := int64(0)
	for _, s := range f.spans {
		if s[1] <= at {
			continue
		}
		if s[0] >= at {
			if _, err := io.CopyN(out, in, s[0]-at); err != nil {
				return changed(err)
			}
			if _, err := out.WriteString(redacted); err != nil {
				return err
			}
			at = s[0]
		}
		if _, err := io.CopyN(io.Discard, in, s[1]-at); err != nil {
			return changed(err)
		}
		at = s[1]
	}
	if _, err := io.CopyN(out, in, f.size-at); err != nil {
		return changed(err)
	}
	if !f.same(h, f.size) {
		return errChanged
	}
	return out.Flush()
}

// entryReader reads an evidence entry: an error reading it is an unreadErr.
type entryReader struct{ io.Reader }

func (e entryReader) Read(p []byte) (int, error) {
	n, err := e.Reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = unread(err)
	}
	return n, err
}

// changed is err, or errChanged when the text ended before the bytes the scan read.
func changed(err error) error {
	if errors.Is(err, io.EOF) {
		return errChanged
	}
	return err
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

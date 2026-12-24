package runner

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/DereKk8/verilex/internal/dictionary"
	"github.com/dlclark/regexp2"
)

// wholeTokenStart is where a token starts, as one lookbehind over a whole text.
const wholeTokenStart = `(?:(?<![A-Za-z0-9])|(?<=%(?:25)*[0-9A-Fa-f]{2})|(?<==[0-9A-F]{2})|(?<=\\(?:[abefnrtv]|[0-7]{1,3}|x[0-9A-Fa-f]{1,2}|u[0-9A-Fa-f]{4}|U[0-9A-Fa-f]{8})))`

// wholeTextPatterns are the built-in patterns as one regex each, as verilex ran them on a whole
// text before it scanned in windows: the reference a windowed scan must agree with.
var wholeTextPatterns = []string{
	`-----BEGIN [A-Z ]*PRIVATE KEY-----(?:[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----|[\s\S]*)`,
	wholeTokenStart + `gh[pousr]_[A-Za-z0-9]{36,}`,
	wholeTokenStart + `github_pat_[A-Za-z0-9_]{22,}`,
	wholeTokenStart + `AKIA[0-9A-Z]{16}(?![A-Za-z0-9])`,
	wholeTokenStart + `xox[abprs]-[A-Za-z0-9-]{10,}`,
	wholeTokenStart + `sk-ant-[A-Za-z0-9_-]{20,}`,
}

// keyHead and keyEnd are a private key block's lines, joined at run time so no source line holds one
// whole (see fakeSecret in tests/).
var keyHead, keyEnd = "-----BEGIN RSA PRIVATE" + " KEY-----", "-----END RSA PRIVATE" + " KEY-----"

// wholeTextRedact redacts data the way verilex did before it scanned in windows.
func wholeTextRedact(t *testing.T, data []byte) []byte {
	t.Helper()
	compiled := []*projectPattern{}
	for _, pattern := range wholeTextPatterns {
		r, err := dictionary.CompilePattern(pattern)
		if err != nil {
			t.Fatal(err)
		}
		compiled = append(compiled, newProjectPattern(r))
	}
	spans, _, err := findWhole(data, compiled)
	if err != nil {
		t.Fatal(err)
	}
	if len(spans) == 0 {
		return nil
	}
	slices.SortFunc(spans, func(a, b span) int { return int(a[0] - b[0]) })
	clean, at := []byte{}, int64(0)
	for _, s := range spans {
		if s[1] <= at {
			continue
		}
		if s[0] >= at {
			clean = append(append(clean, data[at:s[0]]...), redacted...)
		}
		at = s[1]
	}
	return append(clean, data[at:]...)
}

// fragments build texts full of near misses at every place a window can end: token prefixes,
// key lines, runs of the classes the patterns read, encoded bytes, escapes, newlines, and bytes
// that are not UTF-8.
var fragments = []string{
	"ghp_", "gho_", "ghx_", "github_pat_", "AKIA", "xoxb-", "xoxz-", "sk-ant-", "sk-", "-----BEGIN ",
	"-----END ", "RSA ", "PRIVATE KEY", "PRIVATE KEY-----", "-----", "-", "%", "%25", "25", "2", "5",
	"3D", "=3D", "=", `\u0067`, `\u005f`, `\u0067hp\u005f`, `\n`, `\x3d`, `\075`, `\\`, `\`,
	`\ud83d\ude00`, `\ud83d`, `\u00e9`, `\"`, `\/`, "_", " ", "\n", "\t", `"`, "é", "\xff",
	"\xe2\x82", "日本", ".", "/", "+", "%" + strings.Repeat("25", 45), strings.Repeat("25", 45),
	"-----BEGIN " + strings.Repeat("Q ", 45), "-----END " + strings.Repeat("Q ", 45),
}

func randomText(rng *rand.Rand) []byte {
	text := []byte{}
	for range rng.IntN(120) {
		switch rng.IntN(4) {
		case 0:
			// A run of a class a token goes on with, sometimes long enough to cross a window.
			n := rng.IntN(60)
			if rng.IntN(8) == 0 {
				n += 300
			}
			classes := []string{"Aa0", "ABCXYZ", "25", "A ", "a-_", "0123456789abcdef"}
			class := classes[rng.IntN(len(classes))]
			for range n {
				text = append(text, class[rng.IntN(len(class))])
			}
		default:
			text = append(text, fragments[rng.IntN(len(fragments))]...)
		}
	}
	return text
}

// A scan in windows finds and redacts exactly what the built-in patterns find in the whole text,
// wherever a window ends: inside a token, its lookbehind, a key's head or body, or an escape.
func TestWindowedScanMatchesTheWholeText(t *testing.T) {
	s, err := patterns(dictionary.Project{})
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("A", 500)
	cases := [][]byte{
		[]byte("x ghp_" + long + " y"),
		[]byte(keyHead + "\n" + long + "\n" + long),
		[]byte(keyHead + "\n" + long + "\n" + keyEnd + "\nkept ghp_" + long),
		[]byte("%" + strings.Repeat("25", 300) + "3Dghp_" + strings.Repeat("B", 36)),
		[]byte("Q" + strings.Repeat("25", 300) + "3Dghp_" + strings.Repeat("B", 36)),
		[]byte("-----BEGIN " + strings.Repeat("A ", 300) + "PRIVATE KEY-----body"),
		[]byte(keyHead + strings.Repeat("Z ", 300) + "-----END " + strings.Repeat("B", 300) + " PRIVATE KEY-----tail"),
		[]byte("-----BEGIN " + strings.Repeat("A ", 300) + keyHead + "body" + "-----END " + strings.Repeat("B ", 300) + keyEnd + "tail"),
		[]byte("-----BEGIN " + strings.Repeat("A ", 300) + "PRIVATE KEY----"),
		[]byte("-----BEGIN KEY-----" + keyHead + "-----END KEY-----" + keyEnd + "tail"),
		[]byte("%" + strings.Repeat("25", 300) + "ghp_" + strings.Repeat("B", 36)),
		[]byte("%" + strings.Repeat("25", 300) + "5ghp_" + strings.Repeat("B", 36)),
		[]byte("%" + strings.Repeat("25", 300) + "53Dghp_" + strings.Repeat("B", 36)),
		[]byte(strings.Repeat(`ghp_`+strings.Repeat("C", 40)+" ", 20)),
		[]byte(strings.Repeat("\xff", 400) + "_ghp_" + strings.Repeat("D", 40)),
	}
	// Every place a window can end before a token that the longest lookbehind decides.
	for n := range 300 {
		cases = append(cases, []byte(strings.Repeat("x", n)+`\U0000003cghp_`+strings.Repeat("e", 36)+" "+strings.Repeat("x", 200)))
	}
	// Every place the decoder's read can end inside an escape that starts a token.
	for n := range 8 {
		filler := strings.Repeat(".", 64<<10-n)
		cases = append(cases, []byte(filler+`\u0067hp\u005f`+strings.Repeat("F", 36)+" "+filler))
	}
	rng := rand.New(rand.NewPCG(177, 1))
	for range 500 {
		cases = append(cases, randomText(rng))
	}
	for i, data := range cases {
		want := wholeTextRedact(t, data)
		sizes := []int{80, 97, window}
		if len(data) > 4<<10 {
			// The decoder's reads, not the windows, end inside these.
			sizes = []int{window}
		}
		for _, size := range sizes {
			s.window = size
			got, err := redact(data, s)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("case %d, window %d: text %q\nredacted %q\nwant     %q", i, size, data, got, want)
			}
		}
	}
}

// allocated returns how many bytes run allocates, which bounds how much it grows the heap.
func allocated(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A scan in windows of 16 Ki runes costs less than a quarter of a 2 MiB log to scan, whatever the
// log holds, where a scan of the whole text cost 13 bytes for each byte of it (issue #177): a key
// block that never ends, so it spans every window, and long runs of the letters a key line goes on
// over and of the digits a URL escape repeats, alone and where a key line or an escape starts them
// (ZT S2 of the review at 823fa2e). The token after each is still found.
func TestScanHoldsNoLongRunWhole(t *testing.T) {
	const size = 2 << 20
	repeat := func(s string) string { return strings.Repeat(s, size/len(s)) }
	token := "ghp_" + strings.Repeat("A", 36)
	log := repeat("2026-12-04T10:00:00Z info compiled package github.com/example/thing ok in 0.123s\n")
	for _, c := range []struct{ name, text, want string }{
		{"key block without an end", keyHead + "\n" + log + token + "\n", redacted},
		{"capitals", repeat("A") + "\n" + token, repeat("A") + "\n" + redacted},
		{"spaces", repeat(" ") + token, repeat(" ") + redacted},
		{"digit 2", repeat("2") + "\n" + token, repeat("2") + "\n" + redacted},
		{"digit 5", repeat("5") + "\n" + token, repeat("5") + "\n" + redacted},
		{"digits 25", repeat("25") + "\n" + token, repeat("25") + "\n" + redacted},
		{"escape", "%" + repeat("25") + "3D" + token, "%" + repeat("25") + "3D" + redacted},
		{"key line", "-----BEGIN " + repeat("A ") + "PRIVATE KEY-----body", redacted},
		{"not a key line", "-----BEGIN " + repeat("A ") + "\n" + token, "-----BEGIN " + repeat("A ") + "\n" + redacted},
		{"key end line", keyHead + "-----END " + repeat("A ") + "PRIVATE KEY-----\n" + token, redacted + "\n" + redacted},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "big.log")
			if err := os.WriteFile(path, []byte(c.text), 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := patterns(dictionary.Project{})
			if err != nil {
				t.Fatal(err)
			}
			s.window = 16 << 10
			var found Scan
			cost := allocated(func() { found, err = scanPath(t, dir, s, nil) })
			if err != nil || found.Leak != "big.log" {
				t.Fatalf("got %+v %v", found, err)
			}
			if clean, _ := os.ReadFile(path); string(clean) != c.want {
				t.Fatalf("big.log holds %d bytes, want %d", len(clean), len(c.want))
			}
			if cost > size/4 {
				t.Fatalf("a %d KiB log cost %d KiB to scan, want at most %d KiB", len(c.text)>>10, cost>>10, size/4>>10)
			}
		})
	}
}

// changing is a text that a live writer replaces between reads: the nth seek to its start serves
// texts[n], or the last text once they run out, or, with cycle, texts[n % len(texts)], a writer
// that never stops.
type changing struct {
	texts [][]byte
	cycle bool
	seeks int
	*bytes.Reader
}

func (c *changing) Seek(offset int64, whence int) (int64, error) {
	i := min(c.seeks, len(c.texts)-1)
	if c.cycle {
		i = c.seeks % len(c.texts)
	}
	c.Reader = bytes.NewReader(c.texts[i])
	c.seeks++
	return c.Reader.Seek(offset, whence)
}

// Any change a live writer makes between two reads of one scan, as the JSON escape pass and the
// project pass read the text again: a text in which a read found a secret is whole, so the file
// becomes the marker alone and no found secret stays; any other text is scanned again, and is the
// text a scan read whole, or errChanged when it keeps changing. Bytes appended after the first read
// are not part of the text (issue #177, ZT S1 of the re-check at ccb7d70).
func TestScanOfATextThatChangesBetweenReadsNeverKeepsAFoundSecret(t *testing.T) {
	never, err := dictionary.CompilePattern(`NEVER-\d`)
	if err != nil {
		t.Fatal(err)
	}
	builtins, project := dictionary.Project{}, dictionary.Project{SecretPatterns: []*regexp2.Regexp{never}}
	raw, escaped := "ghp_"+strings.Repeat("A", 36), `ghp\u005f`+strings.Repeat("B", 36)
	pad := func(text string, n int) string { return text + strings.Repeat(".", n-len(text)) + "\n" }
	rawLine := pad("x "+raw+` \n`, 80)
	escapedLine, cleanLine := pad("x "+escaped, 80), pad(`x clean \n line`, 80)
	const (
		whole = iota
		rescanned
		changed
	)
	for _, c := range []struct {
		name    string
		project dictionary.Project
		texts   []string
		cycle   bool
		want    int
	}{
		{"raw secret, rewritten in place", builtins, []string{rawLine, "X" + rawLine[1:]}, false, whole},
		{"raw secret, truncated", builtins, []string{rawLine, rawLine[:5]}, false, whole},
		{"raw secret, truncated and grown", builtins, []string{rawLine, strings.Repeat("y", 200)}, false, whole},
		{"raw secret, keeps changing", builtins, []string{rawLine, cleanLine}, true, whole},
		{"clean, then an escaped secret written in place", builtins, []string{cleanLine, escapedLine}, false, whole},
		{"escaped secret, then clean", builtins, []string{escapedLine, cleanLine}, false, rescanned},
		{"clean, changed once", builtins, []string{cleanLine, strings.ToUpper(cleanLine)}, false, rescanned},
		{"clean, truncated", builtins, []string{cleanLine, cleanLine[:3]}, false, rescanned},
		{"clean, appended to", builtins, []string{cleanLine, cleanLine + rawLine}, false, rescanned},
		{"escaped secret, keeps changing", builtins, []string{escapedLine, cleanLine}, true, changed},
		{"clean, keeps changing", builtins, []string{cleanLine, strings.ToUpper(cleanLine)}, true, changed},
		{"raw secret, rewritten, project pass", project, []string{"x " + raw + "\n", "X " + raw + "\n"}, false, whole},
		{"project secret, then clean", project, []string{"NEVER-1\n", "clean!!\n"}, false, rescanned},
		{"clean, then a project secret", project, []string{"clean!!\n", "NEVER-1\n"}, false, rescanned},
		{"project secret, keeps changing", project, []string{"NEVER-1\n", "clean!!\n"}, true, changed},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := patterns(c.project)
			if err != nil {
				t.Fatal(err)
			}
			text := &changing{cycle: c.cycle}
			for _, t := range c.texts {
				text.texts = append(text.texts, []byte(t))
			}
			got, err := s.find(text, int64(len(c.texts[0])))
			switch c.want {
			case whole:
				if err != nil || !got.whole {
					t.Fatalf("got %+v %v, want the whole text", got, err)
				}
			case changed:
				if !errors.Is(err, errChanged) || got.found() {
					t.Fatalf("got %+v %v, want errChanged", got, err)
				}
			case rescanned:
				// The text as the scan read it whole: the last one, up to the length the first
				// read of the attempt saw.
				last := []byte(c.texts[len(c.texts)-1])
				want, wantErr := s.find(bytes.NewReader(last), int64(len(last)))
				if strings.HasPrefix(c.texts[1], c.texts[0]) {
					want, wantErr = s.find(bytes.NewReader([]byte(c.texts[0])), int64(len(c.texts[0])))
				}
				if err != nil || wantErr != nil || got.whole != want.whole || !slices.Equal(got.spans, want.spans) || got.size != want.size {
					t.Fatalf("got %+v %v, want %+v %v", got, err, want, wantErr)
				}
			}
		})
	}
}

// growing is a file that a live writer appends to faster than any scan reads it: each read finds more
// lines, up to limit bytes, past which a read fails. Its stats report sizes in turn, then the last.
type growing struct {
	at, limit int64
	sizes     []int64
	stats     int
}

const growingLine = `GET /items \n ok` + "\n"

var errReadOn = errors.New("the scan read on after the file's end at its stat")

func (g *growing) Read(p []byte) (int, error) {
	if g.at+int64(len(p)) > g.limit {
		return 0, errReadOn
	}
	for i := range p {
		p[i] = growingLine[(g.at+int64(i))%int64(len(growingLine))]
	}
	g.at += int64(len(p))
	return len(p), nil
}

func (g *growing) Seek(offset int64, _ int) (int64, error) { g.at = offset; return offset, nil }

func (g *growing) Stat() (fs.FileInfo, error) {
	size := g.sizes[min(g.stats, len(g.sizes)-1)]
	g.stats++
	return sized{size: size}, nil
}

type sized struct {
	fs.FileInfo
	size int64
}

func (s sized) Size() int64 { return s.size }

// The scan of a file that a live writer keeps appending to ends where the file ended when the scan
// began to read it, or, when the file was empty then, where it ended once it held bytes. The
// writer here is always ahead of the scan, so the test does not depend on the speed of either
// (issue #177, ZT S1 of the review at 2bb5f4f).
func TestScanOfAFileThatKeepsGrowingEnds(t *testing.T) {
	never, err := dictionary.CompilePattern(`NEVER-\d`)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		sizes []int64
		want  int64
	}{
		{"lines at the stat", []int64{300_001, 1 << 40}, 300_001},
		{"empty at the stat", []int64{0, 300_001, 1 << 40}, 300_001},
		{"empty, then truncated at the next stat", []int64{0, 0, 300_001, 1 << 40}, 300_001},
		{"empty, then shorter than what was read", []int64{0, 1, 1 << 40}, 64 << 10},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := patterns(dictionary.Project{SecretPatterns: []*regexp2.Regexp{never}})
			if err != nil {
				t.Fatal(err)
			}
			f, err := s.find(&growing{limit: 4 << 20, sizes: c.sizes}, c.sizes[0])
			if err != nil || f.found() || f.size != c.want {
				t.Fatalf("got a text of %d bytes, found %v, %v; want %d bytes", f.size, f.found(), err, c.want)
			}
		})
	}
}

// unsized is a file that never reports a length, as in procfs.
type unsized struct{ *bytes.Reader }

func (unsized) Stat() (fs.FileInfo, error) { return sized{}, nil }

// A file that never reports a length is still read to its end.
func TestScanReadsAFileWithoutALengthToItsEnd(t *testing.T) {
	s, err := patterns(dictionary.Project{})
	if err != nil {
		t.Fatal(err)
	}
	data := []byte(strings.Repeat(growingLine, 20_000) + "ghp_" + strings.Repeat("A", 36))
	f, err := s.find(unsized{bytes.NewReader(data)}, 0)
	if err != nil || f.size != int64(len(data)) || !slices.Equal(f.spans, []span{{f.size - 40, f.size}, {f.size - 40, f.size}}) {
		t.Fatalf("got %+v %v, want the token at the end of %d bytes", f, err, len(data))
	}
}

// counting counts the reads and writes through it.
type counting struct {
	reader io.Reader
	writer io.Writer
	calls  int
}

func (c *counting) Read(p []byte) (int, error)  { c.calls++; return c.reader.Read(p) }
func (c *counting) Write(p []byte) (int, error) { c.calls++; return c.writer.Write(p) }

// The redacted copy reads and writes a text in blocks, however many secrets it holds, so a debug
// log with a token on every line costs no system call per token (issue #177, ZT D1).
func TestRedactedCopyReadsAndWritesInBlocks(t *testing.T) {
	s, err := patterns(dictionary.Project{})
	if err != nil {
		t.Fatal(err)
	}
	line := "GET /api Authorization: token ghp_" + strings.Repeat("A", 36) + "\n"
	data := []byte(strings.Repeat(line, (1<<20)/len(line)))
	f, err := s.find(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	reads, writes := &counting{reader: bytes.NewReader(data)}, &counting{writer: out}
	if err := writeRedacted(writes, reads, f); err != nil {
		t.Fatal(err)
	}
	want := strings.Repeat("GET /api Authorization: token [redacted]\n", len(data)/len(line))
	blocks := len(data)/copyBlock + 2
	if out.String() != want || reads.calls > blocks || writes.calls > blocks {
		t.Fatalf("%d spans took %d reads and %d writes, want at most %d each; copy ok: %v", len(f.spans), reads.calls, writes.calls, blocks, out.String() == want)
	}
}

// failsAfter is a text whose read fails with EIO once data was read, and starts again on a seek.
type failsAfter struct{ *bytes.Reader }

func (f failsAfter) Read(p []byte) (int, error) {
	if f.Len() == 0 {
		return 0, syscall.EIO
	}
	return f.Reader.Read(p)
}

// A text that fails on read gives its error and every secret in the bytes read before it, up to the
// last one, whatever the size of the window: a caller that hides them leaves none in clear (issue
// #251).
func TestFindKeepsTheSecretsReadBeforeAReadError(t *testing.T) {
	s, err := patterns(dictionary.Project{})
	if err != nil {
		t.Fatal(err)
	}
	token := "ghp_" + strings.Repeat("A", 36)
	head, middle := token+"\n"+strings.Repeat("clean line\n", 100), strings.Repeat("clean line\n", 100)
	data := []byte(head + middle + token)
	for _, size := range []int{2 * guard, window} {
		s.window = size
		f, err := s.find(failsAfter{bytes.NewReader(data)}, 1<<20)
		want := []span{{0, int64(len(token))}, {int64(len(data) - len(token)), int64(len(data))}}
		if !errors.Is(err, syscall.EIO) || !slices.Equal(f.spans, want) {
			t.Errorf("window %d: got %v %v, want %v and EIO", size, f.spans, err, want)
		}
	}
}

// writeRedacted tells an error reading the evidence, which makes the entry unread, from an error
// writing the copy, which stops the scan (issue #251).
func TestRedactedCopyTellsAReadErrorFromAWriteError(t *testing.T) {
	s, err := patterns(dictionary.Project{})
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("config ghp_" + strings.Repeat("A", 36) + "\n")
	f, err := s.find(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if failure, ok := unreadable(writeRedacted(io.Discard, failsAfter{bytes.NewReader(data[:9])}, f)); !ok || failure != syscall.EIO.Error() {
		t.Errorf("a failed read gives %q %v, want an unread entry", failure, ok)
	}
	broken, writer := io.Pipe()
	broken.CloseWithError(syscall.ENOSPC)
	err = writeRedacted(writer, bytes.NewReader(data), f)
	if _, ok := unreadable(err); ok || !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("a failed write gives %v, want ENOSPC, which is not an unread entry", err)
	}
}

// failsOnPass is a text whose reads fail with EIO after limit bytes on one pass over it, counted by
// the seeks to its start.
type failsOnPass struct {
	*bytes.Reader
	pass, limit, seeks int
}

func (f *failsOnPass) Seek(offset int64, whence int) (int64, error) {
	f.seeks++
	return f.Reader.Seek(offset, whence)
}

func (f *failsOnPass) Read(p []byte) (int, error) {
	at := f.Size() - int64(f.Len())
	if f.seeks != f.pass {
		return f.Reader.Read(p)
	}
	if at >= int64(f.limit) {
		return 0, syscall.EIO
	}
	return f.Reader.Read(p[:min(int64(len(p)), int64(f.limit)-at)])
}

// Whichever read of a text fails, every pattern still searches the bytes read before the failure:
// find returns the error with a secret only the JSON escape pass finds, and with one only a project
// pattern finds (issue #300, S1).
func TestEveryPatternSearchesTheBytesReadBeforeAReadError(t *testing.T) {
	probe, err := dictionary.CompilePattern(`PROBE-\d{4}`)
	if err != nil {
		t.Fatal(err)
	}
	escaped := `ghp\u005f` + strings.Repeat("A", 36)
	head := escaped + "\nPROBE-1234\n"
	data := []byte(head + strings.Repeat("clean line\n", 20_000))
	s, err := patterns(dictionary.Project{SecretPatterns: []*regexp2.Regexp{probe}})
	if err != nil {
		t.Fatal(err)
	}
	token, mark := span{0, int64(len(escaped))}, span{int64(len(escaped) + 1), int64(len(head) - 1)}
	for pass, name := range []string{"first", "escape", "project"} {
		f, err := s.find(&failsOnPass{Reader: bytes.NewReader(data), pass: pass + 1, limit: 100_000}, int64(len(data)))
		if !errors.Is(err, syscall.EIO) || !slices.Contains(f.spans, token) || !slices.Contains(f.spans, mark) {
			t.Errorf("a failed %s pass gives %v %v, want %v, %v and EIO", name, f.spans, err, token, mark)
		}
	}
	// A pass after the first that fails once before the secret reads the text again, and finds it.
	for name, text := range map[string][]byte{"escape": data[:len(escaped)+1], "project": data[len(escaped)+1:]} {
		if f, err := s.find(&failsOnPass{Reader: bytes.NewReader(text), pass: 2}, int64(len(text))); err != nil || !f.found() {
			t.Errorf("a %s pass that failed once gives %+v %v, want the secret", name, f, err)
		}
	}
	// Nothing was read, so a pattern that matches no text has matched nothing.
	empty, err := dictionary.CompilePattern(`(?=)`)
	if err != nil {
		t.Fatal(err)
	}
	if s, err = patterns(dictionary.Project{SecretPatterns: []*regexp2.Regexp{empty}}); err != nil {
		t.Fatal(err)
	}
	if f, err := s.find(&failsOnPass{Reader: bytes.NewReader(data), pass: 1}, int64(len(data))); !errors.Is(err, syscall.EIO) || f.found() {
		t.Errorf("a text that gave no byte gives %+v %v, want EIO and no secret", f, err)
	}
}

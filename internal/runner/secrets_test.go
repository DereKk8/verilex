package runner

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/DereKk8/verilex/internal/dictionary"
	"github.com/dlclark/regexp2"
)

// wholeTextPatterns are the built-in patterns as one regex each, as verilex ran them on a whole
// text before it scanned in windows: the reference a windowed scan must agree with.
var wholeTextPatterns = []string{
	`-----BEGIN [A-Z ]*PRIVATE KEY-----(?:[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----|[\s\S]*)`,
	tokenStart + `gh[pousr]_[A-Za-z0-9]{36,}`,
	tokenStart + `github_pat_[A-Za-z0-9_]{22,}`,
	tokenStart + `AKIA[0-9A-Z]{16}(?![A-Za-z0-9])`,
	tokenStart + `xox[abprs]-[A-Za-z0-9-]{10,}`,
	tokenStart + `sk-ant-[A-Za-z0-9_-]{20,}`,
}

// keyHead and keyEnd are a private key block's lines, joined at run time so no source line holds one
// whole (see fakeSecret in tests/).
var keyHead, keyEnd = "-----BEGIN RSA PRIVATE" + " KEY-----", "-----END RSA PRIVATE" + " KEY-----"

// wholeTextRedact redacts data the way verilex did before it scanned in windows.
func wholeTextRedact(t *testing.T, data []byte) []byte {
	t.Helper()
	compiled := []*regexp2.Regexp{}
	for _, pattern := range wholeTextPatterns {
		r, err := dictionary.CompilePattern(pattern)
		if err != nil {
			t.Fatal(err)
		}
		compiled = append(compiled, r)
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
	"\xe2\x82", "日本", ".", "/", "+",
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

// A scan's memory grows with its window, not with the evidence: a 2 MiB log with a key block that
// never ends, so the block spans every window, and a token at the end costs less than a quarter of
// the log to scan in windows of 16 Ki runes, where a scan of the whole text cost 13 bytes for each
// byte of it (issue #177).
func TestScanMemoryDoesNotGrowWithTheEvidence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.log")
	line := "2026-12-04T10:00:00Z info compiled package github.com/example/thing ok in 0.123s\n"
	data := []byte(keyHead + "\n" + strings.Repeat(line, (2<<20)/len(line)) + "ghp_" + strings.Repeat("A", 36) + "\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := patterns(dictionary.Project{})
	if err != nil {
		t.Fatal(err)
	}
	s.window = 16 << 10
	var found Scan
	windowed := allocated(func() { found, err = scanPath(t, dir, s, nil) })
	whole := allocated(func() { wholeTextRedact(t, data) })
	t.Logf("a %d KiB log costs %d KiB in windows, %d KiB as one text", len(data)>>10, windowed>>10, whole>>10)
	if err != nil || found.Leak != "big.log" || windowed > uint64(len(data)/4) || whole < uint64(len(data)*8) {
		t.Fatalf("got %+v %v", found, err)
	}
	if clean, _ := os.ReadFile(path); string(clean) != "[redacted]" {
		t.Fatalf("big.log holds %d bytes, want only the marker", len(clean))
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

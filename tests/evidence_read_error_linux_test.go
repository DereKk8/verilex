//go:build linux && (amd64 || arm64)

package tests

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DereKk8/verilex/internal/runner"
)

// failedRest is how many bytes the read that failingRest fails asks for. The scan reads 64 KiB of
// an evidence file, then asks for the rest, so it fails part way in a file of failingSize bytes.
const (
	failedRest  = 4321
	failingSize = 64<<10 + failedRest
)

// failingRest runs verilex with each read of exactly failedRest bytes failing with EIO, as on a
// failing disk. The filter also reaches the words.
func failingRest(t *testing.T, tools, root string, args ...string) output {
	t.Helper()
	cmd, stdout, stderr := command(root, nil, args...)
	cmd.Path = filepath.Join(tools, "failsyscall")
	cmd.Args = append([]string{cmd.Path, fmt.Sprintf("read:%d", failedRest)}, cmd.Args...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return (&process{cmd, stdout, stderr}).wait(t)
}

// An evidence file that fails on read part way keeps no secret found before the failure: it holds
// only [redacted], and the scan goes on to the later file. A file with no secret found before the
// failure is named with its error and stays as it is (issue #251).
func TestEvidenceFileThatFailsPartWayKeepsNoFoundSecret(t *testing.T) {
	t.Parallel()
	tools := t.TempDir()
	failSyscall(t, tools)
	token := "ghp_" + strings.Repeat("A", 36)
	secret := `printf 'ghp_%s\n' "$(printf 'A%.0s' $(seq 36))"`
	for _, c := range []struct{ name, first, later, reason, keeps string }{
		{"secret read before the failure", secret, secret, "secret pattern in evidence a.log", "[redacted]"},
		{"no secret", "echo fine", "echo fine", "cannot scan evidence a.log: input/output error", "fine\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := product(t)
			// awk and truncate, because head would ask its pipe for the rest and fail too.
			addWord(t, root, "store-glanced", fmt.Sprintf(`%s > "$VERILEX_EVIDENCE/a.log"
awk 'BEGIN { for (i = 0; i < 7000; i++) print "clean line" }' >> "$VERILEX_EVIDENCE/a.log"
truncate -s %d "$VERILEX_EVIDENCE/a.log"
%s > "$VERILEX_EVIDENCE/z.log"
echo '{"verdict": "pass", "observation": "fine"}'
`, c.first, failingSize, c.later))
			done := failingRest(t, tools, root, "run", "store-open | store-glanced")
			contains(t, done.stdout, "  inconclusive  store-glanced: "+c.reason+"\n")
			equal(t, done.code, 2)
			evidence := lastRun(t, root).Words[1].Evidence
			if a := read(t, filepath.Join(evidence, "a.log")); !strings.HasPrefix(a, c.keeps) || c.keeps == "[redacted]" && a != c.keeps {
				t.Fatalf("a.log holds %.80q", a)
			}
			noSecret(t, root, done, token)
		})
	}

	// A frame step's record saves what the scan found, so it shows the entry as leak and unread.
	t.Run("cleanup", func(t *testing.T) {
		t.Parallel()
		root := product(t)
		equal(t, verilex(t, root, nil, "run", "--keep", "store-open").code, 0)
		record := lastRun(t, root)
		evidence := record.Frame[0].Evidence
		write(t, filepath.Join(evidence, "a.log"), (token + "\n" + strings.Repeat("clean line\n", 7000))[:failingSize], 0600)
		write(t, filepath.Join(evidence, "z.log"), token+"\n", 0600)
		done := failingRest(t, tools, root, "cleanup", record.Run)
		equal(t, done, output{2, "cleanup: done; " + record.Run + " is now inconclusive: secret pattern in evidence a.log\n", ""})
		equal(t, lastRun(t, root).Frame[0].Scan, runner.Scan{Leak: "a.log", Unread: "a.log", Failure: "input/output error"})
		equal(t, read(t, filepath.Join(evidence, "a.log")), "[redacted]")
		equal(t, read(t, filepath.Join(evidence, "z.log")), "[redacted]\n")
		noSecret(t, root, done, token)
	})
}

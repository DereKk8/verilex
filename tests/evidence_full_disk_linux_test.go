package tests

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DereKk8/verilex/internal/runner"
)

// A disk with too little room for the redacted copy of a log, or with none at all because the word
// filled it, keeps no secret: the log holds only [redacted], and the scan goes on to the later file
// (issue #300, S2).
func TestFullDiskKeepsNoSecretInTheEvidence(t *testing.T) {
	t.Parallel()
	ownMounts(t)
	for _, c := range []struct{ name, fill string }{
		{"no room for the copy", `yes 'clean line' | head -c 5000000 >> "$VERILEX_EVIDENCE/a.log"`},
		{"no room at all", `yes 'clean line' >> "$VERILEX_EVIDENCE/a.log" 2>/dev/null`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := product(t)
			addWord(t, root, "store-glanced", `tok="ghp_$(printf 'A%.0s' $(seq 36))"
echo "$tok" > "$VERILEX_EVIDENCE/a.log"
echo "$tok" > "$VERILEX_EVIDENCE/z.log"
echo '{"verdict": "pass", "observation": "fine"}'
`+c.fill+"\nexit 0\n")
			// The state folder is an 8 MB disk in a mount namespace of the run's own, so the
			// script copies the run out of it.
			state, out := filepath.Join(filepath.Dir(root), "state"), t.TempDir()
			cmd, stdout, stderr := command(root, nil, "run", "store-open | store-glanced")
			path, err := exec.LookPath("unshare")
			if err != nil {
				t.Fatal(err)
			}
			cmd.Args = append([]string{"unshare", "--map-root-user", "--mount", "sh", "-c", `state=$1 out=$2; shift 2
mkdir -p "$state" && mount -t tmpfs -o size=8m,mode=700 none "$state" || exit 9
"$@"; code=$?
cp -a "$state/tally/runs/." "$out"; exit $code`, "sh", state, out, cmd.Path}, cmd.Args[1:]...)
			cmd.Path = path
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := (&process{cmd, stdout, stderr}).wait(t)
			contains(t, done.stdout, "  inconclusive  store-glanced: secret pattern in evidence a.log\n")
			equal(t, done.code, 2)
			runs, err := filepath.Glob(filepath.Join(out, "*", "run.json"))
			if err != nil || len(runs) != 1 {
				t.Fatalf("got runs %v %v, output %+v", runs, err, done)
			}
			record, err := runner.ReadRecord(runs[0])
			if err != nil {
				t.Fatal(err)
			}
			equal(t, record.Cleanup, "done")
			evidence := filepath.Join(filepath.Dir(runs[0]), "02-store-glanced")
			equal(t, read(t, filepath.Join(evidence, "a.log")), "[redacted]")
			equal(t, read(t, filepath.Join(evidence, "z.log")), "[redacted]\n")
			if text := done.stdout + done.stderr + read(t, runs[0]); strings.Contains(text, "ghp_"+strings.Repeat("A", 36)) {
				t.Fatalf("a token reached the output or the record: %q", text)
			}
		})
	}
}

package tests

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DereKk8/verilex/internal/runner"
)

// finish waits for a verilex command at most limit, so a command that hangs fails the test
// instead of the whole suite. On timeout it stops verilex.
func finish(t *testing.T, p *process, limit time.Duration) output {
	t.Helper()
	timer := time.AfterFunc(limit, func() {
		_ = p.cmd.Process.Kill()
	})
	done := p.wait(t)
	if !timer.Stop() {
		t.Fatalf("verilex did not finish within %s: %q %q", limit, done.stdout, done.stderr)
	}
	return done
}

// Issue #164: a word that plants a FIFO, a directory or a hard link at a fixed temporary name
// beside run.json must not hang verilex, leave the record pending, or make verilex write
// through the hard link. Verilex never opens an existing temporary name.
func TestRunRecordTempEntryIsNeverOpened(t *testing.T) {
	cases := []struct{ name, plant string }{
		{"fifo", `mkfifo "$run/run.json.tmp"`},
		{"directory", `mkdir "$run/run.json.tmp"`},
		{"hard-link", `ln "$OUTSIDE/target" "$run/run.json.tmp"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := product(t)
			outside := t.TempDir()
			target := filepath.Join(outside, "target")
			write(t, target, "sentinel\n", 0600)
			addWord(t, root, "store-glanced", `run=$(dirname "$VERILEX_EVIDENCE")
`+c.plant+`
echo '{"verdict": "pass", "observation": "real"}'
`)
			done := finish(t, start(t, root, map[string]string{"OUTSIDE": outside}, "run", "--json", "store-open | store-glanced"), 60*time.Second)
			equal(t, done.code, 0)
			var record runner.Record
			if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
				t.Fatal(err, done.stdout, done.stderr)
			}
			equal(t, *record.Verdict, "green")
			equal(t, verdicts(record), []string{"green", "green"})
			equal(t, record.Cleanup, "done")
			equal(t, stores(t, root), []string{})
			saved := lastRun(t, root)
			equal(t, *saved.Verdict, "green")
			equal(t, saved.Cleanup, "done")
			equal(t, read(t, target), "sentinel\n")
		})
	}
}

// A word that plants a hard link to an outside file at a later word's exit, stdout or stderr
// must not make verilex truncate or write that outside file. Verilex refuses the planted entry,
// so the later word is inconclusive.
func TestEvidenceHardLinkIsNotWrittenThrough(t *testing.T) {
	for _, name := range []string{"exit", "stdout", "stderr"} {
		t.Run(name, func(t *testing.T) {
			root := product(t)
			outside := t.TempDir()
			target := filepath.Join(outside, "target")
			write(t, target, "sentinel\n", 0600)
			// The first word plants the hard link in the next word's evidence folder, which
			// verilex has not made yet, so the link exists before verilex creates that file.
			addWord(t, root, "store-glanced", `next="$(dirname "$VERILEX_EVIDENCE")/03-store-glanced-two"
mkdir -p "$next"
ln "$OUTSIDE/target" "$next/$NAME"
echo '{"verdict": "pass", "observation": "real"}'
`)
			addWord(t, root, "store-glanced-two", `echo '{"verdict": "pass", "observation": "real"}'
`)
			env := map[string]string{"OUTSIDE": outside, "NAME": name}
			done := finish(t, start(t, root, env, "run", "--json", "store-open | store-glanced | store-glanced-two"), 60*time.Second)
			var record runner.Record
			if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
				t.Fatal(err, done.stdout, done.stderr)
			}
			equal(t, done.code, 2)
			equal(t, *record.Verdict, "inconclusive")
			equal(t, verdicts(record), []string{"green", "green", "inconclusive"})
			equal(t, record.Words[2].Reason, any("cannot scan evidence "+name+": permission denied"))
			equal(t, record.Cleanup, "done")
			equal(t, stores(t, root), []string{})
			equal(t, read(t, target), "sentinel\n")
			if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("outside target changed: %v %v", info, err)
			}
		})
	}
}

// A directory planted at run.json.tmp by a word of a run that continues a kept run whose doctor
// leaked does not stop the cleanup's first save, which records the kept run's known causes before
// teardown, so the instance is still torn down and the record is not left pending. Issue #164.
func TestContinuedRunTempRecordDirectoryDoesNotStopCleanup(t *testing.T) {
	root := product(t)
	marker := filepath.Join(t.TempDir(), "leak")
	doctor := filepath.Join(root, ".verilex", "frame", "doctor")
	write(t, doctor, strings.Replace(read(t, doctor), "print(version.stdout.strip())", `print(version.stdout.strip())
if Path(os.environ["LEAK_MARKER"]).exists():
    print("leak ghp_" + "A" * 36)`, 1), 0755)
	write(t, marker, "", 0600)
	env := map[string]string{"LEAK_MARKER": marker}
	kept := keptRecord(t, verilex(t, root, env, "run", "--json", "--keep", "store-open"))
	equal(t, kept.Frame[1].Cause(), "secret pattern in evidence stdout")
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	addWord(t, root, "store-glanced", `mkdir "$(dirname "$VERILEX_EVIDENCE")/run.json.tmp"
echo '{"verdict": "pass", "observation": "real"}'
`)
	done := finish(t, start(t, root, env, "run", "--json", "--continue", kept.Run, "store-open | store-glanced"), 60*time.Second)
	var record runner.Record
	if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
		t.Fatal(err, done.stdout, done.stderr)
	}
	equal(t, record.Cleanup, "done")
	equal(t, stores(t, root), []string{})
	saved := recordOf(t, root, record.Run)
	equal(t, saved.Cleanup, "done")
	equal(t, len(saved.Known), 1)
}

// A word that closes its own stdout log (chmod 000) is judged without a report, as before #178,
// and its evidence is still scanned: the secret beside the log is redacted and named. Zero-trust
// re-check zt-178r2 of #178 (S3).
func TestClosedWordStdout(t *testing.T) {
	root := product(t)
	unlock(t, root)
	addWord(t, root, "store-glanced", `echo "token ghp_`+strings.Repeat("A", 36)+`" > "$VERILEX_EVIDENCE/z-secret.txt"
echo '{"verdict": "pass", "observation": "fine"}'
chmod 000 "$VERILEX_EVIDENCE/stdout"
`)
	done := verilex(t, root, nil, "run", "--json", "store-open | store-glanced")
	equal(t, done.code, 2)
	var record runner.Record
	if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
		t.Fatal(err, done.stdout, done.stderr)
	}
	if len(record.Words) != 2 || record.Words[1].Word != "store-glanced" {
		t.Fatalf("store-glanced has no word entry: %+v", record.Words)
	}
	glanced := record.Words[1]
	equal(t, string(glanced.Verdict), "inconclusive")
	contains(t, glanced.Reason.(string), "secret pattern in evidence z-secret.txt")
	equal(t, read(t, filepath.Join(glanced.Evidence, "z-secret.txt")), "token [redacted]\n")
	info, err := os.Stat(filepath.Join(glanced.Evidence, "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	equal(t, info.Mode().Perm(), os.FileMode(0))
}

// A word that closes its whole evidence folder (chmod 000) is still recorded, and its evidence is
// still scanned: the secret beside its report is redacted and named, as on the merge base.
// Zero-trust re-check zt-178s of #178 (S6).
func TestClosedWordEvidenceFolder(t *testing.T) {
	root := product(t)
	unlock(t, root)
	addWord(t, root, "store-glanced", `echo "token ghp_`+strings.Repeat("A", 36)+`" > "$VERILEX_EVIDENCE/z-secret.txt"
echo '{"verdict": "pass", "observation": "fine"}'
chmod 000 "$VERILEX_EVIDENCE"
`)
	done := verilex(t, root, nil, "run", "--json", "store-open | store-glanced")
	equal(t, done.code, 2)
	var record runner.Record
	if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
		t.Fatal(err, done.stdout, done.stderr)
	}
	if len(record.Words) != 2 || record.Words[1].Word != "store-glanced" {
		t.Fatalf("store-glanced has no word entry: %+v", record.Words)
	}
	glanced := record.Words[1]
	equal(t, string(glanced.Verdict), "inconclusive")
	contains(t, glanced.Reason.(string), "secret pattern in evidence z-secret.txt")
	if err := os.Chmod(glanced.Evidence, 0o700); err != nil {
		t.Fatal(err)
	}
	equal(t, read(t, filepath.Join(glanced.Evidence, "z-secret.txt")), "token [redacted]\n")
}

package tests

// Secrets that stay readable, and leaks nobody reports, when verilex cannot read or search all of the
// evidence (issues #297 and #300).

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DereKk8/verilex/internal/runner"
)

// setPatterns gives the product these project secret patterns, each single-quoted in YAML.
func setPatterns(t *testing.T, root string, patterns ...string) {
	t.Helper()
	write(t, filepath.Join(root, ".verilex", "config.yaml"), "project: tally\nsecret_patterns: ['"+strings.Join(patterns, "', '")+"']\n", 0644)
}

// A project pattern that backtracks without end on a word's evidence, on a value of its report, on a
// file name or on a link's target ends the word inconclusive and names the pattern by its place. The
// instance is torn down, every other secret is redacted, and no text the pattern did not check
// reaches the output or a record (issue #297).
func TestAProjectPatternThatNeverEndsStillGivesAVerdict(t *testing.T) {
	t.Parallel()
	const pass = `echo '{"verdict": "pass", "observation": "fine"}'` + "\n"
	const runOfX = `x=$(head -c 200 /dev/zero | tr '\0' x)` + "\n"
	for _, c := range []struct{ name, pattern, script, reason string }{
		{"file", `(x+x+)+y`, runOfX + `echo "$x" > "$VERILEX_EVIDENCE/a.log"` + "\n" + pass, "cannot scan evidence a.log: project secret_patterns[0] timed out"},
		{"file with other secrets", `(x+x+)+y`, runOfX + `printf 'ghp_%s\nPROBE-1234\n%s\n' "$(printf 'A%.0s' $(seq 36))" "$x" > "$VERILEX_EVIDENCE/a.log"
echo "ghp_$(printf 'A%.0s' $(seq 36)) PROBE-1234 xxxy" > "$VERILEX_EVIDENCE/z.log"
` + pass, "secret pattern in evidence a.log"},
		{"report value", `^(x+x+)+y$`, runOfX + `echo "{\"verdict\": \"pass\", \"observation\": \"$x\"}"` + "\n", "cannot scan evidence stdout: project secret_patterns[0] timed out"},
		{"file name", `(x+x+)+y`, runOfX + `echo fine > "$VERILEX_EVIDENCE/$x"` + "\n" + pass, "cannot scan evidence [redacted]: project secret_patterns[0] timed out"},
		{"link target", `(x+x+)+y`, runOfX + `ln -s "/missing/$x" "$VERILEX_EVIDENCE/a-link"` + "\n" + pass, "cannot scan evidence a-link: project secret_patterns[0] timed out"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := product(t)
			setPatterns(t, root, c.pattern, "PROBE-[0-9]{4}")
			addWord(t, root, "store-glanced", c.script)
			done := verilex(t, root, map[string]string{"VERILEX_FAULT_SEARCH_LIMIT": "1s"}, "run", "store-open | store-glanced")
			contains(t, done.stdout, "  inconclusive  store-glanced: "+c.reason+"\n")
			equal(t, done.code, 2)
			equal(t, stores(t, root), []string{})
			record := lastRun(t, root)
			equal(t, record.Cleanup, "done")
			state := filepath.Join(filepath.Dir(root), "state")
			for _, text := range []string{done.stdout + done.stderr, read(t, filepath.Join(record.Dir, "run.json")), read(t, filepath.Join(state, "usage", record.Run, "run.json"))} {
				if strings.Contains(text, "xxxxxxxxxx") {
					t.Fatalf("text no pattern checked reached the output or a record: %q", text)
				}
			}
			if c.name == "file with other secrets" {
				equal(t, read(t, filepath.Join(record.Words[1].Evidence, "a.log")), "[redacted]\n[redacted]\n"+strings.Repeat("x", 200)+"\n")
				equal(t, read(t, filepath.Join(record.Words[1].Evidence, "z.log")), "[redacted] [redacted] [redacted]\n")
			}
		})
	}

	t.Run("launch value", func(t *testing.T) {
		t.Parallel()
		root := product(t)
		setPatterns(t, root, `^(x+x+)+y$`)
		launch := filepath.Join(root, ".verilex", "frame", "launch")
		edit(t, launch, `{"store": str(store)}`, `{"store": str(store), "dsn": "x" * 200}`)
		done := verilex(t, root, map[string]string{"VERILEX_FAULT_SEARCH_LIMIT": "1s"}, "run", "--json", "store-open")
		equal(t, done.code, 2)
		record := lastRun(t, root)
		equal(t, record.Frame[0].Scan, runner.Scan{Unread: "stdout", Failure: "project secret_patterns[0] timed out"})
		equal(t, record.Instance, any(nil))
		equal(t, stores(t, root), []string{})
		if text := done.stdout + done.stderr + read(t, filepath.Join(record.Dir, "run.json")); strings.Contains(text, "xxxxxxxxxx") {
			t.Fatalf("text no pattern checked reached the output or the record: %q", text)
		}
	})
}

// However many texts a project pattern never ends on, the run ends: each one it does not finish
// halves its time, and at last it searches no other, not even a name (issue #297).
func TestAProjectPatternThatNeverEndsOnManyFilesStillEnds(t *testing.T) {
	t.Parallel()
	root := product(t)
	setPatterns(t, root, `(x+x+)+y`)
	addWord(t, root, "store-glanced", `x=$(head -c 200 /dev/zero | tr '\0' x)
for n in $(seq 100 199); do echo "$x" > "$VERILEX_EVIDENCE/$n.log"; done
echo "ghp_$(printf 'A%.0s' $(seq 36))" > "$VERILEX_EVIDENCE/z.log"
echo '{"verdict": "pass", "observation": "fine"}'
`)
	started := time.Now()
	done := verilex(t, root, map[string]string{"VERILEX_FAULT_SEARCH_LIMIT": "2s"}, "run", "store-open | store-glanced")
	contains(t, done.stdout, "  inconclusive  store-glanced: secret pattern in evidence ")
	equal(t, done.code, 2)
	equal(t, read(t, filepath.Join(lastRun(t, root).Words[1].Evidence, "z.log")), "[redacted]\n")
	// 100 files at 2 s each take 200 s.
	if took := time.Since(started); took > time.Minute {
		t.Fatalf("the run took %v", took)
	}
}

// startsWith puts a script before the rest of a Python frame step.
func startsWith(t *testing.T, root, step, script string) {
	t.Helper()
	path := filepath.Join(root, ".verilex", "frame", step)
	first, rest, _ := strings.Cut(read(t, path), "\n")
	write(t, path, first+"\n"+script+rest, 0755)
}

// closedLink is a Python script that leaves a link to a file nobody can read and, when leak is set, a
// log that holds a token.
func closedLink(t *testing.T, leak bool) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads a closed file")
	}
	closed := filepath.Join(t.TempDir(), "closed.txt")
	write(t, closed, "fine\n", 0)
	script := fmt.Sprintf("import os\nos.symlink(%q, os.path.join(os.environ[\"VERILEX_EVIDENCE\"], \"a-link\"))\n", closed)
	if leak {
		script += `open(os.path.join(os.environ["VERILEX_EVIDENCE"], "z.log"), "w").write("ghp_" + "A" * 36 + "\n")` + "\n"
	}
	return script
}

// A leak in a frame step's evidence is still the run's cause after the scan at teardown, which finds
// only the entry verilex cannot read, because the secret is redacted by then (issue #300, L1).
func TestTeardownKeepsTheNameOfALaunchLeak(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"launch", "doctor"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			root := product(t)
			startsWith(t, root, step, closedLink(t, true))
			done := verilex(t, root, nil, "run", "store-open")
			equal(t, done.code, 2)
			contains(t, done.stdout, "  cause: secret pattern in evidence z.log\n")
			record := lastRun(t, root)
			frame := record.Frame[0]
			if step == "doctor" {
				frame = record.Frame[1]
			}
			equal(t, frame.Scan, runner.Scan{Leak: "z.log", Unread: "a-link"})
			noSecret(t, root, done, "ghp_"+strings.Repeat("A", 36))
		})
	}
}

// A leak in the evidence of a teardown that was killed is still the run's cause after a retry whose
// own teardown leaves an entry verilex cannot read (issue #300, L1).
func TestRetriedCleanupKeepsTheNameOfAnEarlierTeardownsLeak(t *testing.T) {
	t.Parallel()
	root := product(t)
	kept := keptRecord(t, verilex(t, root, nil, "run", "--json", "--keep", "store-open"))
	path := filepath.Join(root, ".verilex", "frame", "cleanup")
	cleanup := read(t, path)
	write(t, path, `#!/usr/bin/env python3
import os
open(os.path.join(os.environ["VERILEX_EVIDENCE"], "z.log"), "w").write("ghp_" + "A" * 36 + "\n")
os.kill(os.getppid(), 9)
`, 0755)
	if done := verilex(t, root, nil, "cleanup", kept.Run); done.code != -1 {
		t.Fatalf("the first cleanup was not killed: %+v", done)
	}
	write(t, path, cleanup, 0755)
	startsWith(t, root, "cleanup", closedLink(t, false))
	done := verilex(t, root, nil, "cleanup", kept.Run)
	equal(t, done, output{2, "cleanup: done; " + kept.Run + " is now inconclusive: secret pattern in evidence z.log\n", ""})
	record := lastRun(t, root)
	equal(t, record.Frame[len(record.Frame)-1].Scan, runner.Scan{Leak: "z.log", Unread: "a-link"})
	noSecret(t, root, done, "ghp_"+strings.Repeat("A", 36))
}

// A secret only the decoded report shows is found in a stdout its step closed: the whole stdout is
// replaced and named (issue #300, D1).
func TestASecretInAClosedReportIsNamed(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads a closed file")
	}
	t.Run("word", func(t *testing.T) {
		t.Parallel()
		root := product(t)
		setPatterns(t, root, `^hunter2$`)
		addWord(t, root, "store-glanced", `echo '{"verdict": "pass", "observation": "hunter2"}'
chmod 000 "$VERILEX_EVIDENCE/stdout"
`)
		done := verilex(t, root, nil, "run", "store-open | store-glanced")
		equal(t, done.code, 2)
		contains(t, done.stdout, "  inconclusive  store-glanced: secret pattern in evidence stdout\n")
		reopened(t, filepath.Join(lastRun(t, root).Words[1].Evidence, "stdout"))
		noSecret(t, root, done, "hunter2")
	})
	t.Run("clean word", func(t *testing.T) {
		t.Parallel()
		root := product(t)
		setPatterns(t, root, `^hunter2$`)
		addWord(t, root, "store-glanced", `echo '{"verdict": "pass", "observation": "fine"}'
chmod 000 "$VERILEX_EVIDENCE/stdout"
`)
		done := verilex(t, root, nil, "run", "store-open | store-glanced")
		equal(t, done.code, 2)
		contains(t, done.stdout, "  inconclusive  store-glanced: stdout is not one result JSON object\n")
	})
	t.Run("launch", func(t *testing.T) {
		t.Parallel()
		root := product(t)
		setPatterns(t, root, `^hunter2$`)
		launch := filepath.Join(root, ".verilex", "frame", "launch")
		edit(t, launch, `{"store": str(store)}`, `{"store": str(store), "dsn": "hunter2"}`)
		appendTo(t, launch, "\nos.chmod(os.path.join(os.environ[\"VERILEX_EVIDENCE\"], \"stdout\"), 0)\n")
		done := verilex(t, root, nil, "run", "store-open")
		equal(t, done.code, 2)
		record := lastRun(t, root)
		equal(t, record.Frame[0].Leak, "stdout")
		equal(t, stores(t, root), []string{})
		reopened(t, filepath.Join(record.Frame[0].Evidence, "stdout"))
		noSecret(t, root, done, "hunter2")
	})
}

// A secret only decoding shows is also found in a launch report that is no object with an instance,
// which verilex cannot use (issue #300).
func TestASecretInAnUnusableLaunchReportIsNamed(t *testing.T) {
	t.Parallel()
	root := product(t)
	setPatterns(t, root, `^hunter2$`)
	edit(t, filepath.Join(root, ".verilex", "frame", "launch"), `{"instance": {"store": str(store)}}`, `["hunter2"]`)
	done := verilex(t, root, nil, "run", "store-open")
	equal(t, done.code, 2)
	record := lastRun(t, root)
	equal(t, record.Frame[0].Leak, "stdout")
	equal(t, read(t, filepath.Join(record.Frame[0].Evidence, "stdout")), "[redacted]")
	equal(t, stores(t, root), []string{})
	noSecret(t, root, done, "hunter2")
}

// reopened checks that path is still closed, as the step left it, and holds only the marker.
func reopened(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, info.Mode().Perm(), os.FileMode(0))
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	equal(t, read(t, path), "[redacted]")
}

// A stdout that goes away after the scan, while its report holds a secret, leaves the word in the run
// with the leak named, not `not run` (issue #300, S3).
func TestAReportRemovedAfterTheScanKeepsItsWord(t *testing.T) {
	t.Parallel()
	root := product(t)
	setPatterns(t, root, `^hunter2$`)
	addWord(t, root, "store-glanced", `echo '{"verdict": "pass", "observation": "hunter2"}'`+"\n")
	done := verilex(t, root, map[string]string{"VERILEX_FAULT_REMOVE_REPORT": "02-store-glanced"}, "run", "store-open | store-glanced")
	equal(t, done.code, 2)
	contains(t, done.stdout, "  inconclusive  store-glanced: secret pattern in evidence stdout\n")
	word := lastRun(t, root).Words[1]
	equal(t, word.Observation, any("[redacted]"))
	if _, err := os.Lstat(filepath.Join(word.Evidence, "stdout")); !os.IsNotExist(err) {
		t.Fatalf("stdout is back: %v", err)
	}
	noSecret(t, root, done, "hunter2")
}

// An evidence folder verilex cannot list, here one another user owns, is named, and the word stays in
// the run. verilex still scans its own records there, whose names it knows (issue #300, R1).
func TestAnEvidenceFolderThatDoesNotListIsNamed(t *testing.T) {
	t.Parallel()
	otherUser(t)
	for _, c := range []struct{ name, script, reason, stderr string }{
		{"clean", "", "cannot scan evidence 02-store-glanced: permission denied", ""},
		{"secret in stderr", `echo "ghp_$(printf 'A%.0s' $(seq 36))" >&2` + "\n", "secret pattern in evidence stderr", "[redacted]\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := product(t)
			t.Cleanup(func() {
				exec.Command("unshare", "--map-auto", "--map-root-user", "rm", "-rf", filepath.Join(filepath.Dir(root), "state")).Run()
			})
			addWord(t, root, "store-glanced", c.script+`echo '{"verdict": "pass", "observation": "fine"}'
chmod 733 "$VERILEX_EVIDENCE"
unshare --map-auto --map-root-user chown 1:1 "$VERILEX_EVIDENCE"
`)
			done := verilex(t, root, nil, "run", "store-open | store-glanced")
			equal(t, done.code, 2)
			contains(t, done.stdout, "  inconclusive  store-glanced: "+c.reason+"\n")
			record := lastRun(t, root)
			equal(t, record.Cleanup, "done")
			equal(t, stores(t, root), []string{})
			equal(t, read(t, filepath.Join(record.Words[1].Evidence, "stderr")), c.stderr)
		})
	}
}

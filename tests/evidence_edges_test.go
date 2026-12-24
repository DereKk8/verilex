package tests

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DereKk8/verilex/internal/runner"
)

// An earlier word that makes a later word's evidence folder with a link at stderr and no stdout
// ends the later word inconclusive on the link, with a word record, and writes nothing through
// it. Issue #151.
func TestPremadeEvidenceWithLinkedStderrAndNoStdout(t *testing.T) {
	root := product(t)
	outside := filepath.Join(t.TempDir(), "outside")
	write(t, outside, "sentinel\n", 0600)
	addWord(t, root, "store-glanced", `run=$(dirname "$VERILEX_EVIDENCE")
mkdir "$run/03-store-peeked"
ln -s "$OUTSIDE" "$run/03-store-peeked/stderr"
echo '{"verdict": "pass", "observation": "fine"}'
`)
	addWord(t, root, "store-peeked", `echo '{"verdict": "pass", "observation": "fine"}'
`)
	done := verilex(t, root, map[string]string{"OUTSIDE": outside}, "run", "store-open | store-glanced | store-peeked")
	equal(t, done.code, 2)
	record := lastRun(t, root)
	equal(t, verdicts(record), []string{"green", "green", "inconclusive"})
	equal(t, record.Words[2].Reason, any("cannot scan evidence stderr: permission denied"))
	equal(t, *record.Reason, "store-peeked: cannot scan evidence stderr: permission denied")
	equal(t, read(t, outside), "sentinel\n")
	equal(t, stores(t, root), []string{})
}

// A word or frame step that makes its own evidence folder read-only after it writes still gets
// verilex's exit record with its real exit code, and keeps the folder's mode. Issue #224.
func TestReadOnlyEvidenceFolderKeepsTheExitRecord(t *testing.T) {
	for _, c := range []struct {
		name, script, exit, verdict string
		code                        int
	}{
		{"pass", `echo '{"verdict": "pass", "observation": "fine"}'
chmod 500 "$VERILEX_EVIDENCE"
`, "0\n", "green", 0},
		// The word writes its own exit record first: verilex replaces it with the real code.
		{"own-exit-record", `echo 0 > "$VERILEX_EVIDENCE/exit"
echo '{"verdict": "pass", "observation": "fine"}'
chmod 500 "$VERILEX_EVIDENCE"
exit 3
`, "3\n", "inconclusive", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := product(t)
			unlock(t, root)
			addWord(t, root, "store-glanced", c.script)
			done := verilex(t, root, nil, "run", "store-open | store-glanced")
			equal(t, done.code, c.code)
			record := lastRun(t, root)
			equal(t, string(*record.Verdict), c.verdict)
			equal(t, record.Words[1].Exit != nil, true)
			equal(t, read(t, filepath.Join(record.Words[1].Evidence, "exit")), c.exit)
			info, err := os.Stat(record.Words[1].Evidence)
			if err != nil {
				t.Fatal(err)
			}
			equal(t, info.Mode().Perm(), os.FileMode(0o500))
		})
	}
	t.Run("frame-step", func(t *testing.T) {
		root := product(t)
		unlock(t, root)
		doctor := filepath.Join(root, ".verilex", "frame", "doctor")
		write(t, doctor, strings.Replace(read(t, doctor), "\nrun = ", "\nos.chmod(os.environ[\"VERILEX_EVIDENCE\"], 0o500)\nrun = ", 1), 0755)
		done := verilex(t, root, nil, "run", "store-open")
		equal(t, done.code, 0)
		record := lastRun(t, root)
		equal(t, read(t, filepath.Join(record.Frame[1].Evidence, "exit")), "0\n")
		// The doctor's folder is still read-only, so the record was written into one (#235 S3).
		info, err := os.Stat(record.Frame[1].Evidence)
		if err != nil {
			t.Fatal(err)
		}
		equal(t, info.Mode().Perm(), os.FileMode(0o500))
	})
}

// When no cleanup evidence folder can be made, the cleanup frame step's output goes nowhere, and
// verilex does not wait for a helper that keeps that output open. Issue #217.
func TestCleanupWithoutEvidenceFolderDoesNotWaitForDetachedHelper(t *testing.T) {
	root := product(t)
	unlock(t, root)
	outside := t.TempDir()
	appendTo(t, filepath.Join(root, ".verilex", "frame", "cleanup"), "import subprocess\nsubprocess.Popen([\"sleep\", \"20\"], start_new_session=True)\n")
	addWord(t, root, "store-glanced", `run=$(dirname "$VERILEX_EVIDENCE")
runs=$(dirname "$run")
mv "$run" "$run.gone"
ln -s "$OUTSIDE" "$run"
chmod 500 "$runs"
echo '{"verdict": "pass", "observation": "fine"}'
`)
	started := time.Now()
	done := verilex(t, root, map[string]string{"OUTSIDE": outside, "TMPDIR": filepath.Join(t.TempDir(), "missing")}, "run", "--json", "store-open | store-glanced")
	if took := time.Since(started); took > 10*time.Second {
		t.Fatalf("the run waited %s for the helper", took)
	}
	equal(t, done.code, 2)
	var record runner.Record
	if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
		t.Fatal(err, done.stdout, done.stderr)
	}
	equal(t, record.Cleanup, "done")
	contains(t, *record.Reason, "run directory was replaced or removed; could not create cleanup evidence folder under TMPDIR:")
	equal(t, stores(t, root), []string{})
	equal(t, entries(t, outside), []string{})
}

// A link a process plants at frame-cleanup/stdout after cleanup checked the folder sends the
// teardown's evidence to a new private folder, so the instance is still torn down. Issue #187 (S7).
func TestCleanupRecordLinkPlantedAfterTheCheck(t *testing.T) {
	root := product(t)
	outside := t.TempDir()
	record := keptRecord(t, verilex(t, root, nil, "run", "--json", "--keep", "store-open"))
	equal(t, len(stores(t, root)), 1)
	done := verilex(t, root, map[string]string{"VERILEX_FAULT_CLEANUP_LINK": filepath.Join(outside, "stdout")}, "cleanup", record.Run)
	equal(t, done.code, 2)
	contains(t, done.stdout, "frame-cleanup was replaced or blocked; cleanup evidence in "+record.Dir+".cleanup-")
	cleanedUp(t, root, outside, done)
	saved := lastRun(t, root)
	equal(t, saved.Cleanup, "done")
	equal(t, *saved.Verdict, "inconclusive")
}

// A word in a run that continues a kept run, and replaces the runs folder or the project's state
// folder with a link, still has its instance torn down. Issue #187 (S2).
func TestContinuedRunWithReplacedRunsFolderTearsDown(t *testing.T) {
	for name, folder := range map[string]string{"runs": `$(dirname "$run")`, "project": `$(dirname "$(dirname "$run")")`} {
		t.Run(name, func(t *testing.T) {
			root := product(t)
			admitted(t, root, "store-open")
			kept := keptRecord(t, verilex(t, root, nil, "run", "--json", "--keep", "store-open"))
			plantingWord(t, root, `folder=`+folder+`
mv "$folder" "$folder.gone"
ln -s "$folder.gone" "$folder"`)
			// The moved runs folder sends cleanup's evidence to TMPDIR, so the test gives it its own
			// (#235 V2), resolved so the reason below can name it.
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			done := verilex(t, root, map[string]string{"TMPDIR": tmp}, "run", "--json", "--continue", kept.Run, "store-open | store-glanced")
			equal(t, done.code, 2)
			equal(t, stores(t, root), []string{})
			var record runner.Record
			if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
				t.Fatal(err, done.stdout, done.stderr)
			}
			equal(t, record.Cleanup, "done")
			equal(t, *record.Verdict, "inconclusive")
			contains(t, *record.Reason, "run directory was replaced or removed; cleanup evidence in "+filepath.Join(tmp, "verilex-cleanup-"))
		})
	}
}

// A frame step whose own output holds the literal [redacted] leaves a first cleanup green, and
// makes a retried cleanup inconclusive, because verilex cannot tell it from the marker an older
// verilex's cleanup left (docs/trust-frame.md). Issue #207, measured for the doctor.
func TestRetriedCleanupCountsAFrameStepsOwnMarker(t *testing.T) {
	for _, retried := range []bool{false, true} {
		t.Run(map[bool]string{false: "first", true: "retried"}[retried], func(t *testing.T) {
			root := product(t)
			doctor := filepath.Join(root, ".verilex", "frame", "doctor")
			write(t, doctor, strings.Replace(read(t, doctor), "\nrun = ", "\nprint(\"config token=[redacted]\")\nrun = ", 1), 0755)
			admitted(t, root, "store-open")
			kept := keptRun(t, verilex(t, root, nil, "run", "--keep", "store-open"))
			if !retried {
				equal(t, verilex(t, root, nil, "cleanup", kept), output{0, "cleanup: done\n", ""})
				return
			}
			failCleanupOnMissingLaunch(t, root, kept, kept)
			equal(t, verilex(t, root, nil, "cleanup", kept), output{2, "cleanup: done; " + kept + " is now inconclusive: secret pattern in evidence stdout\n", ""})
			equal(t, stores(t, root), []string{})
		})
	}
}

// A run already inconclusive for another cause still says so when a green word's evidence is
// gone after cleanup. Issue #235 (S4).
func TestLostGreenEvidenceIsNamedOnAnInconclusiveRun(t *testing.T) {
	root := product(t)
	addWord(t, root, "store-glanced", `command rm -rf "$(dirname "$VERILEX_EVIDENCE")/01-store-open"
echo '{"verdict": "pass", "observation": "fine"}'
exit 3
`)
	done := verilex(t, root, nil, "run", "store-open | store-glanced")
	equal(t, done.code, 2)
	contains(t, done.stdout, "evidence did not survive cleanup")
	record := lastRun(t, root)
	equal(t, *record.Reason, "evidence did not survive cleanup")
	equal(t, *record.EvidenceKept, false)
	equal(t, stores(t, root), []string{})
}

// A late link at frame-cleanup/stdout when no private folder can be made still tears the
// instance down, with no evidence, and names why. Issue #235 (V1).
func TestCleanupRecordLinkPlantedWithNoPrivateFolder(t *testing.T) {
	root := product(t)
	unlock(t, root)
	outside := t.TempDir()
	record := keptRecord(t, verilex(t, root, nil, "run", "--json", "--keep", "store-open"))
	if err := os.Chmod(filepath.Dir(record.Dir), 0o500); err != nil {
		t.Fatal(err)
	}
	done := verilex(t, root, map[string]string{"VERILEX_FAULT_CLEANUP_LINK": filepath.Join(outside, "stdout"), "TMPDIR": filepath.Join(t.TempDir(), "missing")}, "cleanup", record.Run)
	equal(t, done.code, 2)
	contains(t, done.stdout, "cleanup: done; "+record.Run+" is now inconclusive: frame-cleanup was replaced or blocked; could not create cleanup evidence folder")
	cleanedUp(t, root, outside, done)
}

// Cleanup's own folder made read-only after cleanup checked it sends the teardown's evidence to a
// new private folder, so the instance is still torn down. Issue #233 (S1).
func TestCleanupFolderMadeReadOnlyAfterTheCheck(t *testing.T) {
	root := product(t)
	unlock(t, root)
	record := keptRecord(t, verilex(t, root, nil, "run", "--json", "--keep", "store-open"))
	done := verilex(t, root, map[string]string{"VERILEX_FAULT_CLEANUP_CHMOD": "1"}, "cleanup", record.Run)
	equal(t, done.code, 2)
	contains(t, done.stdout, "cleanup: done; "+record.Run+" is now inconclusive: frame-cleanup was replaced or blocked; cleanup evidence in "+record.Dir+".cleanup-")
	equal(t, stores(t, root), []string{})
}

// The runs folder moved aside after cleanup checked the run directory, and before it reads the
// kept runs' records, still lets a continuing run tear its instance down. Issue #233 (S2).
// Rule: a runs folder a process moves after cleanup checked the run directory and opened
// frame-cleanup is a replaced run directory, as one moved before the check is: the teardown runs
// in a new private folder and the run names the replacement, never a blocked frame-cleanup or a
// pending cleanup. Issue #243 (S1).
func TestRunsFolderMovedAfterCleanupOpensItsFolder(t *testing.T) {
	root := product(t)
	admitted(t, root, "store-open")
	kept := keptRecord(t, verilex(t, root, nil, "run", "--json", "--keep", "store-open"))
	done := verilex(t, root, map[string]string{"VERILEX_FAULT_CLEANUP_MOVE_RUNS": "1", "TMPDIR": t.TempDir()}, "run", "--json", "--continue", kept.Run, "store-open")
	equal(t, done.code, 2)
	equal(t, stores(t, root), []string{})
	var record runner.Record
	if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
		t.Fatal(err, done.stdout, done.stderr)
	}
	equal(t, record.Cleanup, "done")
	equal(t, *record.Verdict, "inconclusive")
	contains(t, *record.Reason, "run directory was replaced or removed; cleanup evidence in ")
}

// Rule: a plain cleanup whose runs folder a process moves after it opened frame-cleanup tears
// the instance down and names the replaced run directory. Issue #243 (S1).
func TestRunsFolderMovedAfterPlainCleanupOpensItsFolder(t *testing.T) {
	root := product(t)
	admitted(t, root, "store-open")
	kept := keptRecord(t, verilex(t, root, nil, "run", "--json", "--keep", "store-open"))
	done := verilex(t, root, map[string]string{"VERILEX_FAULT_CLEANUP_MOVE_RUNS": "1", "TMPDIR": t.TempDir()}, "cleanup", kept.Run)
	equal(t, stores(t, root), []string{})
	equal(t, done.code, 2)
	contains(t, done.stderr, "verilex: refused: run directory was replaced or removed; cleanup evidence in ")
}

// Rule: a word whose evidence folder a process makes unwritable before the word starts is
// inconclusive and names the folder; the word never starts, the run never names a false cause, and
// the teardown runs. Issue #243 (AT1).
func TestWordEvidenceFolderRefusedBeforeStart(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"500", "0"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			root := product(t)
			done := verilex(t, root, map[string]string{"VERILEX_FAULT_WORD_CHMOD": "02-item-stored=" + mode}, "run", "--json", chain)
			equal(t, done.code, 2)
			equal(t, stores(t, root), []string{})
			var record runner.Record
			if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
				t.Fatal(err, done.stdout, done.stderr)
			}
			equal(t, record.Cleanup, "done")
			equal(t, *record.Verdict, "inconclusive")
			equal(t, len(record.Words), 2)
			equal(t, record.Words[1].Verdict, "inconclusive")
			equal(t, *record.Words[1].Exit, 2)
			equal(t, fmt.Sprint(record.Words[1].Reason), "cannot scan evidence 02-item-stored: permission denied")
		})
	}
}

func TestRunsFolderMovedAsCleanupStarts(t *testing.T) {
	root := product(t)
	admitted(t, root, "store-open")
	kept := keptRecord(t, verilex(t, root, nil, "run", "--json", "--keep", "store-open"))
	done := verilex(t, root, map[string]string{"VERILEX_FAULT_MOVE_RUNS": "1", "TMPDIR": t.TempDir()}, "run", "--json", "--continue", kept.Run, "store-open")
	equal(t, done.code, 2)
	equal(t, stores(t, root), []string{})
	var record runner.Record
	if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
		t.Fatal(err, done.stdout, done.stderr)
	}
	equal(t, record.Cleanup, "done")
	equal(t, *record.Verdict, "inconclusive")
	contains(t, *record.Reason, "run directory was replaced or removed; ")
}

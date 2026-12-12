package tests

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/DereKk8/verilex/internal/glob"
	"github.com/DereKk8/verilex/internal/runner"
)

func TestCleanupWithLinkedEvidenceDestination(t *testing.T) {
	for _, name := range []string{"control", "link"} {
		t.Run(name, func(t *testing.T) {
			root := product(t)
			started := verilex(t, root, nil, "run", "--json", "--keep", "store-open")
			equal(t, started.code, 0)
			var record runner.Record
			if err := json.Unmarshal([]byte(started.stdout), &record); err != nil {
				t.Fatal(err, started.stdout, started.stderr)
			}
			stores := filepath.Join(filepath.Dir(root), "stores")
			before, err := os.ReadDir(stores)
			if err != nil {
				t.Fatal(err)
			}
			equal(t, len(before), 1)

			outside := t.TempDir()
			if name == "link" {
				if err := os.Symlink(outside, filepath.Join(record.Dir, "frame-cleanup")); err != nil {
					t.Fatal(err)
				}
			}

			cleaned := verilex(t, root, nil, "cleanup", record.Run)
			if name == "link" {
				equal(t, cleaned.code, 2)
				contains(t, cleaned.stdout, "frame-cleanup was replaced or blocked; cleanup evidence in ")
			} else {
				equal(t, cleaned, output{0, "cleanup: done\n", ""})
			}
			entries, err := os.ReadDir(outside)
			if err != nil {
				t.Fatal(err)
			}
			equal(t, len(entries), 0)
			after, err := os.ReadDir(stores)
			if err != nil {
				t.Fatal(err)
			}
			if len(after) != 0 {
				t.Fatalf("cleanup left %d store(s); exit=%d; stderr=%q",
					len(after), cleaned.code, cleaned.stderr)
			}
		})
	}
}

// plants are what a word can leave where cleanup writes, in its own run directory, and what each
// makes of the run: "blocked" names the entry and sends cleanup's evidence to a new folder beside
// the run, and "green" leaves the run green because verilex replaces or repairs its own entry.
// A Python cache a word replaced is removed when a kept run ends, so "pycache" is blocked at the
// end of a run and green when `verilex cleanup` tears a kept instance down.
var plants = map[string]struct{ plant, effect string }{
	"frame-cleanup-link":              {`ln -s "$OUTSIDE" "$run/frame-cleanup"`, "blocked"},
	"frame-cleanup-file":              {`: > "$run/frame-cleanup"`, "blocked"},
	"frame-cleanup-fifo":              {`mkfifo "$run/frame-cleanup"`, "blocked"},
	"frame-cleanup-read-only":         {`mkdir -m 500 "$run/frame-cleanup"`, "blocked"},
	"cleanup-stdout-link":             {`mkdir "$run/frame-cleanup" && ln -s "$OUTSIDE/stdout" "$run/frame-cleanup/stdout"`, "blocked"},
	"cleanup-stdout-fifo":             {`mkdir "$run/frame-cleanup" && mkfifo "$run/frame-cleanup/stdout"`, "blocked"},
	"cleanup-stdout-hard-link":        {`mkdir "$run/frame-cleanup" && : > "$run/target" && ln "$run/target" "$run/frame-cleanup/stdout"`, "blocked"},
	"cleanup-stdout-in-read-only-dir": {`mkdir "$run/frame-cleanup" && : > "$run/frame-cleanup/stdout" && chmod 400 "$run/frame-cleanup/stdout" && chmod 500 "$run/frame-cleanup"`, "blocked"},
	"cleanup-exit-dir":                {`mkdir -p "$run/frame-cleanup/exit"`, "blocked"},
	"cleanup-stdout-file":             {`mkdir "$run/frame-cleanup" && echo planted > "$run/frame-cleanup/stdout"`, "green"},
	"cleanup-stdout-read-only":        {`mkdir "$run/frame-cleanup" && echo planted > "$run/frame-cleanup/stdout" && chmod 400 "$run/frame-cleanup/stdout"`, "green"},
	"pycache-link":                    {`rm -rf "$run/pycache" && ln -s "$OUTSIDE" "$run/pycache"`, "pycache"},
	"pycache-file":                    {`rm -rf "$run/pycache" && : > "$run/pycache"`, "pycache"},
	"run-dir-read-only":               {`chmod 500 "$run"`, "green"},
	"run-dir-closed":                  {`chmod 000 "$run"`, "green"},
	"lock-link":                       {`rm -f "$run/run.lock" && ln -s "$OUTSIDE/lock" "$run/run.lock"`, "green"},
	"lock-read-only":                  {`chmod 400 "$run/run.lock"`, "green"},
	"lock-closed":                     {`chmod 000 "$run/run.lock"`, "green"},
	"record-dir":                      {`rm -f "$run/run.json" && mkdir "$run/run.json"`, "green"},
	"record-closed-dir":               {`rm -f "$run/run.json" && mkdir -m 000 "$run/run.json"`, "green"},
	"lock-closed-dir":                 {`rm -f "$run/run.lock" && mkdir -m 000 "$run/run.lock"`, "green"},
	// Issue #187 (S5, V1): a read-only directory holding entries is emptied and replaced.
	"record-read-only-full-dir": {`rm -f "$run/run.json" && mkdir -p "$run/run.json/sub" && : > "$run/run.json/sub/x" && chmod 500 "$run/run.json/sub" "$run/run.json"`, "green"},
	"lock-read-only-full-dir":   {`rm -f "$run/run.lock" && mkdir -p "$run/run.lock/sub" && : > "$run/run.lock/sub/x" && chmod 500 "$run/run.lock/sub" "$run/run.lock"`, "green"},
}

// plantingWord adds a word that leaves plant in its run directory and passes.
func plantingWord(t *testing.T, root, plant string) {
	t.Helper()
	addWord(t, root, "store-glanced", `run=$(dirname "$VERILEX_EVIDENCE")
`+plant+`
echo '{"verdict": "pass", "observation": "fine"}'
`)
}

// cleanedUp fails unless no store is left and nothing was written outside.
func cleanedUp(t *testing.T, root, outside string, done output) {
	t.Helper()
	if left := stores(t, root); len(left) != 0 {
		t.Fatalf("cleanup left %v; %+v", left, done)
	}
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("cleanup wrote %s outside the run; %+v", entries[0].Name(), done)
	}
}

// keptRecord reads the record a `run --json --keep` printed.
func keptRecord(t *testing.T, done output) runner.Record {
	t.Helper()
	var record runner.Record
	if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
		t.Fatal(err, done.stdout, done.stderr)
	}
	equal(t, record.Cleanup, "kept")
	return record
}

// Whatever a word leaves where cleanup writes, a run still tears its instance down and writes
// nothing outside the run: at the end of the run, through `verilex cleanup` after --keep, and at
// the end of a run that continues a kept one. What blocks cleanup's own folder is named, and the
// run is inconclusive on every route.
func TestCleanupDestinationPlantedByWord(t *testing.T) {
	for name, c := range plants {
		// blocked reports whether the plant makes the run inconclusive on a route that ends with
		// `verilex cleanup` of a kept run (keep) or with the run's own cleanup.
		blocked := func(keep bool) bool { return c.effect == "blocked" || c.effect == "pycache" && !keep }
		// checked fails unless the run ended as the plant's effect says.
		checked := func(t *testing.T, root string, done output, record runner.Record, keep bool) {
			t.Helper()
			equal(t, record.Cleanup, "done")
			// Whatever the word left, every run of the project can still be listed.
			equal(t, verilex(t, root, nil, "runs").code, 0)
			if !blocked(keep) {
				equal(t, done.code, 0)
				equal(t, *record.Verdict, "green")
				return
			}
			what := "frame-cleanup"
			if c.effect == "pycache" {
				what = "pycache"
			}
			equal(t, done.code, 2)
			equal(t, *record.Verdict, "inconclusive")
			contains(t, *record.Reason, what+" was replaced or blocked; cleanup evidence in "+record.Dir+".cleanup-")
		}
		t.Run(name+"/run", func(t *testing.T) {
			root := product(t)
			unlock(t, root)
			outside := t.TempDir()
			plantingWord(t, root, c.plant)
			done := verilex(t, root, map[string]string{"OUTSIDE": outside}, "run", "store-open | store-glanced")
			cleanedUp(t, root, outside, done)
			checked(t, root, done, lastRun(t, root), false)
		})
		t.Run(name+"/keep-then-cleanup", func(t *testing.T) {
			root := product(t)
			unlock(t, root)
			outside := t.TempDir()
			plantingWord(t, root, c.plant)
			record := keptRecord(t, verilex(t, root, map[string]string{"OUTSIDE": outside}, "run", "--json", "--keep", "store-open | store-glanced"))
			equal(t, len(stores(t, root)), 1)
			done := verilex(t, root, nil, "cleanup", record.Run)
			cleanedUp(t, root, outside, done)
			checked(t, root, done, lastRun(t, root), true)
		})
		t.Run(name+"/continue", func(t *testing.T) {
			root := product(t)
			unlock(t, root)
			outside := t.TempDir()
			plantingWord(t, root, c.plant)
			admitted(t, root, "store-open")
			kept := keptRecord(t, verilex(t, root, nil, "run", "--json", "--keep", "store-open"))
			done := verilex(t, root, map[string]string{"OUTSIDE": outside}, "run", "--json", "--continue", kept.Run, "store-open | store-glanced")
			cleanedUp(t, root, outside, done)
			var record runner.Record
			if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
				t.Fatal(err, done.stdout, done.stderr)
			}
			checked(t, root, done, record, false)
		})
	}
}

// A closed directory a word leaves full at run.json or run.lock is never opened or given its owner
// access back, because a process could swap a hard link to an outside file in at that name before
// the chmod. The run then fails as before #178: a closed run.json makes the run inconclusive, and
// a kept run with either entry cannot be cleaned up until a user removes the directory (and a kept
// run.json run saved no record at all, #187).
// Zero-trust re-check of #178 (S1).
func TestClosedFullRecordDirectoryIsNotOpened(t *testing.T) {
	for _, name := range []string{"run.json", "run.lock"} {
		plant := `rm -f "$run/` + name + `" && mkdir "$run/` + name + `" && : > "$run/` + name + `/x" && chmod 000 "$run/` + name + `"`
		closed := func(t *testing.T, root string) string {
			t.Helper()
			paths, err := glob.Under(filepath.Join(filepath.Dir(root), "state", "tally", "runs"), "*/"+name)
			if err != nil || len(paths) != 1 {
				t.Fatalf("planted %s: %v %v", name, paths, err)
			}
			info, err := os.Lstat(paths[0])
			if err != nil {
				t.Fatal(err)
			}
			equal(t, info.Mode(), os.ModeDir)
			t.Cleanup(func() { _ = os.Chmod(paths[0], 0o700) })
			return filepath.Base(filepath.Dir(paths[0]))
		}
		t.Run(name+"/run", func(t *testing.T) {
			root := product(t)
			unlock(t, root)
			plantingWord(t, root, plant)
			done := verilex(t, root, nil, "run", "store-open | store-glanced")
			closed(t, root)
			equal(t, stores(t, root), []string{})
			if name == "run.json" {
				equal(t, done.code, 2)
				contains(t, done.stderr, "run.json: permission denied")
			} else {
				equal(t, done.code, 0)
			}
		})
		t.Run(name+"/keep-then-cleanup", func(t *testing.T) {
			root := product(t)
			unlock(t, root)
			plantingWord(t, root, plant)
			verilex(t, root, nil, "run", "--keep", "store-open | store-glanced")
			run := closed(t, root)
			done := verilex(t, root, nil, "cleanup", run)
			equal(t, done.code, 2)
			contains(t, done.stderr, "verilex: refused: ")
			closed(t, root)
			equal(t, len(stores(t, root)), 1)
		})
	}
}

// A word that renames its run directory and makes a new one there leaves no record at the run's
// path, so the run tears its instance down at once, even with --keep, saves its record in the
// renamed directory, and names the replacement. Issue #159 (S3).
func TestRunDirectoryReplacedByNewDirectory(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(map[bool]string{false: "run", true: "keep"}[keep], func(t *testing.T) {
			root := product(t)
			plantingWord(t, root, `mv "$run" "$run.gone" && mkdir "$run"`)
			args := []string{"run", "--json", "store-open | store-glanced"}
			if keep {
				args = append(args, "--keep")
			}
			done := verilex(t, root, nil, args...)
			equal(t, done.code, 2)
			equal(t, stores(t, root), []string{})
			var record runner.Record
			if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
				t.Fatal(err, done.stdout, done.stderr)
			}
			equal(t, *record.Verdict, "inconclusive")
			equal(t, record.Cleanup, "done")
			contains(t, *record.Reason, "run directory was replaced or removed; cleanup evidence in "+record.Dir+".cleanup-")
			saved, err := runner.ReadRecord(filepath.Join(record.Dir+".gone", "run.json"))
			if err != nil {
				t.Fatal(err)
			}
			equal(t, saved.Cleanup, "done")
			equal(t, *saved.Verdict, "inconclusive")
			// No command can mistake the word's empty directory for the run.
			cleaned := verilex(t, root, nil, "cleanup", record.Run)
			equal(t, cleaned.code, 2)
			contains(t, cleaned.stderr, record.Run+" is not a run of tally")
		})
	}
}

// A kept run whose directory a process outside the run replaced with a link after the run ended
// is refused by name, and torn down once the directory is back. Issue #159 (A2).
func TestKeptRunDirectoryReplacedByLinkAfterTheRun(t *testing.T) {
	root := product(t)
	record := keptRecord(t, verilex(t, root, nil, "run", "--json", "--keep", "store-open"))
	if err := os.Rename(record.Dir, record.Dir+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(record.Dir+".moved", record.Dir); err != nil {
		t.Fatal(err)
	}
	refused := verilex(t, root, nil, "cleanup", record.Run)
	equal(t, refused, output{2, "", "verilex: refused: " + record.Run + ": run directory " + record.Dir + " is a link, and verilex does not follow it; move the real directory back to tear its instance down\n"})
	equal(t, len(stores(t, root)), 1)
	if err := os.Remove(record.Dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(record.Dir+".moved", record.Dir); err != nil {
		t.Fatal(err)
	}
	equal(t, verilex(t, root, nil, "cleanup", record.Run), output{0, "cleanup: done\n", ""})
	equal(t, stores(t, root), []string{})
}

// Onboarding trials of a word that plants a link where cleanup writes still tear every trial's
// instance down.
func TestOnboardingTrialCleanupDestinationPlantedByWord(t *testing.T) {
	root := baseline(t)
	outside := t.TempDir()
	marker := filepath.Join(t.TempDir(), "plant")
	dir := filepath.Join(root, ".verilex", "words", "item-filed")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "run.py"), storedRun(t, root), 0755)
	variant(t, root, "item-filed", pinOf(t, root, "item-added"), `#!/bin/sh
if [ -e '`+marker+`' ]; then ln -s "$OUTSIDE" "$(dirname "$VERILEX_EVIDENCE")/frame-cleanup"; fi
exec "$(dirname "$0")/run.py" "$@"
`)
	write(t, marker, "", 0600)
	done := verilex(t, root, map[string]string{"OUTSIDE": outside}, "onboard", "item-filed")
	cleanedUp(t, root, outside, done)
	// The planted trial is named, so a later change cannot skip it unnoticed.
	equal(t, done.code, 2)
	contains(t, done.stdout, "frame-cleanup was replaced or blocked")
}

// verilex cleanup never changes the mode of a file a word hard-linked at its kept run's
// run.lock: only a lock file with one name is given its owner's read and write back.
// Zero-trust re-check zt-178s of #178 (S4).
func TestCleanupLeavesHardLinkedLockTarget(t *testing.T) {
	root := product(t)
	unlock(t, root)
	outside := t.TempDir()
	target := filepath.Join(outside, "f")
	if err := os.WriteFile(target, []byte("private\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	plantingWord(t, root, `ln -f "$OUTSIDE/f" "$run/run.lock"`)
	record := keptRecord(t, verilex(t, root, map[string]string{"OUTSIDE": outside}, "run", "--json", "--keep", "store-open | store-glanced"))
	done := verilex(t, root, nil, "cleanup", record.Run)
	equal(t, done.code, 0)
	equal(t, len(stores(t, root)), 0)
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, info.Mode().Perm(), os.FileMode(0o400))
}

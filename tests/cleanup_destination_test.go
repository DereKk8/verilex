package tests

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

// plants are what a word can leave where cleanup writes, in its own run directory.
var plants = map[string]string{
	"frame-cleanup-link":  `ln -s "$OUTSIDE" "$run/frame-cleanup"`,
	"frame-cleanup-file":  `: > "$run/frame-cleanup"`,
	"cleanup-stdout-link": `mkdir "$run/frame-cleanup" && ln -s "$OUTSIDE/stdout" "$run/frame-cleanup/stdout"`,
	"cleanup-exit-dir":    `mkdir -p "$run/frame-cleanup/exit"`,
	"pycache-link":        `rm -rf "$run/pycache" && ln -s "$OUTSIDE" "$run/pycache"`,
	"lock-link":           `rm -f "$run/run.lock" && ln -s "$OUTSIDE/lock" "$run/run.lock"`,
	"record-dir":          `rm -f "$run/run.json" && mkdir "$run/run.json"`,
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
// the end of a run that continues a kept one.
func TestCleanupDestinationPlantedByWord(t *testing.T) {
	for name, plant := range plants {
		t.Run(name+"/run", func(t *testing.T) {
			root := product(t)
			outside := t.TempDir()
			plantingWord(t, root, plant)
			done := verilex(t, root, map[string]string{"OUTSIDE": outside}, "run", "store-open | store-glanced")
			cleanedUp(t, root, outside, done)
			record := lastRun(t, root)
			equal(t, record.Cleanup, "done")
			if !strings.HasPrefix(name, "lock") && !strings.HasPrefix(name, "record") {
				// What the word planted where cleanup writes is named; the run cannot be green.
				equal(t, done.code, 2)
				equal(t, *record.Verdict, "inconclusive")
				contains(t, *record.Reason, "was replaced by a link; cleanup evidence in "+record.Dir+".cleanup-")
			}
		})
		t.Run(name+"/keep-then-cleanup", func(t *testing.T) {
			root := product(t)
			outside := t.TempDir()
			plantingWord(t, root, plant)
			record := keptRecord(t, verilex(t, root, map[string]string{"OUTSIDE": outside}, "run", "--json", "--keep", "store-open | store-glanced"))
			equal(t, len(stores(t, root)), 1)
			done := verilex(t, root, nil, "cleanup", record.Run)
			cleanedUp(t, root, outside, done)
			equal(t, lastRun(t, root).Cleanup, "done")
		})
		t.Run(name+"/continue", func(t *testing.T) {
			root := product(t)
			outside := t.TempDir()
			plantingWord(t, root, plant)
			admitted(t, root, "store-open")
			kept := keptRecord(t, verilex(t, root, nil, "run", "--json", "--keep", "store-open"))
			done := verilex(t, root, map[string]string{"OUTSIDE": outside}, "run", "--continue", kept.Run, "store-open | store-glanced")
			cleanedUp(t, root, outside, done)
		})
	}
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
}

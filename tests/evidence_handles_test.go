package tests

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DereKk8/verilex/internal/runner"
)

// A1: Replacing any directory above the run folder (runs, project, VERILEX_HOME, or a parent
// above VERILEX_HOME) with a link must not let a word supply an outside report, make verilex
// write or clean up outside, or redirect later runs while the link stays.
func TestAncestorDirectoryLinkIsNotFollowed(t *testing.T) {
	cases := []struct {
		name string
		// relFromLink is the path from the replaced directory down to the runs folder.
		relFromLink string
		// linkExpr computes the directory path to replace from $VERILEX_EVIDENCE.
		linkExpr string
		keep     bool
	}{
		{"runs", "", `dirname "$(dirname "$VERILEX_EVIDENCE")"`, false},
		{"runs-keep", "", `dirname "$(dirname "$VERILEX_EVIDENCE")"`, true},
		{"project", "runs", `dirname "$(dirname "$(dirname "$VERILEX_EVIDENCE")")"`, false},
		{"state-home", filepath.Join("tally", "runs"), `dirname "$(dirname "$(dirname "$(dirname "$VERILEX_EVIDENCE")")")"`, false},
		{"above-home", filepath.Join("state", "tally", "runs"), `dirname "$(dirname "$(dirname "$(dirname "$(dirname "$VERILEX_EVIDENCE")")")")"`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := product(t)
			base := filepath.Dir(root)
			home := filepath.Join(base, "box", "state")
			outside := t.TempDir()
			passReport := `{"verdict": "pass", "observation": "outside"}` + "\n"
			// The word creates the matching subtree inside $OUTSIDE for this run's id, then
			// replaces the ancestor directory with a link to $OUTSIDE.
			addWord(t, root, "store-glanced", `run=$(basename "$(dirname "$VERILEX_EVIDENCE")")
target=$(`+c.linkExpr+`)
dest="$OUTSIDE"
if [ -n "$REL" ]; then dest="$OUTSIDE/$REL"; fi
mkdir -p "$dest/$run/frame-launch" "$dest/$run/frame-doctor" "$dest/$run/01-store-open" "$dest/$run/02-store-glanced" "$dest/$run/pycache"
printf '%s' "$PASS_REPORT" > "$dest/$run/01-store-open/stdout"
printf '%s' "$PASS_REPORT" > "$dest/$run/02-store-glanced/stdout"
printf 'sentinel\n' > "$dest/$run/02-store-glanced/exit"
printf 'sentinel\n' > "$dest/$run/run.json"
printf 'keep\n' > "$dest/$run/pycache/sentinel"
mv "$target" "$target.gone"
ln -s "$OUTSIDE" "$target"
echo '{"verdict": "fail", "observation": "real", "preconditions_held": true}'
`)
			env := map[string]string{
				"VERILEX_HOME": home,
				"OUTSIDE":      outside,
				"REL":          c.relFromLink,
				"PASS_REPORT":  passReport,
			}
			args := []string{"run", "--json", "store-open | store-glanced"}
			if c.keep {
				args = append(args, "--keep")
			}
			done := verilex(t, root, env, args...)
			equal(t, done.code, 2)
			var record runner.Record
			if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
				t.Fatal(err, done.stdout, done.stderr)
			}
			equal(t, *record.Verdict, "inconclusive")
			equal(t, verdicts(record), []string{"green", "inconclusive"})
			equal(t, record.Words[1].Reason, any("cannot scan evidence 02-store-glanced: permission denied"))
			equal(t, record.Words[1].Observation, nil)
			// The instance is still torn down, even with --keep, without writing into $OUTSIDE.
			equal(t, record.Cleanup, "done")
			equal(t, stores(t, root), []string{})
			const prefix = "run directory was replaced or removed; cleanup evidence in "
			contains(t, *record.Reason, prefix)
			contains(t, done.stderr, prefix)
			folder := strings.TrimPrefix(*record.Reason, prefix)
			t.Cleanup(func() { _ = os.RemoveAll(folder) })
			equal(t, read(t, filepath.Join(folder, "frame-cleanup", "exit")), "0\n")

			outRuns := outside
			if c.relFromLink != "" {
				outRuns = filepath.Join(outside, c.relFromLink)
			}
			outRun := filepath.Join(outRuns, record.Run)
			outEv := filepath.Join(outRun, "02-store-glanced")
			equal(t, read(t, filepath.Join(outEv, "stdout")), passReport)
			equal(t, read(t, filepath.Join(outEv, "exit")), "sentinel\n")
			equal(t, read(t, filepath.Join(outRun, "run.json")), "sentinel\n")
			equal(t, read(t, filepath.Join(outRun, "pycache", "sentinel")), "keep\n")
			equal(t, entries(t, outRun), []string{"01-store-open", "02-store-glanced", "frame-doctor", "frame-launch", "pycache", "run.json"})

			// While the link stays, every later run and management command refuses to follow it.
			later := verilex(t, root, map[string]string{"VERILEX_HOME": home}, "run", "store-open")
			equal(t, later.code, 2)
			contains(t, later.stderr, linkRefusal)
			equal(t, entries(t, outRuns), []string{record.Run})

			listed := verilex(t, root, map[string]string{"VERILEX_HOME": home}, "runs")
			equal(t, listed.code, 2)
			contains(t, listed.stderr, linkRefusal)

			cleaned := verilex(t, root, map[string]string{"VERILEX_HOME": home}, "cleanup", record.Run)
			equal(t, cleaned.code, 2)
			equal(t, read(t, filepath.Join(outRun, "run.json")), "sentinel\n")
		})
	}

	t.Run("same-inode-runs", func(t *testing.T) {
		root := product(t)
		addWord(t, root, "store-glanced", `runs=$(dirname "$(dirname "$VERILEX_EVIDENCE")")
mv "$runs" "$runs.gone"
ln -s "$runs.gone" "$runs"
echo '{"verdict": "pass", "observation": "real"}'
`)
		done := verilex(t, root, nil, "run", "--json", "store-open | store-glanced")
		equal(t, done.code, 2)
		var record runner.Record
		if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
			t.Fatal(err, done.stdout, done.stderr)
		}
		equal(t, *record.Verdict, "inconclusive")
		equal(t, verdicts(record), []string{"green", "inconclusive"})
		equal(t, record.Words[1].Reason, any("cannot scan evidence 02-store-glanced: permission denied"))
		equal(t, record.Cleanup, "done")
		equal(t, stores(t, root), []string{})
		if record.Reason != nil && strings.HasPrefix(*record.Reason, "run directory was replaced or removed; cleanup evidence in ") {
			folder := strings.TrimPrefix(*record.Reason, "run directory was replaced or removed; cleanup evidence in ")
			t.Cleanup(func() { _ = os.RemoveAll(folder) })
		}

		later := verilex(t, root, nil, "run", "store-open")
		equal(t, later.code, 2)
		contains(t, later.stderr, linkRefusal)

		// The refusal's advice clears it: with the real folder back in its place, verilex runs again.
		runs := filepath.Dir(record.Dir)
		if err := os.Remove(runs); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(runs+".gone", runs); err != nil {
			t.Fatal(err)
		}
		restored := verilex(t, root, nil, "run", "store-open")
		equal(t, restored.code, 0)
	})

	// With VERILEX_HOME unset, a link above the default state home is refused with the setting that
	// chooses another path, and setting it clears the refusal. Issue #283.
	t.Run("default-state-home", func(t *testing.T) {
		root := product(t)
		base := filepath.Dir(root)
		user, target := filepath.Join(base, "user"), filepath.Join(base, "disk")
		for _, dir := range []string{filepath.Join(user, ".local"), target} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		link := filepath.Join(user, ".local", "state")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		// verilex reads an empty VERILEX_HOME as unset.
		refused := verilex(t, root, map[string]string{"VERILEX_HOME": "", "HOME": user}, "run", "store-open")
		equal(t, refused.code, 2)
		contains(t, refused.stderr, "refused: "+link+linkRefusal)
		equal(t, entries(t, target), []string{})
		equal(t, stores(t, root), []string{})

		moved := verilex(t, root, map[string]string{"VERILEX_HOME": filepath.Join(target, "verilex"), "HOME": user}, "run", "store-open")
		equal(t, moved.code, 0)
	})

	// A linked TMPDIR is refused too when cleanup needs its fallback folder, with advice that can
	// fix TMPDIR. Issue #227.
	t.Run("linked-tmpdir", func(t *testing.T) {
		root := product(t)
		outside, target := t.TempDir(), t.TempDir()
		// The refusal names the path past any system link, such as macOS's /var.
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		// Long enough that the 300-character cause line cuts the refusal inside this path.
		long := filepath.Join(base, strings.Repeat("p", 200))
		if err := os.Mkdir(long, 0o700); err != nil {
			t.Fatal(err)
		}
		tmp := filepath.Join(long, "tmp")
		if err := os.Symlink(target, tmp); err != nil {
			t.Fatal(err)
		}
		addWord(t, root, "store-glanced", `runs=$(dirname "$(dirname "$VERILEX_EVIDENCE")")
mv "$runs" "$runs.gone"
ln -s "$OUTSIDE" "$runs"
echo '{"verdict": "pass", "observation": "real"}'
`)
		done := verilex(t, root, map[string]string{"OUTSIDE": outside, "TMPDIR": tmp}, "run", "store-open | store-glanced")
		equal(t, done.code, 2)
		contains(t, done.stderr, "could not create cleanup evidence folder under TMPDIR: "+tmp+linkRefusal)
		// The stdout line is cut, but still names the setting to change. Issue #286.
		contains(t, done.stdout, "  cause: run directory was replaced or removed; could not create cleanup evidence folder under TMPDIR: ")
		equal(t, stores(t, root), []string{})
		equal(t, entries(t, target), []string{})
		equal(t, entries(t, outside), []string{})
	})
}

// linkRefusal is how verilex names a link it refuses on the state path. Issue #188.
const linkRefusal = " is a link, and verilex does not follow links on its state path; put the real folder back in its place, or use a path without links (TMPDIR sets the cleanup fallback, VERILEX_HOME the state path)\n"

// S1: A concurrent process swapping the evidence directory or stdout while verilex is scanning
// cannot redirect reads, redactions or chmods outside the run, nor bypass a hidden secret for a
// false green. Uses the scan's chmod 000->0500 on a-closed as a deterministic swap point.
func TestConcurrentEvidenceSwapIsNotFollowed(t *testing.T) {
	// Wait until verilex's scan opens a-closed (000 -> 0500), then run swap.
	waitAndSwap := func(t *testing.T, readyFile string, swap func(evPath string)) <-chan error {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			deadline := time.Now().Add(30 * time.Second)
			var evPath string
			for time.Now().Before(deadline) {
				if data, err := os.ReadFile(readyFile); err == nil {
					evPath = strings.TrimSpace(string(data))
					if evPath != "" {
						break
					}
				}
				time.Sleep(time.Millisecond)
			}
			if evPath == "" {
				done <- os.ErrDeadlineExceeded
				return
			}
			closed := filepath.Join(evPath, "a-closed")
			for time.Now().Before(deadline) {
				info, err := os.Lstat(closed)
				if err == nil && info.Mode().Perm()&0o500 == 0o500 {
					swap(evPath)
					done <- nil
					return
				}
				time.Sleep(200 * time.Microsecond)
			}
			done <- os.ErrDeadlineExceeded
		}()
		return done
	}

	// a-closed/b-pad.txt keeps scan inside a-closed (mode 0500) for ~150ms so the swap completes
	// deterministically before scan restores a-closed or visits later entries.
	padScript := `python3 -c 'import os; open(os.path.join(os.environ["VERILEX_EVIDENCE"], "a-closed", "b-pad.txt"), "w").write(("clean line " * 100 + "\n") * 2500)'`

	t.Run("evidence-dir-mid-scan-write", func(t *testing.T) {
		root := product(t)
		unlock(t, root)
		outside := t.TempDir()
		outClosed := filepath.Join(outside, "a-closed")
		if err := os.Mkdir(outClosed, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(outClosed, 0o700) })
		outToken := "ghp_" + strings.Repeat("B", 36) + "\n"
		outStdout := `{"verdict": "pass", "observation": "outside"}` + "\n"
		write(t, filepath.Join(outClosed, "b-pad.txt"), "outside\n", 0o600)
		write(t, filepath.Join(outside, "z-secret.txt"), outToken, 0o600)
		write(t, filepath.Join(outside, "stdout"), outStdout, 0o600)
		write(t, filepath.Join(outside, "stderr"), "", 0o600)
		write(t, filepath.Join(outside, "exit"), "sentinel\n", 0o600)

		ready := filepath.Join(t.TempDir(), "ready")
		inToken := "ghp_" + strings.Repeat("A", 36)
		addWord(t, root, "store-glanced", `mkdir "$VERILEX_EVIDENCE/a-closed"
`+padScript+`
chmod 000 "$VERILEX_EVIDENCE/a-closed"
printf '%s\n' "`+inToken+`" > "$VERILEX_EVIDENCE/z-secret.txt"
printf '%s\n' "$VERILEX_EVIDENCE" > "$READY.tmp"
mv "$READY.tmp" "$READY"
echo '{"verdict": "pass", "observation": "real"}'
`)
		var movedEv string
		var zBefore string
		swapped := waitAndSwap(t, ready, func(evPath string) {
			movedEv = evPath + ".gone"
			if err := os.Rename(evPath, movedEv); err != nil {
				return
			}
			_ = os.Symlink(outside, evPath)
			if data, err := os.ReadFile(filepath.Join(movedEv, "z-secret.txt")); err == nil {
				zBefore = string(data)
			}
		})

		p := start(t, root, map[string]string{"READY": ready}, "run", "--json", "store-open | store-glanced")
		if err := <-swapped; err != nil {
			t.Fatalf("deterministic swap did not trigger: %v", err)
		}
		done := p.wait(t)

		// Prove the swap happened mid-scan, before scan reached z-secret.txt.
		equal(t, zBefore, inToken+"\n")
		equal(t, done.code, 2)
		var record runner.Record
		if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
			t.Fatal(err, done.stdout, done.stderr)
		}
		equal(t, *record.Verdict, "inconclusive")
		equal(t, verdicts(record), []string{"green", "inconclusive"})

		// Outside files and directory modes stayed untouched.
		equal(t, read(t, filepath.Join(outside, "z-secret.txt")), outToken)
		equal(t, read(t, filepath.Join(outside, "stdout")), outStdout)
		equal(t, read(t, filepath.Join(outside, "exit")), "sentinel\n")
		info, err := os.Lstat(outClosed)
		if err != nil {
			t.Fatal(err)
		}
		equal(t, info.Mode().Perm(), fs.FileMode(0o700))

		// Original moved evidence was still redacted and restored via its open handle.
		equal(t, read(t, filepath.Join(movedEv, "z-secret.txt")), "[redacted]\n")
		movedInfo, err := os.Lstat(filepath.Join(movedEv, "a-closed"))
		if err != nil {
			t.Fatal(err)
		}
		equal(t, movedInfo.Mode().Perm(), fs.FileMode(0))
	})

	t.Run("evidence-dir-mid-scan-false-green", func(t *testing.T) {
		root := product(t)
		unlock(t, root)
		write(t, filepath.Join(root, ".verilex", "config.yaml"), "project: tally\nsecret_patterns: ['^hunter2$']\n", 0o644)
		outside := t.TempDir()
		outClosed := filepath.Join(outside, "a-closed")
		if err := os.Mkdir(outClosed, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(outClosed, 0o700) })
		outStdout := `{"verdict": "pass", "observation": "outside"}` + "\n"
		write(t, filepath.Join(outClosed, "b-pad.txt"), "outside\n", 0o600)
		write(t, filepath.Join(outside, "stdout"), outStdout, 0o600)
		write(t, filepath.Join(outside, "stderr"), "", 0o600)
		write(t, filepath.Join(outside, "exit"), "sentinel\n", 0o600)

		ready := filepath.Join(t.TempDir(), "ready")
		addWord(t, root, "store-glanced", `mkdir "$VERILEX_EVIDENCE/a-closed"
`+padScript+`
chmod 000 "$VERILEX_EVIDENCE/a-closed"
printf '%s\n' "$VERILEX_EVIDENCE" > "$READY.tmp"
mv "$READY.tmp" "$READY"
echo '{"verdict": "pass", "observation": "fine", "extra": "hunter2"}'
`)
		var movedEv string
		swapped := waitAndSwap(t, ready, func(evPath string) {
			movedEv = evPath + ".gone"
			if err := os.Rename(evPath, movedEv); err != nil {
				return
			}
			_ = os.Symlink(outside, evPath)
		})

		p := start(t, root, map[string]string{"READY": ready}, "run", "--json", "store-open | store-glanced")
		if err := <-swapped; err != nil {
			t.Fatalf("deterministic swap did not trigger: %v", err)
		}
		done := p.wait(t)
		equal(t, done.code, 2)
		var record runner.Record
		if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
			t.Fatal(err, done.stdout, done.stderr)
		}
		equal(t, *record.Verdict, "inconclusive")
		equal(t, verdicts(record), []string{"green", "inconclusive"})
		equal(t, read(t, filepath.Join(outside, "stdout")), outStdout)
		info, err := os.Lstat(outClosed)
		if err != nil {
			t.Fatal(err)
		}
		equal(t, info.Mode().Perm(), fs.FileMode(0o700))
		equal(t, read(t, filepath.Join(movedEv, "stdout")), "[redacted]")
	})

	t.Run("stdout-mid-scan-false-green", func(t *testing.T) {
		root := product(t)
		unlock(t, root)
		write(t, filepath.Join(root, ".verilex", "config.yaml"), "project: tally\nsecret_patterns: ['^hunter2$']\n", 0o644)
		outside := filepath.Join(t.TempDir(), "outside-stdout")
		outStdout := `{"verdict": "pass", "observation": "outside"}` + "\n"
		write(t, outside, outStdout, 0o600)

		ready := filepath.Join(t.TempDir(), "ready")
		addWord(t, root, "store-glanced", `mkdir "$VERILEX_EVIDENCE/a-closed"
`+padScript+`
chmod 000 "$VERILEX_EVIDENCE/a-closed"
printf '%s\n' "$VERILEX_EVIDENCE" > "$READY.tmp"
mv "$READY.tmp" "$READY"
echo '{"verdict": "pass", "observation": "fine", "extra": "hunter2"}'
`)
		swapped := waitAndSwap(t, ready, func(evPath string) {
			stdoutPath := filepath.Join(evPath, "stdout")
			_ = os.Remove(stdoutPath)
			_ = os.Symlink(outside, stdoutPath)
		})

		p := start(t, root, map[string]string{"READY": ready}, "run", "--json", "store-open | store-glanced")
		if err := <-swapped; err != nil {
			t.Fatalf("deterministic swap did not trigger: %v", err)
		}
		done := p.wait(t)
		equal(t, done.code, 2)
		var record runner.Record
		if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
			t.Fatal(err, done.stdout, done.stderr)
		}
		equal(t, *record.Verdict, "inconclusive")
		equal(t, verdicts(record), []string{"green", "inconclusive"})
		equal(t, record.Words[1].Reason, any("cannot scan evidence stdout: permission denied"))
		equal(t, read(t, outside), outStdout)
	})

	// A symlink staying inside the evidence directory (which os.Root.OpenFile would follow)
	// must still be refused for verilex's own records.
	t.Run("internal-stdout-link", func(t *testing.T) {
		root := product(t)
		addWord(t, root, "store-glanced", `echo '{"verdict": "pass", "observation": "forged"}' > "$VERILEX_EVIDENCE/fake.json"
rm -f "$VERILEX_EVIDENCE/stdout"
ln -s fake.json "$VERILEX_EVIDENCE/stdout"
echo '{"verdict": "fail", "preconditions_held": true, "observation": "real"}'
`)
		done := verilex(t, root, nil, "run", "store-open | store-glanced")
		equal(t, done.code, 2)
		record := lastRun(t, root)
		equal(t, verdicts(record), []string{"green", "inconclusive"})
		equal(t, record.Words[1].Reason, any("cannot scan evidence stdout: permission denied"))
		equal(t, record.Words[1].Observation, nil)
	})
}

// Issue #159: Fallback cleanup after a replaced or removed run directory must not write Python
// bytecode through the link (S2), must still tear down the instance when no fallback folder can
// be created (S1), must name the cause and print the record on `run --claim` and `--changed`
// (V1), and must report plain-file or removed run directories accurately (S3).
func TestFallbackCleanupAfterReplacedRunDirectory(t *testing.T) {
	// Make .verilex/frame/cleanup import a local Python module so Python writes bytecode unless
	// PYTHONPYCACHEPREFIX points elsewhere or PYTHONDONTWRITEBYTECODE is set.
	addCleanupImport := func(t *testing.T, root string) {
		t.Helper()
		frameDir := filepath.Join(root, ".verilex", "frame")
		write(t, filepath.Join(frameDir, "cleanup_helper.py"), "MARKER = 1\n", 0o644)
		cleanupPath := filepath.Join(frameDir, "cleanup")
		src := read(t, cleanupPath)
		write(t, cleanupPath, strings.Replace(src, "import json\n", "import json\nimport cleanup_helper\n", 1), 0o755)
	}

	// S2: fallback cleanup must not write Python bytecode into the link target or the checkout.
	t.Run("bytecode-stays-out-of-link", func(t *testing.T) {
		root := product(t)
		addCleanupImport(t, root)
		outside := t.TempDir()
		outPycache := filepath.Join(outside, "pycache")
		if err := os.Mkdir(outPycache, 0o700); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(outPycache, "sentinel"), "keep\n", 0o600)
		addWord(t, root, "store-glanced", `run=$(dirname "$VERILEX_EVIDENCE")
mv "$run" "$run.gone"
ln -s "$OUTSIDE" "$run"
echo '{"verdict": "fail", "observation": "real", "preconditions_held": true}'
`)
		done := verilex(t, root, map[string]string{"OUTSIDE": outside}, "run", "--json", "store-open | store-glanced")
		equal(t, done.code, 2)
		var record runner.Record
		if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
			t.Fatal(err, done.stdout, done.stderr)
		}
		equal(t, record.Cleanup, "done")
		equal(t, stores(t, root), []string{})
		equal(t, entries(t, outPycache), []string{"sentinel"})
		if _, err := os.Stat(filepath.Join(root, ".verilex", "frame", "__pycache__")); !os.IsNotExist(err) {
			t.Fatalf("checkout gained __pycache__: %v", err)
		}
		const prefix = "run directory was replaced or removed; cleanup evidence in "
		contains(t, *record.Reason, prefix)
		folder := strings.TrimPrefix(*record.Reason, prefix)
		t.Cleanup(func() { _ = os.RemoveAll(folder) })
	})

	// S1: when neither runs/ nor TMPDIR can host a fallback folder, cleanup still runs and tears
	// down the instance without writing bytecode into the link or the checkout.
	t.Run("unwritable-fallback-still-tears-down", func(t *testing.T) {
		root := product(t)
		unlock(t, root)
		addCleanupImport(t, root)
		outside := t.TempDir()
		outPycache := filepath.Join(outside, "pycache")
		if err := os.Mkdir(outPycache, 0o700); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(outPycache, "sentinel"), "keep\n", 0o600)
		addWord(t, root, "store-glanced", `run=$(dirname "$VERILEX_EVIDENCE")
runs=$(dirname "$run")
mv "$run" "$run.gone"
ln -s "$OUTSIDE" "$run"
chmod 500 "$runs"
echo '{"verdict": "fail", "observation": "real", "preconditions_held": true}'
`)
		badTmp := filepath.Join(t.TempDir(), "missing", "tmp")
		done := verilex(t, root, map[string]string{"OUTSIDE": outside, "TMPDIR": badTmp}, "run", "--json", "store-open | store-glanced")
		equal(t, done.code, 2)
		var record runner.Record
		if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
			t.Fatal(err, done.stdout, done.stderr)
		}
		equal(t, *record.Verdict, "inconclusive")
		equal(t, record.Cleanup, "done")
		equal(t, stores(t, root), []string{})
		contains(t, *record.Reason, "run directory was replaced or removed; could not create cleanup evidence folder under TMPDIR:")
		contains(t, done.stderr, "run directory was replaced or removed; could not create cleanup evidence folder under TMPDIR:")
		equal(t, entries(t, outPycache), []string{"sentinel"})
		if _, err := os.Stat(filepath.Join(root, ".verilex", "frame", "__pycache__")); !os.IsNotExist(err) {
			t.Fatalf("checkout gained __pycache__: %v", err)
		}
	})

	// V1: `verilex run --claim` and `verilex run --changed` print the record and replacement cause
	// instead of aborting with `refused: permission denied`.
	t.Run("claim-run-names-cause", func(t *testing.T) {
		for _, asJSON := range []bool{false, true} {
			label := "human"
			if asJSON {
				label = "json"
			}
			t.Run(label, func(t *testing.T) {
				root := product(t)
				outside := t.TempDir()
				write(t, filepath.Join(outside, "run.json"), "sentinel\n", 0o600)
				wordRun := filepath.Join(root, ".verilex", "words", "store-open", "run")
				write(t, wordRun, `#!/bin/sh
cat >/dev/null
run=$(dirname "$VERILEX_EVIDENCE")
mv "$run" "$run.gone"
ln -s "$OUTSIDE" "$run"
echo '{"verdict": "fail", "observation": "real", "preconditions_held": true}'
`, 0o755)
				args := []string{"run", "--claim", "store-opened"}
				if asJSON {
					args = append(args, "--json")
				}
				done := verilex(t, root, map[string]string{"OUTSIDE": outside}, args...)
				equal(t, done.code, 2)
				if strings.Contains(done.stderr, "verilex: refused:") {
					t.Fatalf("claim run aborted with refused instead of printing record: %s", done.stderr)
				}
				const prefix = "run directory was replaced or removed; cleanup evidence in "
				contains(t, done.stderr, prefix)
				equal(t, stores(t, root), []string{})
				equal(t, read(t, filepath.Join(outside, "run.json")), "sentinel\n")
				if asJSON {
					var record runner.Record
					if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
						t.Fatal(err, done.stdout, done.stderr)
					}
					equal(t, *record.Verdict, "inconclusive")
					contains(t, *record.Reason, prefix)
					t.Cleanup(func() { _ = os.RemoveAll(strings.TrimPrefix(*record.Reason, prefix)) })
				} else {
					contains(t, done.stdout, "inconclusive:")
					contains(t, done.stdout, prefix)
				}
			})
		}

		t.Run("chain-with-changed", func(t *testing.T) {
			root := product(t)
			outside := t.TempDir()
			write(t, filepath.Join(outside, "run.json"), "sentinel\n", 0o600)
			addWord(t, root, "store-glanced", `run=$(dirname "$VERILEX_EVIDENCE")
mv "$run" "$run.gone"
ln -s "$OUTSIDE" "$run"
echo '{"verdict": "fail", "observation": "real", "preconditions_held": true}'
`)
			done := verilex(t, root, map[string]string{"OUTSIDE": outside}, "run", "--json", "--changed", "bin/tally", "store-open | store-glanced")
			equal(t, done.code, 2)
			if strings.Contains(done.stderr, "verilex: refused:") {
				t.Fatalf("changed run aborted with refused instead of printing record: %s", done.stderr)
			}
			var record runner.Record
			if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
				t.Fatal(err, done.stdout, done.stderr)
			}
			const prefix = "run directory was replaced or removed; cleanup evidence in "
			contains(t, *record.Reason, prefix)
			contains(t, done.stderr, prefix)
			equal(t, stores(t, root), []string{})
			equal(t, read(t, filepath.Join(outside, "run.json")), "sentinel\n")
			t.Cleanup(func() { _ = os.RemoveAll(strings.TrimPrefix(*record.Reason, prefix)) })
		})
	})

	// S3: replacing the run directory with a plain file, moving it away, or deleting it all report
	// `run directory was replaced or removed; cleanup evidence in <folder>` and tear down cleanly.
	for _, c := range []struct{ name, script string }{
		{"plain-file", `run=$(dirname "$VERILEX_EVIDENCE")
mv "$run" "$run.gone"
: > "$run"
echo '{"verdict": "fail", "observation": "real", "preconditions_held": true}'
`},
		{"moved-away", `run=$(dirname "$VERILEX_EVIDENCE")
mv "$run" "$run.gone"
echo '{"verdict": "fail", "observation": "real", "preconditions_held": true}'
`},
		{"removed", `run=$(dirname "$VERILEX_EVIDENCE")
rm -rf "$run"
echo '{"verdict": "fail", "observation": "real", "preconditions_held": true}'
`},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := product(t)
			addWord(t, root, "store-glanced", c.script)
			done := verilex(t, root, nil, "run", "--json", "store-open | store-glanced")
			equal(t, done.code, 2)
			var record runner.Record
			if err := json.Unmarshal([]byte(done.stdout), &record); err != nil {
				t.Fatal(err, done.stdout, done.stderr)
			}
			equal(t, *record.Verdict, "inconclusive")
			equal(t, record.Cleanup, "done")
			equal(t, stores(t, root), []string{})
			const prefix = "run directory was replaced or removed; cleanup evidence in "
			contains(t, *record.Reason, prefix)
			contains(t, done.stderr, prefix)
			if strings.Contains(*record.Reason, "replaced by a link") || strings.Contains(*record.Reason, "lstat ") {
				t.Fatalf("inaccurate reason: %s", *record.Reason)
			}
			folder := strings.TrimPrefix(*record.Reason, prefix)
			t.Cleanup(func() { _ = os.RemoveAll(folder) })
			equal(t, read(t, filepath.Join(folder, "frame-cleanup", "exit")), "0\n")
		})
	}
}

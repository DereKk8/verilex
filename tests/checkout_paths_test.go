package tests

import (
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/DereKk8/verilex/internal/curation"
	"github.com/DereKk8/verilex/internal/runner"
)

// admittedSkippingCheckout is a tally checkout whose three words are admitted and whose
// default chain already has a green run, so check is clean and plan skips.
func admittedSkippingCheckout(t *testing.T) string {
	t.Helper()
	root := baseline(t)
	used(t, root, chain)
	equal(t, verilex(t, root, nil, "check").stdout, "check: no drift (3 admitted)\n")
	plan := verilex(t, root, nil, "plan", chain)
	if !strings.HasPrefix(plan.stdout, "plan: skip 3, run 0\n") {
		t.Fatalf("baseline plan: %q", plan.stdout)
	}
	return root
}

// verilexIn runs the CLI with working directory dir. root is still the product: pass
// --project root when dir is not the product.
func verilexIn(t *testing.T, root, dir string, args ...string) output {
	t.Helper()
	cmd, stdout, stderr := command(root, nil, args...)
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return (&process{cmd, stdout, stderr}).wait(t)
}

func groupWritable(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(path, info.Mode().Perm()|0o020)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func stampsOf(t *testing.T, raw string) []string {
	t.Helper()
	var rec runner.Record
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		t.Fatal(err)
	}
	if len(rec.Words) != 3 {
		t.Fatalf("words: %+v", rec.Words)
	}
	stamps := make([]string, len(rec.Words))
	for i, word := range rec.Words {
		if word.Stamp == "" {
			t.Fatalf("%s has no stamp in %s", word.Word, raw)
		}
		stamps[i] = word.Word + "=" + word.Stamp
	}
	return stamps
}

// Group-write bits are not part of the commit. A checkout that differs only by those
// bits keeps the same proof-stamp digests, and check reports no drift.
func TestGroupWritableCheckoutKeepsDigestsAndSkips(t *testing.T) {
	root := admittedSkippingCheckout(t)
	beforeRun := verilex(t, root, nil, "run", "--json", chain)
	equal(t, beforeRun.code, 0)
	beforeStamps := stampsOf(t, beforeRun.stdout)
	beforePlan := verilex(t, root, nil, "plan", chain).stdout
	if !strings.HasPrefix(beforePlan, "plan: skip 3, run 0\n") {
		t.Fatalf("baseline plan: %q", beforePlan)
	}

	groupWritable(t, filepath.Join(root, ".verilex"))

	equal(t, verilex(t, root, nil, "check").stdout, "check: no drift (3 admitted)\n")
	equal(t, verilex(t, root, nil, "plan", chain).stdout, beforePlan)
	afterRun := verilex(t, root, nil, "run", "--json", chain)
	equal(t, afterRun.code, 0)
	equal(t, stampsOf(t, afterRun.stdout), beforeStamps)
}

const changedTally = "changed: 3 claim(s); 0 of 3 known chain(s) must re-run\n" +
	"item-added  A named item is in the store.\n" +
	"item-listed  A stored item shows up when a user lists the store.\n" +
	"store-opened  A new, empty store is open and ready for items.\n" +
	"  3 chain(s) still skip: `verilex plan '<chain>'` cites the run each relies on\n"

// A relative --changed path is resolved against --project, from any working directory.
func TestRelativeChangedPathResolvesAgainstProject(t *testing.T) {
	root := admittedSkippingCheckout(t)
	outside := t.TempDir()

	t.Run("index", func(t *testing.T) {
		got := verilexIn(t, root, outside, "--project", root, "index", "--changed", "bin/tally")
		equal(t, got.code, 0)
		equal(t, got.stderr, "")
		equal(t, got.stdout, changedTally)
	})
	t.Run("files", func(t *testing.T) {
		got := verilexIn(t, root, outside, "--project", root, "index", "--json", "--changed", "bin/tally")
		equal(t, got.code, 0)
		var change struct {
			Files  []string `json:"files"`
			Claims []struct {
				Claim string `json:"claim"`
			} `json:"claims"`
		}
		if err := json.Unmarshal([]byte(got.stdout), &change); err != nil {
			t.Fatal(err)
		}
		equal(t, change.Files, []string{"bin/tally"})
		names := make([]string, len(change.Claims))
		for i, claim := range change.Claims {
			names[i] = claim.Claim
		}
		equal(t, names, []string{"item-added", "item-listed", "store-opened"})
	})
	t.Run("run", func(t *testing.T) {
		got := verilexIn(t, root, outside, "--project", root, "run", "--changed", "bin/tally")
		equal(t, got.code, 0)
		equal(t, got.stderr, "")
		if !strings.HasPrefix(got.stdout, "green: 3 green, skipped: stamps match run ") {
			t.Fatalf("stdout %q", got.stdout)
		}
	})
	t.Run("plan", func(t *testing.T) {
		got := verilexIn(t, root, outside, "--project", root, "plan", "--changed", "bin/tally")
		equal(t, got.code, 0)
		equal(t, got.stderr, "")
		if !strings.HasPrefix(got.stdout, "plan: skip 3, run 0;") {
			t.Fatalf("stdout %q", got.stdout)
		}
	})
	t.Run("absolute", func(t *testing.T) {
		got := verilexIn(t, root, outside, "--project", root, "index", "--changed", filepath.Join(root, "bin", "tally"))
		equal(t, got.code, 0)
		equal(t, got.stderr, "")
		equal(t, got.stdout, changedTally)
	})
}

// Bits git does not record leave the admitted digests and the proof stamps alone when no
// execute bit changes. 0700 keeps the owner execute bit, and directory modes are ignored.
// Group or other execute bits without owner execute (0654, 0645) stay in the digest because
// root or a non-owner can execute the file, so they drift and force a live run.
func TestUntrackedPermissionBitsKeepDigestsAndSkip(t *testing.T) {
	cases := []struct {
		name  string
		path  string
		mode  os.FileMode
		drift bool
	}{
		{"file 0700", filepath.Join(".verilex", "words", "item-stored", "run"), 0o700, false},
		{"directory 0700", filepath.Join(".verilex", "words", "item-stored"), 0o700, false},
		{"group execute only", filepath.Join(".verilex", "words", "item-stored", "word.md"), 0o654, true},
		{"other execute only", filepath.Join(".verilex", "words", "item-stored", "word.md"), 0o645, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := admittedSkippingCheckout(t)
			beforeRun := verilex(t, root, nil, "run", "--json", chain)
			equal(t, beforeRun.code, 0)
			beforeStamps := stampsOf(t, beforeRun.stdout)
			beforePlan := verilex(t, root, nil, "plan", chain).stdout
			if !strings.HasPrefix(beforePlan, "plan: skip 3, run 0\n") {
				t.Fatalf("baseline plan: %q", beforePlan)
			}
			if err := os.Chmod(filepath.Join(root, c.path), c.mode); err != nil {
				t.Fatal(err)
			}
			if !c.drift {
				equal(t, verilex(t, root, nil, "check").stdout, "check: no drift (3 admitted)\n")
				equal(t, verilex(t, root, nil, "plan", chain).stdout, beforePlan)
				afterRun := verilex(t, root, nil, "run", "--json", chain)
				equal(t, afterRun.code, 0)
				equal(t, stampsOf(t, afterRun.stdout), beforeStamps)
				return
			}
			equal(t, verilex(t, root, nil, "check").stdout, "check: 1 of 3 admitted drift-suspect; they always run\n  item-stored: the word's files changed since onboarding\n")
			equal(t, verilex(t, root, nil, "plan", chain).stdout, "plan: skip 0, run 3; item-stored apple: word changed\n")
			afterRun := verilex(t, root, nil, "run", "--json", chain)
			equal(t, afterRun.code, 0)
			var rec runner.Record
			if err := json.Unmarshal([]byte(afterRun.stdout), &rec); err != nil {
				t.Fatal(err)
			}
			equal(t, rec.Skipped, false)
			equal(t, rec.Rerun, "item-stored apple: word changed")
			if stampNamed(t, stampsOf(t, afterRun.stdout), "item-stored") == stampNamed(t, beforeStamps, "item-stored") {
				t.Fatalf("item-stored stamp unchanged at %s", stampNamed(t, beforeStamps, "item-stored"))
			}
		})
	}
}

// mapRootUser skips the test unless unshare --map-root-user can run as uid 0 in a user
// namespace, as a container's root does. The Linux CI runner allows it, so a failed probe
// fails the test there instead of skipping.
func mapRootUser(t *testing.T) {
	t.Helper()
	err := exec.Command("unshare", "--map-root-user", "true").Run()
	if err == nil {
		return
	}
	if runtime.GOOS == "linux" && os.Getenv("GITHUB_ACTIONS") == "true" {
		t.Fatalf("unshare --map-root-user failed on the CI runner: %v", err)
	}
	t.Skipf("unshare --map-root-user unavailable here (%v)", err)
}

func verilexAsRoot(t *testing.T, root string, args ...string) output {
	t.Helper()
	cmd, stdout, stderr := command(root, nil, args...)
	unsharePath, err := exec.LookPath("unshare")
	if err != nil {
		t.Fatal(err)
	}
	wrapped := append([]string{"unshare", "--map-root-user", cmd.Path}, cmd.Args[1:]...)
	cmd.Path = unsharePath
	cmd.Args = wrapped
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return (&process{cmd, stdout, stderr}).wait(t)
}

// A green recorded while a file has group execute without owner execute (0654) must not be
// reused after chmod 0644 removes that execute bit: as root or a non-owner, the product
// binary was executable at 0654 and fails to execute at 0644.
func TestGroupExecuteGreenNotReusedAfterChmod0644(t *testing.T) {
	t.Run("word file", func(t *testing.T) {
		root := admittedSkippingCheckout(t)
		contract := filepath.Join(root, ".verilex", "words", "item-stored", "word.md")
		if err := os.Chmod(contract, 0o654); err != nil {
			t.Fatal(err)
		}
		admitted(t, root, "item-stored")
		used(t, root, chain)
		planAt0654 := verilex(t, root, nil, "plan", chain).stdout
		if !strings.HasPrefix(planAt0654, "plan: skip 3, run 0\n") {
			t.Fatalf("plan at 0654: %q", planAt0654)
		}

		if err := os.Chmod(contract, 0o644); err != nil {
			t.Fatal(err)
		}
		equal(t, verilex(t, root, nil, "check").stdout, "check: 1 of 3 admitted drift-suspect; they always run\n  item-stored: the word's files changed since onboarding\n")
		equal(t, verilex(t, root, nil, "plan", chain).stdout, "plan: skip 0, run 3; item-stored apple: word changed\n")
		after := verilex(t, root, nil, "run", "--json", chain)
		equal(t, after.code, 0)
		var rec runner.Record
		if err := json.Unmarshal([]byte(after.stdout), &rec); err != nil {
			t.Fatal(err)
		}
		equal(t, rec.Skipped, false)
		equal(t, rec.Rerun, "item-stored apple: word changed")
	})

	t.Run("input binary as root", func(t *testing.T) {
		mapRootUser(t)
		root := admittedSkippingCheckout(t)
		tallyBin := filepath.Join(root, "bin", "tally")
		if err := os.Chmod(tallyBin, 0o654); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(tallyBin, 0o755) })

		live := verilexAsRoot(t, root, "run", "--json", chain)
		equal(t, live.code, 0)
		var rec runner.Record
		if err := json.Unmarshal([]byte(live.stdout), &rec); err != nil {
			t.Fatal(err)
		}
		equal(t, rec.Skipped, false)
		planAt0654 := verilexAsRoot(t, root, "plan", chain).stdout
		if !strings.HasPrefix(planAt0654, "plan: skip 3, run 0\n") {
			t.Fatalf("root plan at 0654: %q", planAt0654)
		}

		if err := os.Chmod(tallyBin, 0o644); err != nil {
			t.Fatal(err)
		}
		equal(t, verilexAsRoot(t, root, "plan", chain).stdout, "plan: skip 0, run 3; store-open: input bin/tally changed\n")
		after := verilexAsRoot(t, root, "run", chain)
		equal(t, after.code, 2)
		contains(t, after.stdout, "inconclusive:")
	})
}

// Removing the owner execute bit from a file git recorded as executable changes the
// admission digest and the proof stamp. word.md starts at 0644, so the test first
// records it as executable and then returns it to 0644.
func TestRemovingOwnerExecuteInvalidatesAdmissionAndStamp(t *testing.T) {
	root := admittedSkippingCheckout(t)
	contract := filepath.Join(root, ".verilex", "words", "item-stored", "word.md")
	if err := os.Chmod(contract, 0o755); err != nil {
		t.Fatal(err)
	}
	admitted(t, root, "item-stored")
	equal(t, verilex(t, root, nil, "check").stdout, "check: no drift (3 admitted)\n")

	live := verilex(t, root, nil, "run", "--json", chain)
	equal(t, live.code, 0)
	var rec runner.Record
	if err := json.Unmarshal([]byte(live.stdout), &rec); err != nil {
		t.Fatal(err)
	}
	equal(t, rec.Skipped, false)
	equal(t, rec.Rerun, "item-stored apple: word changed")

	skipped := verilex(t, root, nil, "plan", chain)
	if !strings.HasPrefix(skipped.stdout, "plan: skip 3, run 0\n") {
		t.Fatalf("plan after recording the executable contract: %q", skipped.stdout)
	}
	beforeRun := verilex(t, root, nil, "run", "--json", chain)
	equal(t, beforeRun.code, 0)
	before := stampNamed(t, stampsOf(t, beforeRun.stdout), "item-stored")

	if err := os.Chmod(contract, 0o644); err != nil {
		t.Fatal(err)
	}
	equal(t, verilex(t, root, nil, "check").stdout, "check: 1 of 3 admitted drift-suspect; they always run\n  item-stored: the word's files changed since onboarding\n")
	removed := verilex(t, root, nil, "run", "--json", chain)
	equal(t, removed.code, 0)
	if err := json.Unmarshal([]byte(removed.stdout), &rec); err != nil {
		t.Fatal(err)
	}
	equal(t, rec.Skipped, false)
	after := stampNamed(t, stampsOf(t, removed.stdout), "item-stored")
	if after == before {
		t.Fatalf("item-stored stamp still %s", before)
	}
}

// This is the last main build before Git-mode normalization. Build the actual old
// CLI so the regression tests read records the old onboarding flow really wrote.
func legacyPermissionBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	archive := filepath.Join(dir, "source.tar")
	build := exec.Command("go", "build", "-C", dir, "-o", filepath.Join(dir, "verilex"), "./cmd/verilex")
	// Strip GOFLAGS so scripts/ci's -cover flag does not instrument the old commit with a mismatched covmeta.
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GOFLAGS=") {
			build.Env = append(build.Env, entry)
		}
	}
	for _, cmd := range []*exec.Cmd{
		exec.Command("git", "-C", "..", "archive", "--format=tar", "--output="+archive, "70424d426ec0"),
		exec.Command("tar", "-xf", archive, "-C", dir),
		build,
	} {
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", cmd.Args, err, out)
		}
	}
	return filepath.Join(dir, "verilex")
}

func verilexBinary(t *testing.T, bin, root string, args ...string) output {
	t.Helper()
	cmd, stdout, stderr := command(root, nil, args...)
	cmd.Path, cmd.Args[0] = bin, bin
	filtered := make([]string, 0, len(cmd.Env))
	for _, entry := range cmd.Env {
		if !strings.HasPrefix(entry, "GOCOVERDIR=") {
			filtered = append(filtered, entry)
		}
	}
	cmd.Env = filtered
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return (&process{cmd, stdout, stderr}).wait(t)
}

func TestLegacyGroupWritableAdmissionSurvivesUpgrade(t *testing.T) {
	old := legacyPermissionBinary(t)
	root := product(t)
	groupWritable(t, filepath.Join(root, ".verilex"))
	for range 2 {
		got := verilexBinary(t, old, root, "run", chain)
		equal(t, got.code, 0)
		contains(t, got.stdout, "green: 3 green")
	}
	for _, word := range []string{"store-open", "item-stored", "item-listed"} {
		got := verilexBinary(t, old, root, "onboard", word)
		equal(t, got.code, 0)
		contains(t, got.stdout, "onboarded")
	}
	equal(t, verilexBinary(t, old, root, "check").stdout, "check: no drift (3 admitted)\n")

	t.Run("unchanged", func(t *testing.T) {
		equal(t, verilex(t, root, nil, "check").stdout, "check: no drift (3 admitted)\n")
		contains(t, verilex(t, root, nil, "index").stdout, "index tally: 3 active claim(s)")
		used(t, root, chain)
		contains(t, verilex(t, root, nil, "plan", chain).stdout, "plan: skip 3, run 0\n")
	})

	for _, c := range []struct {
		name, path, reason string
		mode               bool
	}{
		{"word byte", ".verilex/words/item-stored/word.md", "item-stored: the word's files changed since onboarding", false},
		{"word mode", ".verilex/words/item-stored/word.md", "item-stored: the word's files changed since onboarding", true},
		{"frame byte", ".verilex/frame/launch", "the frame changed since onboarding", false},
		{"frame file mode", ".verilex/frame/refresh", "the frame changed since onboarding", true},
		{"frame dir mode", ".verilex/frame", "the frame changed since onboarding", true},
		{"shared byte", ".verilex/words/tally_word.py", "the shared word files changed since onboarding", false},
		{"shared mode", ".verilex/words/tally_word.py", "the shared word files changed since onboarding", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(root, c.path)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if c.mode {
				bit := os.FileMode(0o100)
				if info.IsDir() {
					bit = 0o020
				}
				if err := os.Chmod(path, info.Mode().Perm()^bit); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Chmod(path, info.Mode().Perm()); err != nil {
						t.Fatal(err)
					}
				})
			} else {
				before := read(t, path)
				write(t, path, before+"\n# changed after onboarding\n", info.Mode().Perm())
				t.Cleanup(func() { write(t, path, before, info.Mode().Perm()) })
			}
			contains(t, verilex(t, root, nil, "check").stdout, c.reason)
			contains(t, verilex(t, root, nil, "plan", chain).stdout, "plan: skip 0, run 3;")
		})
	}
	equal(t, verilex(t, root, nil, "check").stdout, "check: no drift (3 admitted)\n")

	t.Run("claimless admission", func(t *testing.T) {
		cRoot := product(t)
		addWord(t, cRoot, "store-glanced", `echo '{"verdict": "pass", "observation": "fine"}'`+"\n")
		groupWritable(t, filepath.Join(cRoot, ".verilex"))
		for range 2 {
			got := verilexBinary(t, old, cRoot, "run", "store-open | store-glanced")
			equal(t, got.code, 0)
			contains(t, got.stdout, "green: 2 green")
		}
		prop := verilexBinary(t, old, cRoot, "propose", "store-glanced")
		equal(t, prop.code, 0)
		packetPath := regexp.MustCompile(`packet: (\S+)`).FindStringSubmatch(prop.stdout)[1]
		var packet curation.Packet
		if err := json.Unmarshal([]byte(read(t, packetPath)), &packet); err != nil {
			t.Fatal(err)
		}
		file := verdict(t, cRoot, `{"word": "store-glanced", "packet": "`+packet.ID+`", "verdict": "admit", "curator": "m"}`)
		got := verilexBinary(t, old, cRoot, "admit", "store-glanced", "--verdict", file)
		equal(t, got.code, 0)
		equal(t, verilexBinary(t, old, cRoot, "check").stdout, "check: no drift (1 admitted)\n")

		equal(t, verilex(t, cRoot, nil, "check").stdout, "check: no drift (1 admitted)\n")

		wordFile := filepath.Join(cRoot, ".verilex", "words", "store-glanced", "word.md")
		info, err := os.Stat(wordFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(wordFile, info.Mode().Perm()^0o100); err != nil {
			t.Fatal(err)
		}
		contains(t, verilex(t, cRoot, nil, "check").stdout, "store-glanced: the word's files changed since admission")
		if err := os.Chmod(wordFile, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
		equal(t, verilex(t, cRoot, nil, "check").stdout, "check: no drift (1 admitted)\n")
	})
}

func stampNamed(t *testing.T, stamps []string, name string) string {
	t.Helper()
	prefix := name + "="
	for _, stamp := range stamps {
		if strings.HasPrefix(stamp, prefix) {
			return stamp
		}
	}
	t.Fatalf("no stamp for %s in %v", name, stamps)
	return ""
}

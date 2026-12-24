package tests

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/DereKk8/verilex/internal/curation"
	"github.com/DereKk8/verilex/internal/dictionary"
	"github.com/DereKk8/verilex/internal/fingerprint"
	"github.com/DereKk8/verilex/internal/grouping"
	"github.com/DereKk8/verilex/internal/lifecycle"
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
	// A path given from a repository root above the project, as git diff prints it, hits nothing.
	// The verdict names the path and the root relative paths are read from. Issue #165.
	t.Run("repository-root path", func(t *testing.T) {
		repoPath := filepath.Join(filepath.Base(root), "bin", "tally")
		project, err := filepath.EvalSymlinks(root)
		if err != nil {
			t.Fatal(err)
		}
		notice := "no claim covers this change (" + repoPath + " maps to nothing; relative --changed paths are read from the project root " + project + "); fall back to the product verify skill"
		got := verilexIn(t, root, filepath.Dir(root), "--project", root, "run", "--changed", repoPath)
		equal(t, got.code, 2)
		contains(t, got.stdout, "inconclusive: "+notice+"\n")
		got = verilexIn(t, root, filepath.Dir(root), "--project", root, "plan", "--changed", repoPath)
		equal(t, got.code, 2)
		equal(t, got.stdout, "plan: inconclusive: "+notice+"\n")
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
// root or a non-owner can execute the file, so they drift and force a live run. So do a file's
// set-user-ID, set-group-ID and sticky bits: Git never sets them, and a set-user-ID binary runs
// as another user.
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
		{"set-user-ID", filepath.Join(".verilex", "words", "item-stored", "run"), 0o755 | os.ModeSetuid, true},
		{"set-group-ID", filepath.Join(".verilex", "words", "item-stored", "run"), 0o755 | os.ModeSetgid, true},
		{"sticky", filepath.Join(".verilex", "words", "item-stored", "word.md"), 0o644 | os.ModeSticky, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.mode&os.ModeSticky != 0 && runtime.GOOS != "linux" {
				t.Skip("only Linux lets a user other than root set the sticky bit on a file")
			}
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
			if info, err := os.Stat(filepath.Join(root, c.path)); err != nil || info.Mode()&^os.ModeDir != c.mode {
				t.Fatalf("%s is not at %v: %v %v", c.path, c.mode, info.Mode(), err)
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

// failSyscall builds tests/testdata/failsyscall into base, once per base.
func failSyscall(t *testing.T, base string) {
	t.Helper()
	out := filepath.Join(base, "failsyscall")
	if _, err := os.Stat(out); err == nil {
		return
	}
	build := exec.Command("go", "build", "-o", out, "./testdata/failsyscall")
	build.Env = append(os.Environ(), "HOME="+realHome)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the seccomp wrapper: %v\n%s", err, output)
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

type nsIdentity struct {
	name     string
	uid, gid int
	// effectiveOnly sets only the effective user and group, so the real identity stays root, as
	// under a set-user-ID wrapper.
	effectiveOnly bool
	// capability gives the identity this inherited and ambient capability, such as dac_override,
	// as a launcher or container may. CAP_DAC_OVERRIDE executes a file with any execute bit set.
	capability string
	// failCall runs verilex under tests/testdata/failsyscall, which fails this system call with
	// ENOSYS, as Linux before 5.8 does for faccessat2 or a launcher's seccomp filter does.
	failCall string
}

// runAsIdentity runs the copied verilex binary inside a subordinate user namespace as id.
// Hosts without unshare/setpriv skip the CLI test here and rely on the simulated-identity
// matrix in internal/fingerprint/fingerprint_test.go.
func runAsIdentity(t *testing.T, base string, id nsIdentity, args ...string) output {
	t.Helper()
	bin := []string{filepath.Join(base, "verilex")}
	if id.failCall != "" {
		bin = append([]string{filepath.Join(base, "failsyscall"), id.failCall}, bin...)
	}
	nsArgs := []string{"--map-auto", "--map-root-user"}
	switch {
	case id.uid == 0 && id.gid == 0:
		nsArgs = append(nsArgs, bin...)
	case id.effectiveOnly:
		nsArgs = append(nsArgs, "setpriv",
			fmt.Sprintf("--euid=%d", id.uid),
			fmt.Sprintf("--egid=%d", id.gid),
			fmt.Sprintf("--groups=%d", id.gid),
			"--")
		nsArgs = append(nsArgs, bin...)
	default:
		nsArgs = append(nsArgs, "setpriv",
			fmt.Sprintf("--reuid=%d", id.uid),
			fmt.Sprintf("--regid=%d", id.gid),
			fmt.Sprintf("--groups=%d", id.gid))
		if id.capability != "" {
			nsArgs = append(nsArgs, "--inh-caps=+"+id.capability, "--ambient-caps=+"+id.capability)
		}
		nsArgs = append(nsArgs, "--")
		nsArgs = append(nsArgs, bin...)
	}
	nsArgs = append(nsArgs, args...)
	cmd := exec.Command("unshare", nsArgs...)
	cmd.Dir = filepath.Join(base, "tally")
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "TALLY_") &&
			!strings.HasPrefix(value, "VERILEX_") &&
			!strings.HasPrefix(value, "XDG_CONFIG_HOME=") &&
			!strings.HasPrefix(value, "GOCOVERDIR=") &&
			!strings.HasPrefix(value, "HOME=") &&
			!strings.HasPrefix(value, "TMPDIR=") &&
			!strings.HasPrefix(value, "PYTHONPYCACHEPREFIX=") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	cmd.Env = append(cmd.Env,
		"VERILEX_HOME="+filepath.Join(base, "state"),
		"TALLY_STORES="+filepath.Join(base, "stores"),
		"XDG_CONFIG_HOME="+filepath.Join(base, "config"),
		"HOME=/nonexistent",
		"TMPDIR="+filepath.Join(base, "tmp"),
		"PYTHONPYCACHEPREFIX="+filepath.Join(base, "tmp", "pycache"),
	)
	stdout, stderr := &strings.Builder{}, &strings.Builder{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return (&process{cmd, stdout, stderr}).wait(t)
}

func nsExec(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("unshare", append([]string{"--map-auto", "--map-root-user"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("unshare %v: %v\n%s", args, err, out)
	}
}

// Covers owner, root, group member, and other across execute-bit add/remove transitions
// (u+x, g+x, o+x) on a real shared checkout. Whenever the running identity cannot execute
// bin/tally after a mode change (or under another identity's pass), plan must force a live
// run and run must end inconclusive instead of reusing a green.
func TestExecuteBitChangesAcrossIdentitiesNeverReuseGreen(t *testing.T) {
	otherUser(t)
	if _, err := exec.LookPath("setpriv"); err != nil {
		if runtime.GOOS == "linux" && os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatalf("setpriv missing on Linux CI: %v", err)
		}
		t.Skipf("setpriv unavailable (%v); simulated identities are tested in internal/fingerprint", err)
	}

	// Place the namespace workspace directly under /tmp so non-owner subordinate uids can
	// traverse it even when TMPDIR sits inside a 0700 home directory.
	base, err := os.MkdirTemp("/tmp", "verilex-s1-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command("unshare", "--map-auto", "--map-root-user", "rm", "-rf", base).Run()
		_ = os.RemoveAll(base)
	})

	root := filepath.Join(base, "tally")
	err = filepath.WalkDir("fixtures/tally", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel("fixtures/tally", path)
		if err != nil {
			return err
		}
		dest := filepath.Join(root, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(dest, info.Mode().Perm()|0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return writeNoFork(dest, data, info.Mode().Perm())
	})
	if err != nil {
		t.Fatal(err)
	}
	binBytes, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeNoFork(filepath.Join(base, "verilex"), binBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"state", "stores", "config", "tmp", filepath.Join("tmp", "pycache")} {
		if err := os.MkdirAll(filepath.Join(base, sub), 0o777); err != nil {
			t.Fatal(err)
		}
	}

	owner := nsIdentity{name: "owner", uid: 1001, gid: 1500}
	rootID := nsIdentity{name: "root"}
	group := nsIdentity{name: "group", uid: 1002, gid: 1500}
	other := nsIdentity{name: "other", uid: 1003, gid: 1600}

	nsExec(t, "chown", "-R", "1001:1500", root,
		filepath.Join(base, "state"), filepath.Join(base, "stores"),
		filepath.Join(base, "config"), filepath.Join(base, "tmp"))
	nsExec(t, "chmod", "-R", "g+rwX,o+rX", root)
	openShared := func() {
		nsExec(t, "chmod", "-R", "a+rwX",
			filepath.Join(base, "state"), filepath.Join(base, "stores"),
			filepath.Join(base, "config"), filepath.Join(base, "tmp"))
	}
	openShared()

	// Onboard all three words once as owner so every identity tests an admitted checkout.
	for range 2 {
		got := runAsIdentity(t, base, owner, "run", chain)
		equal(t, got.code, 0)
		contains(t, got.stdout, "green: 3 green")
	}
	for _, w := range []string{"store-open", "item-stored", "item-listed"} {
		got := runAsIdentity(t, base, owner, "onboard", w)
		equal(t, got.code, 0)
		contains(t, got.stdout, "onboarded")
	}
	nsExec(t, "chmod", "0664", filepath.Join(root, ".verilex", "grouping.yaml"))
	openShared()

	tallyBin := filepath.Join(root, "bin", "tally")
	setMode := func(path string, mode os.FileMode) {
		nsExec(t, "chmod", fmt.Sprintf("%04o", mode), path)
	}

	// Transition matrix: every identity x remove/add of u+x, g+x, o+x.
	cases := []struct {
		name      string
		id        nsIdentity
		start     os.FileMode
		after     os.FileMode
		wantSkip  bool // after transition, identity can still execute and stamp is unchanged
		wantRunOK bool // after transition, a live run succeeds (false => inconclusive exit 2)
	}{
		// Owner (1001:1500): executes iff u+x is set.
		{"owner remove u+x", owner, 0o775, 0o675, false, false},
		{"owner add u+x", owner, 0o675, 0o775, false, true},
		{"owner remove g+x", owner, 0o775, 0o765, true, true},
		{"owner add g+x", owner, 0o765, 0o775, true, true},
		{"owner remove o+x", owner, 0o775, 0o774, true, true},
		{"owner add o+x", owner, 0o774, 0o775, true, true},

		// Root (0:0): executes iff any execute bit (u+x, g+x, o+x) is set.
		{"root remove u+x", rootID, 0o744, 0o644, false, false},
		{"root add u+x", rootID, 0o644, 0o744, false, true},
		{"root remove g+x", rootID, 0o654, 0o644, false, false},
		{"root add g+x", rootID, 0o644, 0o654, false, true},
		{"root remove o+x", rootID, 0o645, 0o644, false, false},
		{"root add o+x", rootID, 0o644, 0o645, false, true},

		// Group member (1002:1500): executes iff g+x is set (S1).
		{"group remove g+x (0775->0765)", group, 0o775, 0o765, false, false},
		{"group remove g+x (0775->0744)", group, 0o775, 0o744, false, false},
		{"group add g+x", group, 0o765, 0o775, false, true},
		{"group remove u+x", group, 0o775, 0o675, false, true},
		{"group add u+x", group, 0o675, 0o775, false, true},
		{"group remove o+x", group, 0o775, 0o774, true, true},
		{"group add o+x", group, 0o774, 0o775, true, true},

		// Other (1003:1600): executes iff o+x is set.
		{"other remove o+x (0775->0774)", other, 0o775, 0o774, false, false},
		{"other remove o+x (0755->0754)", other, 0o755, 0o754, false, false},
		{"other add o+x", other, 0o774, 0o775, false, true},
		{"other remove u+x", other, 0o775, 0o675, false, true},
		{"other add u+x", other, 0o675, 0o775, false, true},
		{"other remove g+x", other, 0o775, 0o765, true, true},
		{"other add g+x", other, 0o765, 0o775, true, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Clear ledger before each case so only this case's starting run is on record.
			nsExec(t, "rm", "-rf", filepath.Join(base, "state", "tally", "ledger"))
			setMode(tallyBin, c.start)
			openShared()

			startRun := runAsIdentity(t, base, c.id, "run", chain)
			openShared()
			if !c.wantRunOK {
				// Starting state must be runnable and green before we remove the execute bit.
				equal(t, startRun.code, 0)
				contains(t, startRun.stdout, "green: 3 green")
				if !strings.HasPrefix(runAsIdentity(t, base, c.id, "plan", chain).stdout, "plan: skip 3, run 0\n") {
					t.Fatalf("expected baseline skip at %04o for %s", c.start, c.id.name)
				}
			}

			setMode(tallyBin, c.after)
			planOut := runAsIdentity(t, base, c.id, "plan", chain).stdout
			runOut := runAsIdentity(t, base, c.id, "run", chain)
			openShared()

			if !c.wantRunOK {
				equal(t, planOut, "plan: skip 0, run 3; store-open: input bin/tally changed\n")
				equal(t, runOut.code, 2)
				contains(t, runOut.stdout, "inconclusive:")
				return
			}
			if c.wantSkip {
				if !strings.HasPrefix(planOut, "plan: skip 3, run 0\n") {
					t.Fatalf("expected skip at %04o for %s, got %q", c.after, c.id.name, planOut)
				}
				equal(t, runOut.code, 0)
				contains(t, runOut.stdout, "green: 3 green, skipped:")
				return
			}
			// Not skipped, and executable at after mode: must run live and succeed.
			if strings.HasPrefix(planOut, "plan: skip 3, run 0\n") {
				t.Fatalf("expected live plan after %04o -> %04o for %s, got %q", c.start, c.after, c.id.name, planOut)
			}
			equal(t, runOut.code, 0)
			contains(t, runOut.stdout, "green: 3 green;")
		})
	}

	// Cross-identity shared ledger: a pass recorded by an identity that can execute bin/tally
	// must never be reused by an identity that cannot execute it.
	t.Run("cross identity no shared false green", func(t *testing.T) {
		nsExec(t, "rm", "-rf", filepath.Join(base, "state", "tally", "ledger"))
		setMode(tallyBin, 0o744)
		openShared()
		got := runAsIdentity(t, base, owner, "run", chain)
		equal(t, got.code, 0)
		contains(t, got.stdout, "green: 3 green")
		openShared()

		for _, reader := range []nsIdentity{group, other} {
			equal(t, runAsIdentity(t, base, reader, "plan", chain).stdout,
				"plan: skip 0, run 3; store-open: input bin/tally changed\n")
			r := runAsIdentity(t, base, reader, "run", chain)
			equal(t, r.code, 2)
			contains(t, r.stdout, "inconclusive:")
		}

		nsExec(t, "rm", "-rf", filepath.Join(base, "state", "tally", "ledger"))
		setMode(tallyBin, 0o754)
		openShared()
		got = runAsIdentity(t, base, group, "run", chain)
		equal(t, got.code, 0)
		contains(t, got.stdout, "green: 3 green")
		openShared()

		equal(t, runAsIdentity(t, base, other, "plan", chain).stdout,
			"plan: skip 0, run 3; store-open: input bin/tally changed\n")
		r := runAsIdentity(t, base, other, "run", chain)
		equal(t, r.code, 2)
		contains(t, r.stdout, "inconclusive:")
	})

	// A process whose real user is root and whose effective user is the group member execs
	// bin/tally as the group member. A green root recorded at 0765, where root can execute and
	// the group member cannot, must not be reused; at 0775 both can, so it is. Issue #166.
	t.Run("effective user other than the real user", func(t *testing.T) {
		effective := nsIdentity{name: "effective group member", uid: 1002, gid: 1500, effectiveOnly: true}
		for _, c := range []struct {
			mode os.FileMode
			plan string
		}{
			{0o765, "plan: skip 0, run 3; store-open: input bin/tally changed\n"},
			{0o775, "plan: skip 3, run 0\n"},
		} {
			nsExec(t, "rm", "-rf", filepath.Join(base, "state", "tally", "ledger"))
			setMode(tallyBin, c.mode)
			openShared()
			got := runAsIdentity(t, base, rootID, "run", chain)
			equal(t, got.code, 0)
			contains(t, got.stdout, "green: 3 green")
			openShared()
			plan := runAsIdentity(t, base, effective, "plan", chain).stdout
			if !strings.HasPrefix(plan, c.plan) {
				t.Fatalf("at %04o the effective group member plans %q, want %q", c.mode, plan, c.plan)
			}
			if c.mode == 0o765 {
				run := runAsIdentity(t, base, effective, "run", chain)
				equal(t, run.code, 2)
				contains(t, run.stdout, "inconclusive:")
			}
			openShared()
		}
	})

	// access(2) drops capabilities for a caller that is not root, so a green recorded with an
	// ambient CAP_DAC_OVERRIDE must not be reused by the same user without it. bin/tally is root's
	// at 0744: the owner identity can execute it only with the capability. Issue #172.
	t.Run("capability lost by the same user", func(t *testing.T) {
		capable := nsIdentity{name: "owner with CAP_DAC_OVERRIDE", uid: 1001, gid: 1500, capability: "dac_override"}
		nsExec(t, "rm", "-rf", filepath.Join(base, "state", "tally", "ledger"))
		nsExec(t, "chown", "0:0", tallyBin)
		t.Cleanup(func() { nsExec(t, "chown", "1001:1500", tallyBin) })
		setMode(tallyBin, 0o744)
		openShared()
		got := runAsIdentity(t, base, capable, "run", chain)
		equal(t, got.code, 0)
		contains(t, got.stdout, "green: 3 green")
		openShared()
		if plan := runAsIdentity(t, base, capable, "plan", chain).stdout; !strings.HasPrefix(plan, "plan: skip 3, run 0\n") {
			t.Fatalf("the capable owner does not reuse its own green: %q", plan)
		}
		equal(t, runAsIdentity(t, base, owner, "plan", chain).stdout,
			"plan: skip 0, run 3; store-open: input bin/tally changed\n")
		run := runAsIdentity(t, base, owner, "run", chain)
		equal(t, run.code, 2)
		contains(t, run.stdout, "inconclusive:")
		openShared()
	})

	// Without faccessat2, access(2) is the only check, and it drops capabilities for a caller
	// that is not root. So a capable call must refuse rather than record a green that the same
	// user without the capability would reuse. Issue #184 (S1).
	t.Run("capability lost without faccessat2", func(t *testing.T) {
		failSyscall(t, base)
		capable := nsIdentity{name: "owner with CAP_DAC_OVERRIDE, no faccessat2", uid: 1001, gid: 1500, capability: "dac_override", failCall: "faccessat2"}
		plain := nsIdentity{name: "owner, no faccessat2", uid: 1001, gid: 1500, failCall: "faccessat2"}
		nsExec(t, "rm", "-rf", filepath.Join(base, "state", "tally", "ledger"))
		nsExec(t, "chown", "0:0", tallyBin)
		t.Cleanup(func() { nsExec(t, "chown", "1001:1500", tallyBin) })
		setMode(tallyBin, 0o744)
		openShared()

		refused := runAsIdentity(t, base, capable, "run", chain)
		equal(t, refused.code, 2)
		contains(t, refused.stderr, "faccessat2 is unavailable")
		openShared()
		equal(t, runAsIdentity(t, base, plain, "plan", chain).stdout,
			"plan: skip 0, run 3; store-open: no green result on record\n")
		run := runAsIdentity(t, base, plain, "run", chain)
		equal(t, run.code, 2)
		contains(t, run.stdout, "inconclusive:")
		openShared()

		// A capability that cannot change exec access, such as CAP_NET_BIND_SERVICE, leaves
		// access(2) exact, so verilex still answers. Issue #192 (D2).
		setMode(tallyBin, 0o755)
		bind := nsIdentity{name: "owner with CAP_NET_BIND_SERVICE, no faccessat2", uid: 1001, gid: 1500, capability: "net_bind_service", failCall: "faccessat2"}
		got := runAsIdentity(t, base, bind, "run", chain)
		if strings.Contains(got.stderr, "refused") {
			t.Fatalf("the owner with CAP_NET_BIND_SERVICE is refused: %s", got.stderr)
		}
		equal(t, got.code, 0)
		contains(t, got.stdout, "green: 3 green")
		openShared()
		if plan := runAsIdentity(t, base, bind, "plan", chain).stdout; !strings.HasPrefix(plan, "plan: skip 3, run 0\n") {
			t.Fatalf("the owner with CAP_NET_BIND_SERVICE does not reuse its own green: %q", plan)
		}
	})

	// A root launcher's seccomp filter may refuse statfs without setting no_new_privs, so verilex
	// cannot tell whether exec applies a set-ID bit: the checkout may have become nosuid since a
	// green, with owner, group, mode and bytes unchanged. So a set-ID input has no stamp while the
	// check fails, and its chain runs live every time, before and after a chgrp. Zero-trust
	// checks of #189 (D1) and #192 (S1).
	t.Run("set-group-ID input without statfs", func(t *testing.T) {
		failSyscall(t, base)
		blind := nsIdentity{name: "root, no statfs", failCall: "statfs"}
		nsExec(t, "rm", "-rf", filepath.Join(base, "state", "tally", "ledger"))
		nsExec(t, "chown", "0:1500", tallyBin)
		t.Cleanup(func() { nsExec(t, "chown", "1001:1500", tallyBin); setMode(tallyBin, 0o775) })
		nsExec(t, "chmod", "2755", tallyBin)
		openShared()
		live := "plan: skip 0, run 3; store-open: input bin/tally: cannot tell whether exec applies the set-ID bits of " + tallyBin + "\n"
		for range 2 {
			got := runAsIdentity(t, base, blind, "run", chain)
			equal(t, got.code, 0)
			contains(t, got.stdout, "green: 3 green;")
			openShared()
			equal(t, runAsIdentity(t, base, blind, "plan", chain).stdout, live)
		}
		nsExec(t, "chown", "0:1600", tallyBin)
		nsExec(t, "chmod", "2755", tallyBin)
		equal(t, runAsIdentity(t, base, blind, "plan", chain).stdout, live)
	})

	// Shared binding (frame/refresh): removing group execute changes the group member's frame stamp.
	t.Run("group remove g+x on frame script", func(t *testing.T) {
		nsExec(t, "rm", "-rf", filepath.Join(base, "state", "tally", "ledger"))
		setMode(tallyBin, 0o775)
		refresh := filepath.Join(root, ".verilex", "frame", "refresh")
		setMode(refresh, 0o775)
		openShared()

		got := runAsIdentity(t, base, group, "run", chain)
		equal(t, got.code, 0)
		contains(t, got.stdout, "green: 3 green")
		openShared()

		setMode(refresh, 0o765)
		t.Cleanup(func() { setMode(refresh, 0o775) })
		equal(t, runAsIdentity(t, base, group, "plan", chain).stdout,
			"plan: skip 0, run 3; store-open: frame changed\n")
	})
}

// A set-group-ID file runs as its group, so moving it to another group with its mode restored
// must not reuse a green recorded before the move: the word now runs as another identity.
// Issue #172 (S4).
func TestSetIDFileThatChangesGroupNeverReusesGreen(t *testing.T) {
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	other := slices.IndexFunc(groups, func(g int) bool { return g != os.Getegid() })
	if other < 0 {
		if runtime.GOOS == "linux" && os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatalf("the CI user is in no second group: %v", groups)
		}
		t.Skipf("the test user is in no second group (%v)", groups)
	}
	// 2745 has no group execute: Linux then ignores the set-group-ID bit, macOS applies it, so the
	// stamp records the group either way. Issue #192 (S3).
	for _, perm := range []os.FileMode{0o755, 0o745} {
		t.Run(fmt.Sprintf("%04o", perm|0o2000), func(t *testing.T) {
			root := admittedSkippingCheckout(t)
			run := filepath.Join(root, ".verilex", "words", "item-stored", "run")
			if dictionary.SetIDExec(run) != "honoured" {
				if os.Getenv("GITHUB_ACTIONS") == "true" {
					t.Fatalf("set-ID bits are ignored for %s on the CI runner", run)
				}
				t.Skipf("set-ID bits are ignored for %s here (no_new_privs or a nosuid mount)", run)
			}
			setgid := perm | os.ModeSetgid
			if err := os.Chmod(run, setgid); err != nil {
				t.Fatal(err)
			}
			admitted(t, root, "item-stored")
			used(t, root, chain)
			if plan := verilex(t, root, nil, "plan", chain).stdout; !strings.HasPrefix(plan, "plan: skip 3, run 0\n") {
				t.Fatalf("plan before the group change: %q", plan)
			}

			if err := os.Chown(run, -1, groups[other]); err != nil {
				t.Fatal(err)
			}
			// chown clears the set-group-ID bit; an ownership repair restores the mode.
			if err := os.Chmod(run, setgid); err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(run); err != nil || info.Mode() != setgid {
				t.Fatalf("%s is not at %v after the group change: %v %v", run, setgid, info.Mode(), err)
			}
			equal(t, verilex(t, root, nil, "check").stdout, "check: no drift (3 admitted)\n")
			equal(t, verilex(t, root, nil, "plan", chain).stdout, "plan: skip 0, run 3; item-stored apple: word changed\n")
		})
	}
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

// The full-mode records below are the ones verilex 70424d4, the last build before Git-mode
// normalization, wrote: every word file, frame file and shared word file, and every directory of
// the frame and the shared word files, hashed with its full permission. The test computes them
// on its own, so it needs neither git history nor an older build.

// fullModeWordDigest is a word's digest as verilex 70424d4 stored it.
func fullModeWordDigest(t *testing.T, w dictionary.Word) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(w.Path, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "__pycache__" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(w.Path, path)
		if err != nil || rel == "admission.json" || rel == "admission.json.tmp" {
			return err
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s\x00%o\x00%d\x00", filepath.ToSlash(rel), info.Mode().Perm(), len(data))
		h.Write(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// fullModeBinding is a project's binding digests as verilex 70424d4 stored them, by part.
func fullModeBinding(t *testing.T, p dictionary.Project) map[string]string {
	t.Helper()
	parts, err := fingerprint.Binding(p)
	if err != nil {
		t.Fatal(err)
	}
	file := func(path string, info fs.FileInfo) string {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(fmt.Sprintf("file %o\n%s", info.Mode().Perm(), data)))
		return hex.EncodeToString(sum[:])
	}
	binding := map[string]string{}
	for _, part := range parts {
		lines := make([]string, len(part.Names))
		for i, name := range part.Names {
			root := filepath.Join(part.Dir, name)
			info, err := os.Stat(root)
			if err != nil {
				t.Fatal(err)
			}
			if !info.IsDir() {
				lines[i] = name + "=" + file(root, info)
				continue
			}
			var tree strings.Builder
			err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				rel, err := filepath.Rel(root, path)
				if err != nil {
					return err
				}
				info, err := os.Stat(path)
				if err != nil {
					return err
				}
				if info.IsDir() {
					if d.Name() == "__pycache__" {
						return filepath.SkipDir
					}
					fmt.Fprintf(&tree, "%q dir %o\n", rel, info.Mode().Perm())
					return nil
				}
				fmt.Fprintf(&tree, "%q %s\n", rel, file(path, info))
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			lines[i] = name + "=" + fingerprint.Of(tree.String())
		}
		binding[part.Name] = fingerprint.Of(strings.Join(lines, "\n"))
	}
	return binding
}

// asFullModeOnboarding rewrites every onboarding decision of root to hold the full-mode digests,
// sealed, as verilex 70424d4 left them. The checkout must differ from 0644 and 0755 files and
// 0755 directories, or the rewrite would change nothing.
func asFullModeOnboarding(t *testing.T, root string) {
	t.Helper()
	project, err := dictionary.FindProject(root)
	if err != nil {
		t.Fatal(err)
	}
	words, err := lifecycle.LoadWords(project)
	if err != nil {
		t.Fatal(err)
	}
	g, err := grouping.Load(project)
	if err != nil {
		t.Fatal(err)
	}
	binding := fullModeBinding(t, project)
	for _, w := range words {
		d, ok := g.Words[w.Name]
		if !ok {
			continue
		}
		digest := fullModeWordDigest(t, w)
		if digest == d.Digest || maps.Equal(binding, d.Binding) {
			t.Fatalf("%s: the full-mode digests equal the current ones, so the checkout tests no upgrade", w.Name)
		}
		d.Digest, d.Binding = digest, binding
		g.Set(w.Name, d)
	}
	if err := grouping.Save(project, g); err != nil {
		t.Fatal(err)
	}
}

// fullModeJSON rewrites the word and binding digests of a packet or admission record at path to
// the full-mode ones verilex 70424d4 wrote, keeping every other field.
func fullModeJSON(t *testing.T, root, name, path, wordKey string) {
	t.Helper()
	project, err := dictionary.FindProject(root)
	if err != nil {
		t.Fatal(err)
	}
	words, err := lifecycle.LoadWords(project)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(words, func(w dictionary.Word) bool { return w.Name == name })
	if i < 0 {
		t.Fatalf("no word %s", name)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(read(t, path)), &record); err != nil {
		t.Fatal(err)
	}
	digest := fullModeWordDigest(t, words[i])
	if record[wordKey] == digest {
		t.Fatalf("%s: the full-mode word digest equals the current one", path)
	}
	record[wordKey], record["binding"] = digest, fullModeBinding(t, project)
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(data)+"\n", 0o664)
}

// Records verilex wrote before Git-mode normalization on a group-writable checkout hold full
// modes. This verilex still accepts them while nothing Git records changed, and drifts on any
// change: an onboarding decision, an admission record, and a packet proposed before the upgrade
// and admitted after it. Issues #153 and #154.
func TestLegacyGroupWritableAdmissionSurvivesUpgrade(t *testing.T) {
	root := product(t)
	groupWritable(t, filepath.Join(root, ".verilex"))
	for range 2 {
		got := verilex(t, root, nil, "run", chain)
		equal(t, got.code, 0)
		contains(t, got.stdout, "green: 3 green")
	}
	for _, word := range []string{"store-open", "item-stored", "item-listed"} {
		got := verilex(t, root, nil, "onboard", word)
		equal(t, got.code, 0)
		contains(t, got.stdout, "onboarded")
	}
	asFullModeOnboarding(t, root)

	t.Run("unchanged", func(t *testing.T) {
		equal(t, verilex(t, root, nil, "check").stdout, "check: no drift (3 admitted)\n")
		contains(t, verilex(t, root, nil, "index").stdout, "index tally: 3 active claim(s)")
		used(t, root, chain)
		contains(t, verilex(t, root, nil, "plan", chain).stdout, "plan: skip 3, run 0\n")
	})

	for _, c := range []struct {
		name, path, reason string
		mode               os.FileMode
	}{
		{"word byte", ".verilex/words/item-stored/word.md", "item-stored: the word's files changed since onboarding", 0},
		{"word mode", ".verilex/words/item-stored/word.md", "item-stored: the word's files changed since onboarding", 0o100},
		{"word set-user-ID", ".verilex/words/item-stored/run", "item-stored: the word's files changed since onboarding", os.ModeSetuid},
		{"frame byte", ".verilex/frame/launch", "the frame changed since onboarding", 0},
		{"frame file mode", ".verilex/frame/refresh", "the frame changed since onboarding", 0o100},
		{"frame set-user-ID", ".verilex/frame/refresh", "the frame changed since onboarding", os.ModeSetuid},
		{"frame dir mode", ".verilex/frame", "the frame changed since onboarding", 0o020},
		{"shared byte", ".verilex/words/tally_word.py", "the shared word files changed since onboarding", 0},
		{"shared mode", ".verilex/words/tally_word.py", "the shared word files changed since onboarding", 0o100},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(root, c.path)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if c.mode != 0 {
				if err := os.Chmod(path, info.Mode().Perm()^c.mode); err != nil {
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
			got := verilex(t, cRoot, nil, "run", "store-open | store-glanced")
			equal(t, got.code, 0)
			contains(t, got.stdout, "green: 2 green")
		}
		prop := verilex(t, cRoot, nil, "propose", "store-glanced")
		equal(t, prop.code, 0)
		packetPath := regexp.MustCompile(`packet: (\S+)`).FindStringSubmatch(prop.stdout)[1]
		fullModeJSON(t, cRoot, "store-glanced", packetPath, "word_digest")
		var packet curation.Packet
		if err := json.Unmarshal([]byte(read(t, packetPath)), &packet); err != nil {
			t.Fatal(err)
		}
		file := verdict(t, cRoot, `{"word": "store-glanced", "packet": "`+packet.ID+`", "verdict": "admit", "curator": "m"}`)
		got := verilex(t, cRoot, nil, "admit", "store-glanced", "--verdict", file)
		equal(t, got.stderr, "")
		equal(t, got.code, 0)
		contains(t, got.stdout, "admitted store-glanced")
		equal(t, verilex(t, cRoot, nil, "check").stdout, "check: no drift (1 admitted)\n")

		wordFile := filepath.Join(cRoot, ".verilex", "words", "store-glanced", "word.md")
		// The admission keeps the digests the curator judged: here the packet's full-mode ones.
		var admission lifecycle.Admission
		if err := json.Unmarshal([]byte(read(t, filepath.Join(filepath.Dir(wordFile), "admission.json"))), &admission); err != nil {
			t.Fatal(err)
		}
		equal(t, admission.WordDigest, packet.WordDigest)
		if !maps.Equal(admission.Binding, packet.Binding) {
			t.Fatalf("admission binding %v, not the judged %v", admission.Binding, packet.Binding)
		}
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

// A checkout path holding [, * or ? is a path, never a glob pattern: verilex loads the
// checkout's own words and claims, not none and not a sibling checkout's. Issue #242.
func TestCheckoutPathWithGlobCharactersLoadsItsOwnWords(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"tally[1]", "tally[old", "tally*", "tally?"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			built := curated(t)
			// The sibling tally1 matches tally[1], tally* and tally?, read as patterns.
			sibling := filepath.Join(filepath.Dir(built), "tally1")
			copyTree(t, built, sibling)
			root := filepath.Join(filepath.Dir(built), name)
			if err := os.Rename(built, root); err != nil {
				t.Fatal(err)
			}
			green(t, root, nil, chain)
			equal(t, verilex(t, root, nil, "check").stdout, "check: no drift (3 admitted)\n")
			// The checkout's claims are its own too: the sibling's claims are not needed.
			if err := os.RemoveAll(filepath.Join(sibling, ".verilex", "claims")); err != nil {
				t.Fatal(err)
			}
			equal(t, verilex(t, root, nil, "check").stdout, "check: no drift (3 admitted)\n")
			run := filepath.Join(root, ".verilex", "words", "item-listed", "run")
			edit(t, run, "name = sys.argv[1]\n", "name = sys.argv[1]\nresult(\"fail\", preconditions_held=True, detail=\"the checkout's own word\")\n")
			done := verilex(t, root, nil, "run", "--fresh", chain)
			equal(t, done.code, 1)
			contains(t, done.stdout, "red  item-listed apple: the checkout's own word")
		})
	}
}

// A usage ledger path holding [ is a path, never a glob pattern: usage reads the caller's token
// notes from it instead of refusing or dropping them. Issue #242.
func TestUsageLedgerPathWithGlobCharactersKeepsItsNotes(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"usage[1]", "usage[old"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := product(t)
			env := map[string]string{"VERILEX_USAGE_LEDGER": filepath.Join(filepath.Dir(root), name)}
			equal(t, verilex(t, root, env, "run", chain).code, 0)
			id := lastRun(t, root).Run
			equal(t, verilex(t, root, env, "usage", id, "--tokens", "150").code, 0)
			equal[any](t, usageJSON(t, root, env)["totals"].(map[string]any)["tokens"], float64(150))
		})
	}
}

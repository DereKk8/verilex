package fingerprint

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// identity simulates who runs verilex, so every host can check the rule, including hosts that
// cannot switch users. It applies the POSIX execute check to a file the test user owns:
// root may execute when any execute bit is set, the owner uses the owner bit, a member of the
// file's group the group bit, and anyone else the other bit. tests/checkout_paths_test.go runs
// the same matrix through the CLI as real identities in a user namespace on Linux.
type identity struct {
	name string
	bits fs.FileMode
}

var identities = []identity{
	{"owner", 0o100},
	{"root", 0o111},
	{"group member", 0o010},
	{"other", 0o001},
}

func (id identity) runnable(path string) (bool, error) {
	info, err := os.Stat(path)
	return err == nil && info.Mode().Perm()&id.bits != 0, nil
}

// A proof stamp changes whenever the running identity gains or loses execute permission, for
// every identity and every execute bit, while the admission digest ignores who reads it.
func TestProofFingerprintFollowsWhoCanExecute(t *testing.T) {
	transitions := []struct {
		name          string
		start, finish fs.FileMode
	}{
		{"remove u+x", 0o775, 0o675},
		{"add u+x", 0o675, 0o775},
		{"remove g+x", 0o775, 0o765},
		{"remove g+x to 0744", 0o775, 0o744},
		{"add g+x", 0o765, 0o775},
		{"remove o+x", 0o775, 0o774},
		{"add o+x", 0o774, 0o775},
		{"remove g+x without u+x", 0o654, 0o644},
		{"remove o+x without u+x", 0o645, 0o644},
	}
	path := filepath.Join(t.TempDir(), "tally")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	at := func(mode fs.FileMode, runnable func(string) (bool, error)) (string, bool) {
		t.Helper()
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		digest, err := tree(path, false, RecordedPerm, runnable)
		if err != nil {
			t.Fatal(err)
		}
		if runnable == nil {
			return digest, false
		}
		can, _ := runnable(path)
		return digest, can
	}
	for _, id := range identities {
		for _, tr := range transitions {
			before, couldRun := at(tr.start, id.runnable)
			after, canRun := at(tr.finish, id.runnable)
			if couldRun != canRun && before == after {
				t.Errorf("%s, %s (%04o to %04o): the proof digest stayed while execute permission changed", id.name, tr.name, tr.start, tr.finish)
			}
			admittedBefore, _ := at(tr.start, nil)
			admittedAfter, _ := at(tr.finish, nil)
			recordedSame := RecordedPerm(stat(t, path, tr.start)) == RecordedPerm(stat(t, path, tr.finish))
			if recordedSame != (admittedBefore == admittedAfter) {
				t.Errorf("%s, %s: the admission digest must follow only the recorded mode", id.name, tr.name)
			}
			if couldRun == canRun && recordedSame && before != after {
				t.Errorf("%s, %s: the proof digest changed although nothing it records changed", id.name, tr.name)
			}
		}
	}
}

func stat(t *testing.T, path string, mode fs.FileMode) fs.FileInfo {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// Two identities that differ in whether they can execute a file never share a proof digest.
func TestProofFingerprintDiffersAcrossIdentities(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tally")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o744); err != nil {
		t.Fatal(err)
	}
	owner, err := tree(path, false, RecordedPerm, identities[0].runnable)
	if err != nil {
		t.Fatal(err)
	}
	// Tree, which proof stamps use, records the real check for the user running this test.
	proof, err := Tree(path)
	if err != nil {
		t.Fatal(err)
	}
	self := identities[0]
	if os.Geteuid() == 0 {
		self = identities[1]
	}
	if want, _ := tree(path, false, RecordedPerm, self.runnable); proof != want {
		t.Errorf("Tree does not record whether the %s can execute the file", self.name)
	}
	for _, id := range identities[2:] {
		digest, err := tree(path, false, RecordedPerm, id.runnable)
		if err != nil {
			t.Fatal(err)
		}
		if digest == owner {
			t.Errorf("%s cannot execute a 0744 file, yet shares the owner's proof digest", id.name)
		}
	}
}

type fakeInfo struct {
	fs.FileInfo
	mode fs.FileMode
}

func (f fakeInfo) Mode() fs.FileMode { return f.mode }
func (f fakeInfo) IsDir() bool       { return f.mode.IsDir() }

// Git never sets a set-user-ID, set-group-ID or sticky bit, so a file that gains one differs
// from the file a record stored, in the current rule and in the legacy full-mode rule. A file
// without them keeps the digests both rules gave before they counted special bits.
func TestSpecialBitsChangeRecordedAndLegacyPerm(t *testing.T) {
	for _, base := range []fs.FileMode{0o755, 0o644, 0o654, 0o700} {
		plain := fakeInfo{mode: base}
		if got, want := LegacyPerm(plain), base; got != want {
			t.Errorf("LegacyPerm(%04o) = %04o, want the full mode as earlier records stored it", base, got)
		}
		for _, bit := range []struct {
			mode fs.FileMode
			unix fs.FileMode
		}{{fs.ModeSetuid, 0o4000}, {fs.ModeSetgid, 0o2000}, {fs.ModeSticky, 0o1000}} {
			marked := fakeInfo{mode: base | bit.mode}
			if got, want := RecordedPerm(marked), RecordedPerm(plain)|bit.unix; got != want {
				t.Errorf("RecordedPerm(%04o with %v) = %04o, want %04o", base, bit.mode, got, want)
			}
			if got, want := LegacyPerm(marked), base|bit.unix; got != want {
				t.Errorf("LegacyPerm(%04o with %v) = %04o, want %04o", base, bit.mode, got, want)
			}
		}
	}
	dir := fakeInfo{mode: fs.ModeDir | fs.ModeSetgid | fs.ModeSticky | 0o775}
	if got := RecordedPerm(dir); got != 0o755 {
		t.Errorf("RecordedPerm of a directory = %04o, want 0755: Git stores no directory mode", got)
	}
}

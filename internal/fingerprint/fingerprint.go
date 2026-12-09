// Package fingerprint owns how verilex fingerprints files, and the binding: what every word of a
// project runs with besides its own directory. Proof stamps and admission drift both read the
// binding from here, so a file a word runs with is never outside what admission judged.
package fingerprint

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/DereKk8/verilex/internal/dictionary"
)

// Part is one part of a project's binding: named entries of one directory.
type Part struct {
	// Name is the part's proof-stamp component: "frame" or "shared".
	Name string
	// Label is what a person calls the part.
	Label string
	Dir   string
	Names []string
}

// Binding lists the parts every word of a project runs with besides its own directory: the
// frame steps and the shared word files (every entry of the words directory that is no word's
// directory, such as a helper the words import). config.yaml is not part of it: it names the
// product, and one admitted vocabulary serves several products. Interpreter caches are not part
// of it either.
func Binding(p dictionary.Project) ([]Part, error) {
	frame := Part{Name: "frame", Label: "the frame", Dir: p.Dir(), Names: []string{"frame"}}
	shared := Part{Name: "shared", Label: "the shared word files", Dir: filepath.Join(p.Dir(), "words")}
	entries, err := os.ReadDir(shared.Dir)
	for _, entry := range entries {
		if _, err := os.Stat(filepath.Join(shared.Dir, entry.Name(), "word.md")); err != nil && !Cache(entry.Name()) {
			shared.Names = append(shared.Names, entry.Name())
		}
	}
	if err != nil {
		err = fmt.Errorf("%s: %w", shared.Label, err)
	}
	return []Part{frame, shared}, err
}

// Paths lists the part's entries as absolute paths.
func (part Part) Paths() []string {
	paths := make([]string, len(part.Names))
	for i, name := range part.Names {
		paths[i] = filepath.Join(part.Dir, name)
	}
	return paths
}

// Digest fingerprints the part's entries together for admission: names, recorded permissions
// and contents, without interpreter caches. It does not depend on who reads it, so teammates
// share one admission record.
func (part Part) Digest() (string, error) {
	return part.digest(RecordedPerm, nil)
}

// ProofDigest fingerprints the part's entries like Digest, and also records whether the running
// identity can execute each file, so a proof stamp from an identity that could run a step never
// stands for one that cannot.
func (part Part) ProofDigest() (string, error) {
	return part.digest(RecordedPerm, dictionary.Executable)
}

// LegacyDigest reproduces the full-mode binding digest written before Git-mode
// normalization. Only an exact match can preserve an older admission.
func (part Part) LegacyDigest() (string, error) {
	return part.digest(LegacyPerm, nil)
}

// Matches reports whether the part as it is now is the one a record stored: its current digest,
// or an exact full-mode digest from before Git-mode normalization.
func (part Part) Matches(recorded string) (bool, error) {
	digest, err := part.Digest()
	if err != nil || digest == recorded {
		return digest == recorded, err
	}
	legacy, err := part.LegacyDigest()
	return legacy == recorded, err
}

// BindingMatches reports whether a project's binding as it is now is the one recorded, part by
// part, as Part.Matches accepts it.
func BindingMatches(p dictionary.Project, recorded map[string]string) (bool, error) {
	parts, err := Binding(p)
	if err != nil || len(parts) != len(recorded) {
		return false, err
	}
	for _, part := range parts {
		stored, ok := recorded[part.Name]
		if !ok {
			return false, nil
		}
		if match, err := part.Matches(stored); err != nil || !match {
			return false, err
		}
	}
	return true, nil
}

func (part Part) digest(perm func(fs.FileInfo) fs.FileMode, runnable func(string) (bool, error)) (string, error) {
	lines := make([]string, len(part.Names))
	for i, name := range part.Names {
		digest, err := tree(filepath.Join(part.Dir, name), true, perm, runnable)
		if err != nil {
			return "", err
		}
		lines[i] = name + "=" + digest
	}
	return Of(strings.Join(lines, "\n")), nil
}

// Digests fingerprints each part of a project's binding for admission, by part name.
func Digests(p dictionary.Project) (map[string]string, error) {
	return digests(p, Part.Digest)
}

// ProofDigests fingerprints each part of a project's binding for a proof stamp, by part name.
func ProofDigests(p dictionary.Project) (map[string]string, error) {
	return digests(p, Part.ProofDigest)
}

func digests(p dictionary.Project, digest func(Part) (string, error)) (map[string]string, error) {
	parts, err := Binding(p)
	if err != nil {
		return nil, err
	}
	digests := map[string]string{}
	for _, part := range parts {
		if digests[part.Name], err = digest(part); err != nil {
			return nil, fmt.Errorf("%s: %w", part.Label, err)
		}
	}
	return digests, nil
}

// Cache reports whether a directory name holds an interpreter's cache, such as Python's
// __pycache__: files an interpreter derives from the code it runs, which differ between checkouts.
func Cache(name string) bool { return name == "__pycache__" }

// Tree fingerprints a file or a whole directory tree for a proof stamp: names, recorded
// permissions, contents, and whether the running identity can execute each file. Recorded
// permissions keep only some execute bits, so a group member or another user can lose execute
// permission while the recorded mode stays; the runnable fact closes that gap.
func Tree(root string) (string, error) { return tree(root, false, RecordedPerm, dictionary.Executable) }

// tree records runnable(path) for each file when runnable is not nil.
func tree(root string, skipCaches bool, perm func(fs.FileInfo) fs.FileMode, runnable func(string) (bool, error)) (string, error) {
	info, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%s is missing", root)
		}
		return "", err
	}
	if !info.IsDir() {
		return file(root, info, perm, runnable)
	}
	var lines strings.Builder
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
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
			if skipCaches && Cache(entry.Name()) {
				return filepath.SkipDir
			}
			if entry.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("%s links to a directory", path)
			}
			fmt.Fprintf(&lines, "%q dir %o\n", rel, perm(info))
			return nil
		}
		digest, err := file(path, info, perm, runnable)
		if err != nil {
			return err
		}
		fmt.Fprintf(&lines, "%q %s\n", rel, digest)
		return nil
	})
	if err != nil {
		return "", err
	}
	return Of(lines.String()), nil
}

func file(path string, info fs.FileInfo, perm func(fs.FileInfo) fs.FileMode, runnable func(string) (bool, error)) (string, error) {
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	fmt.Fprintf(sum, "file %o\n", perm(info))
	if runnable != nil {
		can, err := runnable(path)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(sum, "runnable %t\n", can)
		// A set-user-ID or set-group-ID file runs as its owner or group, so a green recorded
		// before a chown or chgrp is not evidence for the identity it runs as now.
		if st, ok := info.Sys().(*syscall.Stat_t); ok && info.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
			facts, err := runsAs(path, info.Mode(), st.Uid, st.Gid)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(sum, "runs as %s\n", facts)
		}
	}
	if _, err = io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// RecordedPerm is the permission a fingerprint stores.
// A directory is always 0755, because Git stores no directory mode.
// A regular file with the owner execute bit set is 0755, and one with no
// execute bit is 0644, so checkouts that differ only by umask write or read
// bits share one digest. When owner execute is absent, group and other
// execute bits stay in the mode (0644 | perm&0011): root or a non-owner can
// still execute such a file, so 0654 must not share a digest with 0644.
// A file's set-user-ID, set-group-ID and sticky bits stay too, as 04000, 02000
// and 01000: Git never sets them, and a set-user-ID binary runs as another user.
func RecordedPerm(info fs.FileInfo) fs.FileMode {
	if info.IsDir() {
		return 0o755
	}
	if info.Mode().Perm()&0o100 != 0 {
		return 0o755 | special(info)
	}
	return 0o644 | info.Mode().Perm()&0o011 | special(info)
}

// LegacyPerm is the full permission verilex stored before Git-mode normalization, with a file's
// special bits added as RecordedPerm adds them. That earlier format left them out, so a record it
// wrote still matches a file without special bits, and a file that gained one no longer matches.
func LegacyPerm(info fs.FileInfo) fs.FileMode {
	if info.IsDir() {
		return info.Mode().Perm()
	}
	return info.Mode().Perm() | special(info)
}

// special is a file's set-user-ID, set-group-ID and sticky bits as Unix mode bits.
func special(info fs.FileInfo) fs.FileMode {
	var bits fs.FileMode
	for _, b := range []struct{ mode, unix fs.FileMode }{{fs.ModeSetuid, 0o4000}, {fs.ModeSetgid, 0o2000}, {fs.ModeSticky, 0o1000}} {
		if info.Mode()&b.mode != 0 {
			bits |= b.unix
		}
	}
	return bits
}

// Of is the sha256 of a text, in hex.
func Of(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// runsAs records the facts that decide which user and group a set-ID file runs as when this
// process execs it: its owner and group, whether group execute is set (Linux applies
// set-group-ID only with it, macOS without it), and whether exec applies the bits here. It
// records the facts, never the identity they imply, so two states share a stamp only when every
// fact matches. When verilex cannot tell whether exec applies the bits, or a tracer is attached,
// runsAs returns an error, so the step has no stamp and runs live: two checks that fail say
// nothing about whether the mount, no_new_privs or a tracer changed between them.
func runsAs(path string, mode fs.FileMode, uid, gid uint32) (string, error) {
	state := dictionary.SetIDExec(path)
	switch state {
	case "unknown":
		return "", fmt.Errorf("cannot tell whether exec applies the set-ID bits of %s", path)
	case "traced":
		// A tracer that follows verilex's children (strace -f) makes exec ignore the bits unless
		// it is privileged, and one that does not (strace without -f) leaves them applied, so a
		// traced call says nothing about how its children run.
		return "", fmt.Errorf("verilex is traced, so it cannot tell whether exec applies the set-ID bits of %s", path)
	}
	return fmt.Sprintf("%d:%d, group execute %t, set-ID %s", uid, gid, mode.Perm()&0o010 != 0, state), nil
}

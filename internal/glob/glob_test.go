package glob_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/DereKk8/verilex/internal/glob"
)

// A directory named with glob characters matches only its own entries, never a sibling's, and a
// missing directory matches nothing.
func TestUnderKeepsTheDirectoryLiteral(t *testing.T) {
	base := t.TempDir()
	for _, dir := range []string{"tally[1]", "tally1", "tally[old"} {
		if err := os.MkdirAll(filepath.Join(base, dir, "words", "a"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, dir, "words", "a", "word.md"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"tally[1]", "tally[old"} {
		got, err := glob.Under(filepath.Join(base, dir), "words/*/word.md")
		if want := []string{filepath.Join(base, dir, "words", "a", "word.md")}; err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: got %q, %v; want %q", dir, got, err, want)
		}
	}
	if got, err := glob.Under(filepath.Join(base, "missing"), "*"); err != nil || len(got) != 0 {
		t.Errorf("missing directory: got %q, %v", got, err)
	}
	if _, err := glob.Under(base, "["); err == nil {
		t.Error("a malformed pattern matched")
	}
}

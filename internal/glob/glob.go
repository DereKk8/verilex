// Package glob matches a pattern inside a directory, so a directory path that holds [, * or ? is
// never read as part of the pattern. Issue #242.
package glob

import (
	"io/fs"
	"os"
	"path/filepath"
)

// Under returns the paths under dir that match pattern, a slash-separated path.Match pattern
// relative to dir, such as "words/*/word.md". Like filepath.Glob it ignores I/O errors, returns
// no paths when dir is missing, and fails only on a malformed pattern.
func Under(dir, pattern string) ([]string, error) {
	names, err := fs.Glob(os.DirFS(dir), pattern)
	for i, name := range names {
		names[i] = filepath.Join(dir, filepath.FromSlash(name))
	}
	return names, err
}

package tests

// A report field that decoding grows past the project patterns' cap is still scanned.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/DereKk8/verilex/internal/runner"
)

// Decoding turns each byte that is not UTF-8 into the three bytes of U+FFFD, so a stdout under
// 16 MiB can hold a report string over it. The cap is for evidence files: a project pattern
// still reads such a string whole, so a clean one stays green with its stdout intact and one that
// a whole-value pattern matches is a leak (issue #177, ZT S1 of the review at 823fa2e).
func TestAFieldThatDecodingGrowsPastTheCapIsStillScanned(t *testing.T) {
	const grown = 6000000
	run := func(t *testing.T, prefix string) (output, runner.WordRecord, string) {
		root := product(t)
		write(t, filepath.Join(root, ".verilex", "config.yaml"),
			"project: tally\nsecret_patterns: ['^MARK-.+$']\n", 0644)
		addWord(t, root, "store-glanced", `printf '{"verdict":"pass","observation":"`+prefix+`'
head -c 6000000 /dev/zero | LC_ALL=C tr '\000' '\377'
printf '"}\n'
`)
		done := verilex(t, root, nil, "run", "store-open | store-glanced")
		word := lastRun(t, root).Words[1]
		return done, word, read(t, filepath.Join(word.Evidence, "stdout"))
	}
	t.Run("clean", func(t *testing.T) {
		done, word, stdout := run(t, "CLEAN-")
		equal(t, done.code, 0)
		equal(t, stdout == `{"verdict":"pass","observation":"CLEAN-`+strings.Repeat("\xff", grown)+"\"}\n", true)
		equal(t, word.Observation == any("CLEAN-"+strings.Repeat("\ufffd", grown)), true)
	})
	t.Run("match", func(t *testing.T) {
		done, word, stdout := run(t, "MARK-")
		equal(t, done.code, 2)
		equal(t, word.Reason, any("secret pattern in evidence stdout"))
		equal(t, word.Observation, any("[redacted]"))
		equal(t, stdout, "[redacted]")
	})
}

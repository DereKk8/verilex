package tests

import (
	"path/filepath"
	"strings"
	"testing"
)

// A report string that decoding grows past the project patterns' cap, because each byte that is
// not UTF-8 decodes to the three bytes of U+FFFD, is still scanned: its stdout is under the cap, so
// a value a whole-value project pattern matches never stays in kept stdout of a green word
// (issue #177, ZT S2 of the re-check at be2a036).
func TestAFieldThatDecodingGrowsPastTheCapIsStillScanned(t *testing.T) {
	root := product(t)
	write(t, filepath.Join(root, ".verilex", "config.yaml"),
		"project: tally\nsecret_patterns: ['^MARK-.+$']\n", 0644)
	addWord(t, root, "store-glanced", `printf '{"verdict":"pass","observation":"MARK-'
head -c 6000000 /dev/zero | LC_ALL=C tr '\000' '\377'
printf '"}\n'
`)
	done := verilex(t, root, nil, "run", "store-open | store-glanced")
	word := lastRun(t, root).Words[1]
	raw := read(t, filepath.Join(word.Evidence, "stdout"))
	if done.code == 0 && strings.Contains(raw, "MARK-") {
		t.Fatal("exit 0 with the unchecked field still in retained stdout")
	}
}

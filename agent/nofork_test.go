package e2e_test

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// Scripts written through writeNoFork, or finished through appendFile, never fail to start with
// "text file busy", even while other goroutines fork and exec at the same pace. Without the lock in
// the helper under test, this load fails with ETXTBSY on every run on two or more CPUs
// (https://go.dev/issue/22315).
func TestWriteNoForkScriptsStartWhileOthersFork(t *testing.T) {
	for _, appended := range []bool{false, true} {
		t.Run(fmt.Sprintf("append=%v", appended), func(t *testing.T) {
			dir := t.TempDir()
			var wg sync.WaitGroup
			var mu sync.Mutex
			busy := 0
			for g := range 16 {
				wg.Go(func() {
					for i := range 100 {
						path := filepath.Join(dir, fmt.Sprintf("script-%d-%d", g, i))
						body, tail := "#!/bin/sh\nexit 0\n", ""
						if appended {
							body, tail = "#!/bin/sh\n", "exit 0\n"+padding
						}
						if err := writeNoFork(path, []byte(body), 0o700); err != nil {
							t.Error(err)
							return
						}
						if tail != "" {
							if err := appendFile(path, tail); err != nil {
								t.Error(err)
								return
							}
						}
						if err := exec.Command(path).Run(); errors.Is(err, syscall.ETXTBSY) {
							mu.Lock()
							busy++
							mu.Unlock()
						} else if err != nil {
							t.Error(err)
							return
						}
					}
				})
			}
			wg.Wait()
			if busy != 0 {
				t.Fatalf("%d of 1600 scripts failed to start with text file busy", busy)
			}
		})
	}
}

// padding makes appendFile's write long enough that an unlocked append overlaps a fork on every
// run. With only "exit 0\n" appended, an appendFile that drops the lock often still passed.
var padding = strings.Repeat("# padding\n", 6553)

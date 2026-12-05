package tests

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

// Scripts written through writeNoFork never fail to start with "text file busy", even while other
// goroutines fork and exec at the same pace. Without the lock this load fails with ETXTBSY on every
// run on two or more CPUs (https://go.dev/issue/22315).
func TestWriteNoForkScriptsStartWhileOthersFork(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	var mu sync.Mutex
	busy := 0
	for g := range 16 {
		wg.Go(func() {
			for i := range 100 {
				path := filepath.Join(dir, fmt.Sprintf("script-%d-%d", g, i))
				if err := writeNoFork(path, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
					t.Error(err)
					return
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
}

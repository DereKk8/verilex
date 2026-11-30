package runner

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// A daemon the word leaves behind becomes a child of verilex, the child subreaper, and verilex
// reaps it once it stops it, so a long verilex process, such as one that runs onboarding trials,
// collects no zombies.
func TestStoppedOrphanIsReaped(t *testing.T) {
	evidence := filepath.Join(t.TempDir(), "word")
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := `python3 -c 'import os, sys, time
if os.fork(): os._exit(0)
os.setsid()
if os.fork(): os._exit(0)
open(sys.argv[1], "w").write(str(os.getpid()))
time.sleep(30)' "` + pidFile + `" </dev/null >/dev/null 2>&1 &
while [ ! -s "` + pidFile + `" ]; do sleep 0.02; done`
	env := append(os.Environ(), "VERILEX_EVIDENCE="+evidence)
	if _, err := execute([]string{"/bin/sh", "-c", script}, evidence, env, 10, "", true); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(written))
	if err != nil {
		t.Fatal(err)
	}
	if stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
		t.Fatalf("daemon %d still exists in state %s with parent %s; this process is %d", pid, fields[0], fields[1], os.Getpid())
	}
}

// A process of the word that ended before the word did is left a zombie and becomes a child of
// verilex when the word ends; verilex reaps it too.
func TestEndedOrphanIsReaped(t *testing.T) {
	evidence := filepath.Join(t.TempDir(), "word")
	env := append(os.Environ(), "VERILEX_EVIDENCE="+evidence)
	// sleep never waits for the subshell, so the subshell stays a zombie until sleep ends.
	if _, err := execute([]string{"/bin/sh", "-c", "( exit 0 ) & exec sleep 0.2"}, evidence, env, 10, "", true); err != nil {
		t.Fatal(err)
	}
	if zombies := zombieChildren(t); len(zombies) > 0 {
		t.Fatalf("zombie children of this process after the word: %v", zombies)
	}
}

func zombieChildren(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		t.Fatal(err)
	}
	self := strconv.Itoa(os.Getpid())
	var zombies []string
	for _, path := range paths {
		stat, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
		if len(fields) > 1 && string(fields[0]) == "Z" && string(fields[1]) == self {
			zombies = append(zombies, string(stat))
		}
	}
	return zombies
}

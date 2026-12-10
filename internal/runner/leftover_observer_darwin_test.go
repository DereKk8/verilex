package runner

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"os/exec"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCarriesMatchesOnlyExactEnvEntries(t *testing.T) {
	build := func(argc uint32, body string) []byte {
		buf := make([]byte, 4+len(body))
		binary.NativeEndian.PutUint32(buf[:4], argc)
		copy(buf[4:], body)
		return buf
	}
	marker := []byte("VERILEX_RUN=run-1")
	for _, tc := range []struct {
		name string
		args []byte
		want bool
	}{
		{"env entry", build(2, "/bin/sh\x00\x00sh\x00-c\x00PATH=/bin\x00VERILEX_RUN=run-1\x00HOME=/tmp\x00"), true},
		{"last env entry without trailing NUL", build(1, "/bin/sh\x00sh\x00VERILEX_RUN=run-1"), true},
		{"argument only", build(2, "/bin/sh\x00sh\x00VERILEX_RUN=run-1\x00PATH=/bin\x00"), false},
		{"prefix mismatch", build(1, "/bin/sh\x00sh\x00VERILEX_RUN=run-10\x00"), false},
		{"suffix mismatch", build(1, "/bin/sh\x00sh\x00OTHER_VERILEX_RUN=run-1\x00"), false},
		{"truncated", []byte{1, 0}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := carries(tc.args, marker); got != tc.want {
				t.Fatalf("carries(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// A process of this user that names the marker as an argument, as `pgrep -f VERILEX_RUN=<id>`
// does while it watches a run, does not carry the marker in its environment, so it is not the
// run's and is never stopped. A process that carries the marker in its environment is.
func TestLeftoversIgnoresObserverArg(t *testing.T) {
	marker := "VERILEX_RUN=observed-" + time.Now().Format("150405.000000000")
	// The loop keeps the shell itself running, with the marker as its $0.
	observer := startShell(t, []string{"PATH=/usr/bin:/bin"}, "while :; do sleep 1; done", marker)
	carrier := startShell(t, []string{"PATH=/usr/bin:/bin", marker}, "while :; do sleep 1; done", "carrier")
	if args, err := unix.SysctlRaw("kern.procargs2", observer); err != nil || !bytes.Contains(args, []byte(marker)) {
		t.Fatalf("the observer's arguments do not name %s: %q, %v", marker, args, err)
	}
	found, err := leftovers(0, 0, marker)
	if err != nil {
		t.Fatal(err)
	}
	pids, hidden := found.kill, found.hidden
	if slices.Contains(pids, observer) || len(hidden) != 0 {
		t.Errorf("leftovers listed %v and hidden %v, with the observer %d that only names %s", pids, hidden, observer, marker)
	}
	if !slices.Contains(pids, carrier) {
		t.Errorf("leftovers listed %v without the process %d that carries %s", pids, carrier, marker)
	}
}

// startShell runs a shell script with the environment env and $0 set to name, and returns its pid
// once the shell runs the script. Until then the process is starting: /bin/sh execs the selected
// shell, which imports its environment, and a read of its environment can miss marker (see
// https://github.com/DereKk8/verilex/issues/255).
func startShell(t *testing.T, env []string, script, name string) int {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "echo started; "+script, name)
	cmd.Env = env
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	if line, err := bufio.NewReader(out).ReadString('\n'); line != "started\n" {
		t.Fatalf("the shell %s wrote %q, %v, want started", name, line, err)
	}
	return cmd.Process.Pid
}

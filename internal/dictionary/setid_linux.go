package dictionary

import (
	"bytes"
	"os"

	"golang.org/x/sys/unix"
)

// SetIDExec reports what this process knows about whether exec applies set-user-ID and
// set-group-ID bits on path: "ignored" under no_new_privs or on a nosuid mount, "traced" when a
// tracer is attached (exec ignores the bits unless the tracer is privileged), "unknown" when a
// check fails, and "honoured" otherwise.
func SetIDExec(path string) string {
	nnp, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0)
	if err != nil {
		return "unknown"
	}
	if nnp != 0 {
		return "ignored"
	}
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return "unknown"
	}
	if st.Flags&unix.ST_NOSUID != 0 {
		return "ignored"
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil || !bytes.Contains(status, []byte("\nTracerPid:")) {
		return "unknown"
	}
	if !bytes.Contains(status, []byte("\nTracerPid:\t0\n")) {
		return "traced"
	}
	return "honoured"
}

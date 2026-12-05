package dictionary

import "golang.org/x/sys/unix"

// SetIDExec reports what this process knows about whether exec applies set-user-ID and
// set-group-ID bits on path: "ignored" under no_new_privs or on a nosuid mount, "unknown" when a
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
	return "honoured"
}

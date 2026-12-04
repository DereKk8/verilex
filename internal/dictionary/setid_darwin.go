package dictionary

import "golang.org/x/sys/unix"

// SetIDExec reports what this process knows about whether exec applies set-user-ID and
// set-group-ID bits on path: "ignored" on a nosuid mount, "unknown" when the check fails, and
// "honoured" otherwise.
func SetIDExec(path string) string {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return "unknown"
	}
	if st.Flags&unix.MNT_NOSUID != 0 {
		return "ignored"
	}
	return "honoured"
}

package dictionary

import "golang.org/x/sys/unix"

// SetIDSuppressed reports whether exec ignores set-user-ID and set-group-ID bits on path for
// this process: under no_new_privs, or on a nosuid mount.
func SetIDSuppressed(path string) bool {
	if nnp, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0); err != nil || nnp != 0 {
		return true
	}
	var st unix.Statfs_t
	return unix.Statfs(path, &st) != nil || st.Flags&unix.ST_NOSUID != 0
}

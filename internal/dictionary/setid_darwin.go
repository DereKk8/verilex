package dictionary

import "golang.org/x/sys/unix"

// SetIDSuppressed reports whether exec ignores set-user-ID and set-group-ID bits on path: on a
// nosuid mount.
func SetIDSuppressed(path string) bool {
	var st unix.Statfs_t
	return unix.Statfs(path, &st) != nil || st.Flags&unix.MNT_NOSUID != 0
}

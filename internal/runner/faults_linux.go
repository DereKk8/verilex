//go:build verilexfaults

package runner

import "golang.org/x/sys/unix"

// readOnly remounts the mount at dir read-only. It needs CAP_SYS_ADMIN over that mount, such as
// for a bind mount made under unshare --map-root-user --mount. A user namespace locks the flags
// the mount already has, so the remount keeps them.
func readOnly(dir string) {
	var st unix.Statfs_t
	if unix.Statfs(dir, &st) != nil {
		return
	}
	flags := uintptr(unix.MS_BIND | unix.MS_REMOUNT | unix.MS_RDONLY)
	for _, f := range [][2]int64{{unix.ST_NOSUID, unix.MS_NOSUID}, {unix.ST_NODEV, unix.MS_NODEV}, {unix.ST_NOEXEC, unix.MS_NOEXEC},
		{unix.ST_NOATIME, unix.MS_NOATIME}, {unix.ST_NODIRATIME, unix.MS_NODIRATIME}, {unix.ST_RELATIME, unix.MS_RELATIME}} {
		if st.Flags&f[0] != 0 {
			flags |= uintptr(f[1])
		}
	}
	_ = unix.Mount("", dir, "", flags, "")
}

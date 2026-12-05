package dictionary

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// effectiveExecutable asks faccessat2 with AT_EACCESS, which checks the calling thread's
// effective identity and capabilities, as exec does. Without faccessat2 (Linux before 5.8, or a
// seccomp filter that refuses it) it has no exact answer.
func effectiveExecutable(path string) (ok, exact bool) {
	err := unix.Faccessat2(unix.AT_FDCWD, path, unix.X_OK, unix.AT_EACCESS)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		return false, false
	}
	return err == nil, true
}

// accessSeesCapabilities reports whether access(2) counts this process's capabilities as exec
// does: access(2) clears them for a caller other than root and uses the permitted set for root.
func accessSeesCapabilities() bool {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&hdr, &data[0]); err != nil {
		return false
	}
	if unix.Geteuid() == 0 {
		return data[0].Effective == data[0].Permitted && data[1].Effective == data[1].Permitted
	}
	return data[0].Effective == 0 && data[1].Effective == 0
}

func unknownEffective(path string) error {
	return fmt.Errorf("cannot check whether the effective user can execute %s: faccessat2 is unavailable", path)
}

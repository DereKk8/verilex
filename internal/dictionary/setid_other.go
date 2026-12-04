//go:build unix && !linux && !darwin

package dictionary

// SetIDSuppressed has no check on this system, so it reports the bits as honoured.
func SetIDSuppressed(string) bool { return false }

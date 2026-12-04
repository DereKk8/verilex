//go:build unix && !linux && !darwin

package dictionary

// SetIDExec has no check on this system.
func SetIDExec(string) string { return "unknown" }

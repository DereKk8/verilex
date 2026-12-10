//go:build verilexfaults && !linux

package runner

// readOnly remounts a mount read-only on Linux only; elsewhere it changes nothing.
func readOnly(string) {}

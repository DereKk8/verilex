//go:build unix && !linux && !darwin

package dictionary

import "fmt"

// effectiveExecutable has no exact kernel check for the effective user on this system.
func effectiveExecutable(path string) (bool, error) {
	return false, fmt.Errorf("cannot check whether the effective user can execute %s on this system", path)
}

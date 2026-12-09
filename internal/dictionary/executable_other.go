//go:build unix && !linux && !darwin

package dictionary

import "fmt"

// effectiveExecutable has no exact kernel check for the effective user on this system.
func effectiveExecutable(string) (ok, exact bool) { return false, false }

// accessSeesCapabilities has no capability model to check on this system.
func accessSeesCapabilities() bool { return true }

func unknownEffective(path string) error {
	return fmt.Errorf("cannot check whether the effective user can execute %s on this system", path)
}

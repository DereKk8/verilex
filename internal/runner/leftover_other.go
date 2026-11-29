//go:build unix && !linux && !darwin

package runner

import "errors"

// leftovers cannot list processes on this system, so no word's evidence is shown to be final.
func leftovers(int, string) ([]int, error) {
	return nil, errors.New("verilex cannot list a word's processes on this system")
}

//go:build unix && !linux && !darwin

package runner

import "errors"

// leftovers cannot list processes on this system, so no word's evidence is shown to be final.
func leftovers(int, uint64, string) (procs, error) {
	return procs{}, errors.New("verilex cannot list a word's processes on this system")
}

// started returns 0, because leftovers lists nothing here.
func started(int) (uint64, error) { return 0, nil }

// adopt does nothing, because leftovers lists nothing here.
func adopt() error { return nil }

// strays lists nothing, because verilex adopts no process here (see adopt).
func strays() (procs, error) { return procs{}, nil }

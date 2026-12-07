//go:build verilexfaults

package runner

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// The test build fails every record save into the directory VERILEX_FAULT_SAVE names, as a full
// disk would, so the tests can prove what a failed save leaves behind.
func init() {
	saveFault = func(dir string) error {
		if target := os.Getenv("VERILEX_FAULT_SAVE"); target != "" && filepath.Clean(target) == filepath.Clean(dir) {
			return &fs.PathError{Op: "save", Path: filepath.Join(dir, "run.json"), Err: errors.New("injected save fault")}
		}
		return nil
	}
}

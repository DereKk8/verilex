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
	// It also plants a link to VERILEX_FAULT_CLEANUP_LINK at frame-cleanup/stdout after cleanup
	// checked and opened that folder, as a concurrent process can.
	// With VERILEX_FAULT_CLEANUP_CHMOD set, it makes that folder read-only instead.
	cleanupFault = func(evidence string) {
		if target := os.Getenv("VERILEX_FAULT_CLEANUP_LINK"); target != "" {
			_ = os.Symlink(target, filepath.Join(evidence, "stdout"))
		}
		if os.Getenv("VERILEX_FAULT_CLEANUP_CHMOD") != "" {
			_ = os.Chmod(evidence, 0o500)
		}
	}
	// With VERILEX_FAULT_MOVE_RUNS set, it moves the runs folder aside after cleanup checked the
	// run directory and before it reads the kept runs' records, as a concurrent process can.
	startCleanupFault = func(runDir string) {
		if os.Getenv("VERILEX_FAULT_MOVE_RUNS") != "" {
			runs := filepath.Dir(runDir)
			_ = os.Rename(runs, runs+".gone")
		}
	}
}

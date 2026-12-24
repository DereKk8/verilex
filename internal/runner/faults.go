//go:build verilexfaults

package runner

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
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
		// With VERILEX_FAULT_CLEANUP_READ_ONLY naming a mount point, it remounts that mount
		// read-only, as the kernel does to a filesystem after an I/O error (Linux only).
		if mount := os.Getenv("VERILEX_FAULT_CLEANUP_READ_ONLY"); mount != "" {
			readOnly(mount)
		}
		// With VERILEX_FAULT_CLEANUP_MOVE_RUNS set, it moves the runs folder aside after
		// cleanup checked the run directory and opened frame-cleanup.
		if os.Getenv("VERILEX_FAULT_CLEANUP_MOVE_RUNS") != "" {
			runs := filepath.Dir(filepath.Dir(evidence))
			_ = os.Rename(runs, runs+".gone")
		}
	}
	// With VERILEX_FAULT_SEARCH_LIMIT set to a duration, a project pattern may search a text for that
	// long.
	if limit, err := time.ParseDuration(os.Getenv("VERILEX_FAULT_SEARCH_LIMIT")); err == nil {
		searchLimit = limit
	}
	// With VERILEX_FAULT_WORD_CHMOD set to a word's evidence folder and an octal mode, such as
	// 02-item-stored=500, it gives that folder the mode after verilex made it and before the word
	// starts.
	wordFault = func(evidence string) {
		name, mode, _ := strings.Cut(os.Getenv("VERILEX_FAULT_WORD_CHMOD"), "=")
		if perm, err := strconv.ParseUint(mode, 8, 32); err == nil && filepath.Base(evidence) == name {
			_ = os.Chmod(evidence, fs.FileMode(perm))
		}
	}
	// With VERILEX_FAULT_REMOVE_REPORT set to a word's evidence folder, such as 02-item-stored, it
	// removes that word's stdout after the scan.
	scannedFault = func(evidence string) {
		if os.Getenv("VERILEX_FAULT_REMOVE_REPORT") == filepath.Base(evidence) {
			_ = os.Remove(filepath.Join(evidence, "stdout"))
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

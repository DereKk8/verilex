//go:build unix && !linux

package runner

import "golang.org/x/sys/unix"

// walkFlags opens a directory walkDir only passes through. Without O_PATH it is opened for
// reading, so an ancestor this user can search but not read stops the walk.
const walkFlags = unix.O_RDONLY

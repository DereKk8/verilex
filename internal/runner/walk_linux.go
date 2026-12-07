//go:build linux

package runner

import "golang.org/x/sys/unix"

// walkFlags opens a directory walkDir only passes through. O_PATH needs search permission alone,
// so an ancestor another user keeps at mode 0711 is passed as a path lookup would pass it.
const walkFlags = unix.O_PATH

//go:build !unix && !windows

// Package diskfree reports the free space available to the user on the disk
// holding a path.
package diskfree

import "errors"

// Free is not supported on this system.
func Free(path string) (uint64, error) {
	return 0, errors.New("free space check not supported on this system")
}

//go:build windows

// Package diskfree reports the free space available to the user on the disk
// holding a path.
package diskfree

import "golang.org/x/sys/windows"

// Free returns the bytes available to the current user at path.
func Free(path string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, &totalFree); err != nil {
		return 0, err
	}
	return free, nil
}

// Package fsutil holds file operations that need care across systems.
package fsutil

import (
	"errors"
	"os"
	"runtime"
	"syscall"
	"time"
)

// Rename moves oldpath to newpath, replacing it. On Windows, antivirus and
// indexing services often hold a file that was just written for a moment,
// which makes a rename fail; it is retried for up to about two seconds.
func Rename(oldpath, newpath string) error {
	err := os.Rename(oldpath, newpath)
	if err == nil || runtime.GOOS != "windows" {
		return err
	}
	for i := 0; i < 20; i++ {
		time.Sleep(100 * time.Millisecond)
		if err = os.Rename(oldpath, newpath); err == nil {
			return nil
		}
	}
	return err
}

// ErrDiskFull wraps the error that stopped a run for lack of disk space.
var ErrDiskFull = errors.New("the disk is full")

// IsDiskFull reports whether err is the system saying the disk has no room.
// Every further write would fail the same way, so a run stops instead.
func IsDiskFull(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	if errno == syscall.ENOSPC {
		return true
	}
	// ERROR_HANDLE_DISK_FULL and ERROR_DISK_FULL.
	return runtime.GOOS == "windows" && (errno == 39 || errno == 112)
}

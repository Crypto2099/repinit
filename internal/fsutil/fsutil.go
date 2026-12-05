// Package fsutil holds file operations that need care across systems.
package fsutil

import (
	"os"
	"runtime"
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

package fsutil

import (
	"errors"
	"os"
)

// ErrLocked means another copy of the program is using the folder.
var ErrLocked = errors.New("another copy of this program is already using this folder")

// Lock holds an exclusive lock on a file for as long as the process runs or
// until Unlock. The operating system releases it if the process dies, so a
// crash never leaves the folder locked.
type Lock struct{ f *os.File }

// TryLock locks path, creating it if needed, or returns ErrLocked.
func TryLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return &Lock{f: f}, nil
}

// Unlock releases the lock.
func (l *Lock) Unlock() error {
	unlockFile(l.f)
	return l.f.Close()
}

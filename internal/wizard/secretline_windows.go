//go:build windows

package wizard

import (
	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

// readSecretLine on Windows reads as Secret does, then flushes the console's
// input buffer, which drops the rest of a paste before any later prompt
// reads it. It does not first count what is pending: the buffer also holds
// key-up, focus and mouse records, so a count would take ordinary typing for
// a paste. A failed flush is ignored.
func readSecretLine(fd int) ([]byte, error) {
	b, err := term.ReadPassword(fd)
	windows.FlushConsoleInputBuffer(windows.Handle(fd))
	return b, err
}

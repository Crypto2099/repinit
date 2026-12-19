//go:build darwin

package wizard

import "golang.org/x/sys/unix"

const (
	ioctlGetTermios = unix.TIOCGETA
	ioctlSetTermios = unix.TIOCSETA
)

// flushInput drops what is queued on the terminal's input: TIOCFLUSH with
// FREAD, which is what tcflush(fd, TCIFLUSH) does on macOS.
func flushInput(fd int) { unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, 1) }

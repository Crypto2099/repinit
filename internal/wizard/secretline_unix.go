//go:build linux || darwin

package wizard

import (
	"errors"
	"io"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const (
	// drainQuiet is how long the descriptor must stay silent for a paste to
	// count as over; drainMax bounds the wait for one that never stops.
	drainQuiet = 150 * time.Millisecond
	drainMax   = 2 * time.Second
)

// readSecretLine reads one line with echo off, then, with echo still off,
// reads and drops whatever arrives until the descriptor has been quiet for
// drainQuiet or drainMax has passed, flushes the input queue, and only then
// restores the terminal's settings. Echo is therefore never on while the
// rest of a paste is still arriving. It makes the calls golang.org/x/term
// makes; if reading or changing the settings fails it falls back to
// term.ReadPassword, which makes the same first call, so a terminal that
// refuses the settings ends the prompt with the error, as Secret does.
func readSecretLine(fd int) ([]byte, error) {
	old, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		return term.ReadPassword(fd)
	}
	nt := *old
	nt.Lflag &^= unix.ECHO
	nt.Lflag |= unix.ICANON | unix.ISIG
	nt.Iflag |= unix.ICRNL
	if err := unix.IoctlSetTermios(fd, ioctlSetTermios, &nt); err != nil {
		return term.ReadPassword(fd)
	}
	defer unix.IoctlSetTermios(fd, ioctlSetTermios, old)
	line, err := readRawLine(fd)
	drainInput(fd, drainQuiet, drainMax)
	flushInput(fd)
	return line, err
}

// readRawLine reads bytes one at a time up to a newline, so nothing past
// the first line is taken from the kernel's queue. Carriage returns are
// dropped and a backspace (^H, or DEL) removes the byte before it, as
// term.ReadPassword does for ^H.
func readRawLine(fd int) ([]byte, error) {
	var line []byte
	var one [1]byte
	for {
		n, err := unix.Read(fd, one[:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			if len(line) > 0 {
				return line, nil
			}
			return nil, io.EOF
		}
		switch one[0] {
		case '\n':
			return line, nil
		case '\r':
		case '\b', 0x7f:
			if len(line) > 0 {
				line = line[:len(line)-1]
			}
		default:
			line = append(line, one[0])
		}
	}
}

// drainInput reads and drops what arrives on fd until it has been quiet for
// quiet or max has passed. It stops at once if the descriptor reports an
// error. It waits with select, which works on terminals on every system
// here; poll does not on macOS.
func drainInput(fd int, quiet, max time.Duration) {
	if fd < 0 || fd >= unix.FD_SETSIZE {
		return
	}
	deadline := time.Now().Add(max)
	buf := make([]byte, 4096)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return
		}
		var set unix.FdSet
		set.Set(fd)
		tv := unix.NsecToTimeval(int64(min(quiet, left)))
		n, err := unix.Select(fd+1, &set, nil, nil, &tv)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || n == 0 {
			return
		}
		got, err := unix.Read(fd, buf)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || got <= 0 {
			return
		}
	}
}

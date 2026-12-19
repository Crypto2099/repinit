//go:build linux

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
// term.ReadPassword.
func readSecretLine(fd int) ([]byte, error) {
	old, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return term.ReadPassword(fd)
	}
	nt := *old
	nt.Lflag &^= unix.ECHO
	nt.Lflag |= unix.ICANON | unix.ISIG
	nt.Iflag |= unix.ICRNL
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &nt); err != nil {
		return term.ReadPassword(fd)
	}
	defer unix.IoctlSetTermios(fd, unix.TCSETS, old)
	line, err := readRawLine(fd)
	drainInput(fd, drainQuiet, drainMax)
	unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH)
	return line, err
}

// readRawLine reads bytes one at a time up to a newline, so nothing past
// the first line is taken from the kernel's queue. Carriage returns are
// dropped, as term.ReadPassword does.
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
		default:
			line = append(line, one[0])
		}
	}
}

// drainInput reads and drops what arrives on fd until it has been quiet for
// quiet or max has passed. It stops at once if the descriptor reports an
// error or a hang-up.
func drainInput(fd int, quiet, max time.Duration) {
	deadline := time.Now().Add(max)
	buf := make([]byte, 4096)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return
		}
		wait := min(quiet, left)
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, int(wait.Milliseconds()))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || n == 0 {
			return
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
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

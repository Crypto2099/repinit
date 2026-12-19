package wizard

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"

	"golang.org/x/term"
)

// UI asks questions one at a time on a terminal. When input is not a
// terminal (a pipe, or a test), secrets are read as plain lines.
type UI struct {
	in    *bufio.Reader
	out   io.Writer
	inFd  int
	isTTY bool
	// mu keeps whole lines apart when workers print, such as a note that
	// a service asked to slow down.
	mu sync.Mutex
}

// NewUI returns a UI on the given input and output.
func NewUI(in *os.File, out io.Writer) *UI {
	fd := int(in.Fd())
	return &UI{in: bufio.NewReader(in), out: out, inFd: fd, isTTY: term.IsTerminal(fd)}
}

// NewTestUI returns a UI that reads lines from r.
func NewTestUI(r io.Reader, out io.Writer) *UI {
	return &UI{in: bufio.NewReader(r), out: out, inFd: -1}
}

// Interactive reports whether input comes from a terminal.
func (u *UI) Interactive() bool { return u.isTTY }

// Say prints a line.
func (u *UI) Say(format string, a ...any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	fmt.Fprintf(u.out, format+"\n", a...)
}

// Blank prints an empty line.
func (u *UI) Blank() { fmt.Fprintln(u.out) }

// Heading prints a step heading.
func (u *UI) Heading(s string) {
	fmt.Fprintf(u.out, "\n%s\n%s\n", s, strings.Repeat("=", len(s)))
}

func (u *UI) readLine() (string, error) {
	s, err := u.in.ReadString('\n')
	if err != nil && (err != io.EOF || s == "") {
		return "", err
	}
	return strings.TrimSpace(s), nil
}

// Ask prints a prompt and returns the answer, or def if the answer is empty.
func (u *UI) Ask(prompt, def string) (string, error) {
	if def != "" {
		fmt.Fprintf(u.out, "%s [%s]: ", prompt, def)
	} else {
		fmt.Fprintf(u.out, "%s: ", prompt)
	}
	s, err := u.readLine()
	if err != nil {
		return "", err
	}
	if s == "" {
		return def, nil
	}
	return s, nil
}

// YesNo asks a yes or no question.
func (u *UI) YesNo(prompt string, def bool) (bool, error) {
	hint := "y/N"
	if def {
		hint = "Y/n"
	}
	for {
		fmt.Fprintf(u.out, "%s [%s]: ", prompt, hint)
		s, err := u.readLine()
		if err != nil {
			return false, err
		}
		switch strings.ToLower(s) {
		case "":
			return def, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
		u.Say("Please type y for yes or n for no.")
	}
}

// Confirm asks a yes or no question that has no default: an empty line asks
// again, so that the Enter which ends a paste cannot answer it.
func (u *UI) Confirm(prompt string) (bool, error) {
	for {
		fmt.Fprintf(u.out, "%s [y/n]: ", prompt)
		s, err := u.readLine()
		if err != nil {
			return false, err
		}
		switch strings.ToLower(s) {
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
		u.Say("Please type y for yes or n for no.")
	}
}

// Secret reads a line without showing it on screen. Some terminals, such as
// Git Bash on Windows, do not let a program hide typing; the user is told
// before typing rather than finding out after.
//
// Ctrl-C while typing would otherwise exit with echo still off, leaving the
// user's terminal not showing anything they type, so the terminal state is
// restored before exiting.
func (u *UI) Secret(prompt string) (string, error) {
	return u.secret(prompt, term.ReadPassword)
}

// secret is Secret with the terminal read passed in, so that SecretLine
// shares its prompt, its Ctrl-C handling and its plain reading off a terminal.
func (u *UI) secret(prompt string, read func(fd int) ([]byte, error)) (string, error) {
	if !u.isTTY {
		if u.inFd >= 0 {
			u.Say("(This window cannot hide what you type, so it will be visible on screen.)")
		}
		fmt.Fprintf(u.out, "%s: ", prompt)
		return u.readLine()
	}
	fmt.Fprintf(u.out, "%s: ", prompt)
	state, err := term.GetState(u.inFd)
	if err != nil {
		return "", err
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	done := make(chan struct{})
	go func() {
		select {
		case <-sig:
			term.Restore(u.inFd, state)
			fmt.Fprintln(u.out)
			os.Exit(130)
		case <-done:
		}
	}()
	b, err := read(u.inFd)
	signal.Stop(sig)
	close(done)
	fmt.Fprintln(u.out)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// WaitEnter waits for the user to press Enter.
func (u *UI) WaitEnter(prompt string) {
	fmt.Fprintf(u.out, "\n%s", prompt)
	u.readLine()
}

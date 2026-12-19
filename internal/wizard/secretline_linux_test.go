//go:build linux

package wizard

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// openPty returns the master and slave ends of a new pseudo-terminal, or
// skips the test when the system has none.
func openPty(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no /dev/ptmx: %v", err)
	}
	t.Cleanup(func() { m.Close() })
	if err := unix.IoctlSetPointerInt(int(m.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Skipf("unlockpt: %v", err)
	}
	n, err := unix.IoctlGetInt(int(m.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Skipf("ptsname: %v", err)
	}
	s, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("open slave: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return m, s
}

// shown returns what the master side has to read so far, waiting quietly
// for anything the terminal echoed.
func shown(t *testing.T, m *os.File) string {
	t.Helper()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		fds := []unix.PollFd{{Fd: int32(m.Fd()), Events: unix.POLLIN}}
		n, _ := unix.Poll(fds, 200)
		if n <= 0 {
			return sb.String()
		}
		got, err := unix.Read(int(m.Fd()), buf)
		if err != nil || got <= 0 {
			return sb.String()
		}
		sb.Write(buf[:got])
	}
}

func pending(t *testing.T, fd int) bool {
	t.Helper()
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, _ := unix.Poll(fds, 100)
	return n > 0
}

// A multi-line paste, the rest of which arrives late, gives the first
// line, shows nothing, leaves nothing queued, and leaves echo as it was.
func TestReadSecretLineOnAPtyDiscardsTheRestOfAPaste(t *testing.T) {
	m, s := openPty(t)
	fd := int(s.Fd())
	before, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	if before.Lflag&unix.ECHO == 0 {
		t.Fatal("a new pty should start with echo on")
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		m.WriteString("addr1first\r")
		m.WriteString("word2 word3\rword4\r")
		time.Sleep(80 * time.Millisecond)
		m.WriteString("late5 late6\rlate7\r")
	}()
	type res struct {
		b   []byte
		err error
	}
	ch := make(chan res, 1)
	go func() { b, err := readSecretLine(fd); ch <- res{b, err} }()
	var r res
	select {
	case r = <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("readSecretLine did not return")
	}
	if r.err != nil || string(r.b) != "addr1first" {
		t.Fatalf("got %q, %v", r.b, r.err)
	}
	if out := shown(t, m); strings.Contains(out, "addr1") || strings.Contains(out, "word") || strings.Contains(out, "late") {
		t.Errorf("the terminal echoed the paste: %q", out)
	}
	if pending(t, fd) {
		t.Error("input was left queued for the next question")
	}
	after, _ := unix.IoctlGetTermios(fd, unix.TCGETS)
	if after.Lflag != before.Lflag || after.Iflag != before.Iflag {
		t.Errorf("settings not restored: lflag %#x -> %#x", before.Lflag, after.Lflag)
	}
}

// Typing one line by hand, with nothing after it, returns at once enough
// (one quiet wait) and with the line.
func TestReadSecretLineOnAPtyTypedLine(t *testing.T) {
	m, s := openPty(t)
	go func() {
		time.Sleep(100 * time.Millisecond)
		m.WriteString("stake1typed\n")
	}()
	start := time.Now()
	b, err := readSecretLine(int(s.Fd()))
	if err != nil || string(b) != "stake1typed" {
		t.Fatalf("got %q, %v", b, err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
	if out := shown(t, m); strings.Contains(out, "stake1") {
		t.Errorf("echoed: %q", out)
	}
}

// A paste that never stops is cut off at the limit.
func TestDrainInputStopsAtTheLimit(t *testing.T) {
	m, s := openPty(t)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				m.WriteString("x\r")
			}
		}
	}()
	start := time.Now()
	drainInput(int(s.Fd()), 150*time.Millisecond, 400*time.Millisecond)
	if d := time.Since(start); d < 350*time.Millisecond || d > 2*time.Second {
		t.Errorf("drain took %v, want about 400ms", d)
	}
}

// On a descriptor that is not a terminal the calls fail and the reading
// falls back to term.ReadPassword, which fails there too, without hanging.
func TestReadSecretLineOnAPipeFallsBack(t *testing.T) {
	r, w, _ := os.Pipe()
	defer r.Close()
	defer w.Close()
	if _, err := readSecretLine(int(r.Fd())); err == nil {
		t.Error("expected an error on a pipe")
	}
}

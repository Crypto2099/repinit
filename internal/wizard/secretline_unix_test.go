//go:build linux || darwin

package wizard

import (
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// shown returns what the master side has to read so far, waiting quietly
// for anything the terminal echoed.
func shown(t *testing.T, m *os.File) string {
	t.Helper()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		if !readable(int(m.Fd()), 200*time.Millisecond) {
			return sb.String()
		}
		got, err := unix.Read(int(m.Fd()), buf)
		if err != nil || got <= 0 {
			return sb.String()
		}
		sb.Write(buf[:got])
	}
}

// readable reports whether fd has something to read within d.
func readable(fd int, d time.Duration) bool {
	var set unix.FdSet
	set.Set(fd)
	tv := unix.NsecToTimeval(int64(d))
	n, _ := unix.Select(fd+1, &set, nil, nil, &tv)
	return n > 0
}

// shownWithProbe is shown after the slave side writes a marker, and fails
// if the marker does not come through: a check that nothing was echoed
// means nothing unless the master side can be read at all.
func shownWithProbe(t *testing.T, m, s *os.File) string {
	t.Helper()
	s.WriteString("probe-visible\n")
	out := shown(t, m)
	if !strings.Contains(out, "probe-visible") {
		t.Fatalf("the master side did not show the probe, so an empty echo proves nothing: %q", out)
	}
	return out
}

func pending(t *testing.T, fd int) bool {
	t.Helper()
	return readable(fd, 100*time.Millisecond)
}

// A multi-line paste, the rest of which arrives late, gives the first
// line, shows nothing, leaves nothing queued, and leaves echo as it was.
func TestReadSecretLineOnAPtyDiscardsTheRestOfAPaste(t *testing.T) {
	m, s := openPty(t)
	fd := int(s.Fd())
	before, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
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
		time.Sleep(35 * time.Millisecond)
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
	if out := shownWithProbe(t, m, s); strings.Contains(out, "addr1") || strings.Contains(out, "word") || strings.Contains(out, "late") {
		t.Errorf("the terminal echoed the paste: %q", out)
	}
	if pending(t, fd) {
		t.Error("input was left queued for the next question")
	}
	after, _ := unix.IoctlGetTermios(fd, ioctlGetTermios)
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
	if out := shownWithProbe(t, m, s); strings.Contains(out, "stake1") {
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

// A phrase copied without its final line break leaves a partial line in the
// terminal's queue, which no wait for readable input can see: only the
// flush removes it. The line typed next must arrive alone.
func TestReadSecretLineOnAPtyFlushesAPasteWithNoFinalNewline(t *testing.T) {
	m, s := openPty(t)
	fd := int(s.Fd())
	go func() {
		time.Sleep(200 * time.Millisecond)
		m.WriteString("addr1first\rword2\rword3")
	}()
	b, err := readSecretLine(fd)
	if err != nil || string(b) != "addr1first" {
		t.Fatalf("got %q, %v", b, err)
	}
	m.WriteString("typed\r")
	next, err := readSecretLine(fd)
	if err != nil || string(next) != "typed" {
		t.Fatalf("the next line arrived as %q, %v; the partial last line was not flushed", next, err)
	}
}

// ^H and DEL remove the byte before them, as term.ReadPassword does for ^H.
func TestReadSecretLineBackspace(t *testing.T) {
	m, s := openPty(t)
	go func() {
		time.Sleep(100 * time.Millisecond)
		m.WriteString("abcZ\bd\r")
	}()
	b, err := readSecretLine(int(s.Fd()))
	if err != nil || string(b) != "abcd" {
		t.Fatalf("got %q, %v", b, err)
	}
}

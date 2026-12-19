// Package netutil holds small HTTP helpers shared by the source clients.
package netutil

import (
	"context"
	"io"
	"strings"
	"sync"
	"time"
	"unicode"
)

// IdleTimeout returns a context that is cancelled when Touch has not been
// called for d. It bounds how long a request may sit with no progress,
// without limiting how long a large download that keeps moving may take.
type IdleTimeout struct {
	d      time.Duration
	timer  *time.Timer
	cancel context.CancelFunc
	mu     sync.Mutex
	fired  bool
}

// WithIdleTimeout derives a context from parent that is cancelled after d
// without a call to Touch. Call Stop when done.
func WithIdleTimeout(parent context.Context, d time.Duration) (context.Context, *IdleTimeout) {
	ctx, cancel := context.WithCancel(parent)
	it := &IdleTimeout{d: d, cancel: cancel}
	it.timer = time.AfterFunc(d, func() {
		it.mu.Lock()
		it.fired = true
		it.mu.Unlock()
		cancel()
	})
	return ctx, it
}

// Touch records progress and restarts the idle clock.
func (it *IdleTimeout) Touch() { it.timer.Reset(it.d) }

// Fired reports whether the context was cancelled for being idle.
func (it *IdleTimeout) Fired() bool {
	it.mu.Lock()
	defer it.mu.Unlock()
	return it.fired
}

// Stop releases the timer and the context.
func (it *IdleTimeout) Stop() {
	it.timer.Stop()
	it.cancel()
}

// Reader wraps r so every successful read calls Touch.
func (it *IdleTimeout) Reader(r io.Reader) io.Reader {
	return &touchReader{r: r, it: it}
}

type touchReader struct {
	r  io.Reader
	it *IdleTimeout
}

func (t *touchReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.it.Touch()
	}
	return n, err
}

// Snippet reads up to n bytes of a response body for an error message,
// cleaned for printing.
func Snippet(r io.Reader, n int64) string {
	b, _ := io.ReadAll(io.LimitReader(r, n))
	s := string(b)
	for i, c := range s {
		if c == '\n' || c == '\r' {
			s = s[:i]
			break
		}
	}
	return Clean(s, int(n))
}

// Clean makes text from a remote service safe to print and store. Control
// characters (C0, DEL and C1, including the escape that starts terminal
// control sequences) and the line and paragraph separators (Unicode
// categories Zl and Zp) become spaces. Format characters (category Cf, such
// as the bidirectional overrides U+202E and U+2066 and the zero-width space
// U+200B) are dropped, because they can reorder or hide the text around them
// when it is shown. The result is cut to n runes.
func Clean(s string, n int) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if len(out) >= n {
			out = append(out, '…')
			break
		}
		switch {
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || unicode.In(r, unicode.Zl, unicode.Zp):
			r = ' '
		case unicode.Is(unicode.Cf, r):
			continue
		}
		out = append(out, r)
	}
	return strings.TrimSpace(string(out))
}

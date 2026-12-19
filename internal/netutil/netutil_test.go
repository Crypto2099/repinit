package netutil

import (
	"strings"
	"testing"
)

func TestClean(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain text", "plain text"},
		{"red \x1b[31mtext", "red  [31mtext"},
		{"tab\tand\nnew line\r", "tab and new line"},
		{"del\x7f and c1\u009b", "del  and c1"},
		// Bidirectional overrides and isolates, the zero-width space and the
		// byte order mark are dropped.
		{"abc\u202edcba", "abcdcba"},
		{"x\u2066y\u2069z", "xyz"},
		{"zero\u200bwidth\ufeff", "zerowidth"},
		{"soft\u00adhyphen", "softhyphen"},
		// Line and paragraph separators become spaces.
		{"one\u2028two\u2029three", "one two three"},
		// Ordinary non-ASCII text is kept.
		{"caf\u00e9 \u65e5\u672c \u2713", "caf\u00e9 \u65e5\u672c \u2713"},
		// Invalid UTF-8 becomes the replacement character.
		{"bad\xffbyte", "bad\ufffdbyte"},
		{"  padded  ", "padded"},
	}
	for _, c := range cases {
		if got := Clean(c.in, 100); got != c.want {
			t.Errorf("Clean(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if got := Clean(strings.Repeat("a", 10), 4); got != "aaaa\u2026" {
		t.Errorf("cut: %q", got)
	}
	// Dropped characters do not count toward the length.
	if got := Clean("\u202e\u202e\u202eabcd", 4); got != "abcd" {
		t.Errorf("cut after dropping: %q", got)
	}
}

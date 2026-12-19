package wizard

import (
	"strings"
	"testing"
)

// Off a terminal SecretLine reads one plain line, as Secret does, and
// leaves the following lines for the next question.
func TestSecretLineOffATerminalReadsOneLine(t *testing.T) {
	var out strings.Builder
	u := NewTestUI(strings.NewReader("  addr1first  \nsecond\nthird\n"), &out)
	got, err := u.SecretLine("Address or policy ID")
	if err != nil || got != "addr1first" {
		t.Fatalf("SecretLine = %q, %v", got, err)
	}
	next, err := u.Ask("Next", "")
	if err != nil || next != "second" {
		t.Fatalf("the next question read %q, %v; the second line should be left for it", next, err)
	}
	if !strings.HasPrefix(out.String(), "Address or policy ID: ") {
		t.Errorf("prompt missing: %q", out.String())
	}
}

func TestSecretLineOffATerminalEndOfInput(t *testing.T) {
	u := NewTestUI(strings.NewReader(""), &strings.Builder{})
	if _, err := u.SecretLine("x"); err == nil {
		t.Fatal("end of input should be an error")
	}
}

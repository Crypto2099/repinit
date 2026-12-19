package wizard

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

var promptCheckPolicy = regexp.MustCompile(`^[0-9a-fA-F]{56}$`)

// TestPromptCheck is not a test. It is the program that the pseudo-terminal
// check on Linux and the user's check on Windows run on a real console: set
// REPINIT_PROMPTCHECK to "address" or "secret" and run the test binary with
// -test.run '^TestPromptCheck$'. Without the variable it skips. It reads from
// the real terminal and never shows what it read.
func TestPromptCheck(t *testing.T) {
	mode := os.Getenv("REPINIT_PROMPTCHECK")
	if mode == "" {
		t.Skip("set REPINIT_PROMPTCHECK=address or secret to run on a console")
	}
	u := NewUI(os.Stdin, os.Stdout)
	if !u.Interactive() {
		t.Fatal("standard input is not a terminal")
	}
	switch mode {
	case "address":
		for try := 1; try <= 3; try++ {
			s, err := u.SecretLine("Address or policy ID")
			if err != nil {
				u.Say("RESULT read error")
				return
			}
			if !(strings.HasPrefix(s, "addr1") || strings.HasPrefix(s, "stake1") || promptCheckPolicy.MatchString(s)) || strings.ContainsAny(s, " \t") {
				u.Say("RESULT refused (try %d): that is not an address or a policy ID", try)
				continue
			}
			u.Say("RESULT accepted %s...%s (%d characters)", s[:6], s[len(s)-4:], len(s))
			for {
				a, err := u.Ask("Go ahead? [Y/n]", "")
				if err != nil {
					u.Say("RESULT read error")
					return
				}
				switch strings.ToLower(a) {
				case "y", "yes":
					u.Say("RESULT answered yes")
					return
				case "n", "no":
					u.Say("RESULT answered no")
					return
				case "":
					u.Say("RESULT empty line, asking again")
				default:
					u.Say("RESULT unclear answer, asking again")
				}
			}
		}
		u.Say("RESULT three tries used")
	case "secret":
		for i := 1; i <= 3; i++ {
			s, err := u.Secret("Pinata JWT (or press Enter to skip)")
			if err != nil {
				u.Say("RESULT read error")
				return
			}
			label, rest, ok := pinataLabel(s)
			taken := (ok && label == "jwt" && looksLikeJWT(rest)) || (!ok && looksLikeJWT(s))
			u.Say("RESULT line %d: labelled=%v jwt_taken=%v length=%d", i, ok, taken, len(s))
		}
	default:
		t.Fatalf("unknown mode %q", mode)
	}
}

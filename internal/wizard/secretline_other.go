//go:build !linux && !windows

package wizard

import "golang.org/x/term"

// readSecretLine on macOS and other systems reads as Secret does and
// discards nothing: the terminal code is not run on a Mac by anyone here, so
// the rest of a multi-line paste meets the next question, which does not
// treat it as an answer to anything it asks.
func readSecretLine(fd int) ([]byte, error) { return term.ReadPassword(fd) }

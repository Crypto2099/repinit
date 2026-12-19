//go:build !linux && !darwin && !windows

package wizard

import "golang.org/x/term"

// readSecretLine on other systems reads as Secret does and discards nothing.
func readSecretLine(fd int) ([]byte, error) { return term.ReadPassword(fd) }

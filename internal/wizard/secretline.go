package wizard

// SecretLine reads one line without showing it, like Secret, and then
// discards whatever else arrived with it, so that the rest of a multi-line
// paste is neither echoed nor taken as the answer to a later question. It
// is used by the wallet address prompt only: the other hidden prompts keep
// Secret's reading, because Pinata's copy-all paste is three lines that
// arrive one prompt at a time.
//
// How the rest is discarded depends on the system, see readSecretLine in
// secretline_unix.go (Linux and macOS), secretline_windows.go and secretline_other.go. If the
// terminal calls fail, the line is read as Secret reads it. Off a terminal
// (a pipe, a test) one plain line is read and nothing is discarded.
func (u *UI) SecretLine(prompt string) (string, error) {
	return u.secret(prompt, readSecretLine)
}

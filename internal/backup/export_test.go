package backup

import "github.com/crypto2099/repinit/internal/carfile"

// SetSpoolFactory makes the stage's scratch spools with make, and returns
// what restores the real ones.
func SetSpoolFactory(make func(dir string) (*carfile.Store, error)) (restore func()) {
	old := newSpool
	newSpool = make
	return func() { newSpool = old }
}

package carfile

import (
	"os"

	"github.com/ipfs/go-cid"
)

// Walker finds, in a DAG that is only partly held, the first block that is
// missing, and goes on from where it stopped each time it is asked again.
// Blocks are only ever added to a store, so everything the walk has passed
// stays held: a node already read is not read again, however many times the
// walk is continued.
type Walker struct {
	src   *Store
	stack []cid.Cid
	seen  map[string]bool
	reads int
}

// NewWalker starts a walk of the DAG under root over src.
func NewWalker(root cid.Cid, src *Store) *Walker {
	return &Walker{src: src, stack: []cid.Cid{root}, seen: map[string]bool{}}
}

// Reads is the number of blocks the walk has read from the store so far.
func (w *Walker) Reads() int { return w.reads }

// FirstMissing returns the first block, in the order Walk visits them, that
// the store does not hold. Complete is true, with the zero CID, when every
// block of the DAG is held. A block that is held but cannot be decoded is an
// error. Identity blocks count as held.
func (w *Walker) FirstMissing() (missing cid.Cid, complete bool, err error) {
	for len(w.stack) > 0 {
		c := w.stack[len(w.stack)-1]
		if w.seen[c.KeyString()] {
			w.stack = w.stack[:len(w.stack)-1]
			continue
		}
		if !w.src.Has(c) {
			return c, false, nil
		}
		data, err := w.src.Get(c)
		if err != nil {
			return cid.Undef, false, err
		}
		w.reads++
		links, err := Links(c, data)
		if err != nil {
			return cid.Undef, false, err
		}
		w.seen[c.KeyString()] = true
		w.stack = w.stack[:len(w.stack)-1]
		for i := len(links) - 1; i >= 0; i-- {
			w.stack = append(w.stack, links[i])
		}
	}
	return cid.Undef, true, nil
}

// CopyReachable copies into held every block of from that is reachable from
// root, walking over both stores together and passing over a block neither
// holds, so blocks after a gap are still found. Blocks of from that the DAG
// under root does not contain are left behind. It returns the number of
// blocks copied, the number of blocks of the DAG that from held, new to held
// or not, and the store copied into. held may be nil: open is then
// called, once, before the first block is copied, and its store is returned,
// so that a request that brings nothing of the DAG costs no file. A block
// goes into held only through Put, which checks it against its CID.
func CopyReachable(root cid.Cid, from, held *Store, open func() (*Store, error)) (*Store, int, int, error) {
	copied, found := 0, 0
	seen := map[string]bool{}
	stack := []cid.Cid{root}
	for len(stack) > 0 {
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[c.KeyString()] {
			continue
		}
		seen[c.KeyString()] = true
		var data []byte
		var err error
		switch {
		case held != nil && held.Has(c):
			if from.Has(c) && !isIdentity(c) {
				found++
			}
			data, err = held.Get(c)
		case from.Has(c):
			if !isIdentity(c) {
				found++
			}
			data, err = from.Get(c)
			if err == nil && !isIdentity(c) {
				if held == nil {
					if held, err = open(); err != nil {
						return nil, copied, found, err
					}
				}
				if err = held.Put(c, data); err == nil {
					copied++
				}
			}
		default:
			continue // missing from both: the DAG goes on past it
		}
		if err != nil {
			return held, copied, found, err
		}
		links, err := Links(c, data)
		if err != nil {
			return held, copied, found, err
		}
		for i := len(links) - 1; i >= 0; i-- {
			stack = append(stack, links[i])
		}
	}
	return held, copied, found, nil
}

// NewSpoolOnFile makes a spool of an already open file, which Close closes
// and leaves in place. It is for tests that need writes to fail.
func NewSpoolOnFile(f *os.File) *Store {
	return &Store{f: f, temp: true, keep: true, index: map[string]span{}}
}

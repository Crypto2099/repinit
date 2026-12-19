package restore_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/restore"
)

// scripted is a destination that refuses the CIDs it is told to, and, like
// Pinata's, stops the run at the third refusal in a row.
type scripted struct {
	mu sync.Mutex
	// refuse is how many more times to refuse each CID; -1 is always.
	refuse map[string]int
	pinned map[string]bool
	order  []string
	inRow  int
}

func newScripted() *scripted {
	return &scripted{refuse: map[string]int{}, pinned: map[string]bool{}}
}

func (s *scripted) ID() string      { return "scripted" }
func (s *scripted) Kind() string    { return "scripted" }
func (s *scripted) Address() string { return "test" }

func (s *scripted) Put(_ context.Context, c cid.Cid, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order = append(s.order, c.String())
	if n := s.refuse[c.String()]; n != 0 {
		if n > 0 {
			s.refuse[c.String()] = n - 1
		}
		s.inRow++
		err := errors.New("refused")
		if s.inRow >= 3 {
			return &restore.StopAfterError{Err: err, Note: "three in a row"}
		}
		return err
	}
	s.inRow = 0
	s.pinned[c.String()] = true
	return nil
}

func (s *scripted) Check(context.Context, cid.Cid, string, int64) (carfile.Stats, error) {
	return carfile.Stats{Blocks: 1}, nil
}

func (s *scripted) Pinned(_ context.Context, c cid.Cid) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pinned[c.String()], nil
}

func (s *scripted) Probe(context.Context) error { return nil }
func (s *scripted) Fatal(error) bool            { return false }

func (s *scripted) tried() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.order)
	s.order = nil
	return out
}

func runScripted(t *testing.T, f *folder, d *scripted) restore.Result {
	t.Helper()
	// The count of refusals in a row starts again with each run.
	d.mu.Lock()
	d.inRow = 0
	d.mu.Unlock()
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: d, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// Three files refused on every run at the head of the order stop the
// first run, but on the next run the files never tried go first and are
// pinned, and a file refused once, behind the three, is tried again.
func TestFilesThatFailEveryRunGoLastAndOldestFirst(t *testing.T) {
	f := newFolder(t, "pinned", "pinned", "pinned", "pinned", "pinned")
	a, b, c, once, fine := f.cids[0], f.cids[1], f.cids[2], f.cids[3], f.cids[4]
	d := newScripted()
	d.refuse[a], d.refuse[b], d.refuse[c], d.refuse[once] = -1, -1, -1, 1

	res := runScripted(t, f, d)
	var last *restore.StopAfterError
	if !errors.As(res.Stopped, &last) || res.Failed != 3 || res.Remaining != 2 {
		t.Fatalf("first run %+v", res)
	}
	if got := d.tried(); !slices.Equal(got, []string{a, b, c}) {
		t.Fatalf("first run tried %v", got)
	}

	res = runScripted(t, f, d)
	if got := d.tried(); !slices.Equal(got, []string{once, fine, a, b, c}) {
		t.Fatalf("second run tried %v", got)
	}
	if r := f.restore(fine, "scripted"); r == nil || r.Status != manifest.RestoreOK {
		t.Fatalf("the file behind the refused ones was not pinned on the second run: %+v", r)
	}

	res = runScripted(t, f, d)
	// The file refused once failed before the three did on the second
	// run, so its attempt is the oldest and it goes first.
	if got := d.tried(); !slices.Equal(got, []string{once, a, b, c}) {
		t.Fatalf("third run tried %v", got)
	}
	if r := f.restore(once, "scripted"); r == nil || r.Status != manifest.RestoreOK {
		t.Fatalf("the file refused once was not pinned on the third run: %+v", r)
	}
	if res.StillPinned != 1 {
		t.Fatalf("third run %+v", res)
	}
}

// Pins found lost go after the files never tried, and before those whose
// own attempt failed, whether this run or an earlier one found them lost.
func TestLostPinsGoBetweenNewAndFailedFiles(t *testing.T) {
	f := newFolder(t, "pinned", "pinned", "pinned", "pinned", "queued")
	failed, lostNow, lostBefore, fresh, freshQueued := f.cids[0], f.cids[1], f.cids[2], f.cids[3], f.cids[4]
	d := newScripted()
	f.m.Update(func(m *manifest.Manifest) error {
		set := func(c string, r *manifest.Restore) {
			p := m.Get(c)
			p.Restores = map[string]*manifest.Restore{"scripted": r}
		}
		set(failed, &manifest.Restore{Status: manifest.RestoreFailed, Error: "refused"})
		set(lostNow, &manifest.Restore{Status: manifest.RestoreOK})
		set(lostBefore, &manifest.Restore{Status: manifest.RestoreFailed, Reason: manifest.ReasonLost, Error: "lost"})
		return nil
	})
	res := runScripted(t, f, d)
	if res.Lost != 1 || res.Pinned != 5 {
		t.Fatalf("result %+v", res)
	}
	want := []string{fresh, freshQueued, lostNow, lostBefore, failed}
	if got := d.tried(); !slices.Equal(got, want) {
		t.Fatalf("tried %v, want %v", got, want)
	}
	if p := restore.Pending(f.m, "scripted", restore.Config{}); len(p) != 0 {
		t.Fatalf("pending after the run: %+v", p)
	}
}

// The confirm pass marks a pin it finds lost, so that a run that only
// asks leaves it for the next run's lost group.
func TestConfirmOnlyMarksLostPins(t *testing.T) {
	f := newFolder(t, "pinned", "pinned")
	f.m.Update(func(m *manifest.Manifest) error {
		for _, c := range f.cids {
			m.Get(c).Restores = map[string]*manifest.Restore{"scripted": {Status: manifest.RestoreOK}}
		}
		return nil
	})
	d := newScripted()
	d.pinned[f.cids[1]] = true
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: d, ConfirmOnly: true})
	if err != nil || res.Lost != 1 || res.StillPinned != 1 {
		t.Fatalf("result %+v, %v", res, err)
	}
	r := f.restore(f.cids[0], "scripted")
	if r.Status != manifest.RestoreFailed || r.Reason != manifest.ReasonLost {
		t.Fatalf("record %+v", r)
	}
	p := restore.Pending(f.m, "scripted", restore.Config{})
	if len(p) != 1 || p[0].CID != f.cids[0] {
		t.Fatalf("pending %+v", p)
	}
}

// With Recheck, a CID left out that an earlier run pinned is asked about
// by the run that only asks, and recorded as lost if the destination no
// longer has it; nothing is sent for it either way.
func TestRecheckStillAsksAboutAPinLeftOut(t *testing.T) {
	f := newFolder(t, "pinned", "pinned")
	left, other := f.cids[0], f.cids[1]
	f.m.Update(func(m *manifest.Manifest) error {
		for _, c := range f.cids {
			m.Get(c).Restores = map[string]*manifest.Restore{"scripted": {Status: manifest.RestoreOK}}
		}
		return nil
	})
	d := newScripted()
	d.pinned[other] = true
	leave := map[string]*restore.NotSentError{left: {Reason: manifest.NotSentUserChoice, Text: "not sent: you chose"}}
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: d, ConfirmOnly: true, Recheck: true, Leave: leave})
	if err != nil || res.Lost != 1 || res.StillPinned != 0 {
		t.Fatalf("asking run %+v, %v", res, err)
	}
	if r := f.restore(left, "scripted"); r.Status != manifest.RestoreFailed {
		t.Fatalf("left-out pin still recorded %+v", r)
	}
	res, err = restore.Run(context.Background(), f.m, restore.Config{Dest: d, Recheck: true, SkipConfirm: true, Leave: leave})
	if err != nil || res.Pinned != 1 || res.NotSent != 1 {
		t.Fatalf("main run %+v, %v", res, err)
	}
	if got := d.tried(); !slices.Equal(got, []string{other}) {
		t.Fatalf("sent %v", got)
	}
}

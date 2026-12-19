package restore_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/restore"
)

// overlapping is a destination whose answers for some CIDs arrive only as
// the run stops: one an answer about the CID, one a request the stop
// cancelled. A third CID's answer ends a run of failures in a row once the
// other two are under way.
type overlapping struct {
	answer, cancelled, last string

	mu      sync.Mutex
	started int
	both    chan struct{}
	tried   map[string]bool
}

func (o *overlapping) ID() string      { return "overlapping" }
func (o *overlapping) Kind() string    { return "overlapping" }
func (o *overlapping) Address() string { return "test" }

func (o *overlapping) Put(ctx context.Context, c cid.Cid, _ string) error {
	o.mu.Lock()
	o.tried[c.String()] = true
	switch c.String() {
	case o.answer, o.cancelled:
		if o.started++; o.started == 2 {
			close(o.both)
		}
	}
	o.mu.Unlock()
	switch c.String() {
	case o.answer:
		<-ctx.Done()
		return restore.AnswerFailure("Pinata did not accept the upload: it answered HTTP 400, bad file")
	case o.cancelled:
		<-ctx.Done()
		return fmt.Errorf("sending it: %w", ctx.Err())
	case o.last:
		<-o.both
		return &restore.StopAfterError{Err: errors.New("refused"), Note: "three in a row"}
	}
	return errors.New("not expected")
}

func (o *overlapping) Check(context.Context, cid.Cid, string, int64) (carfile.Stats, error) {
	return carfile.Stats{Blocks: 1}, nil
}
func (o *overlapping) Pinned(context.Context, cid.Cid) (bool, error) { return false, nil }
func (o *overlapping) Probe(context.Context) error                   { return nil }
func (o *overlapping) Fatal(error) bool                              { return false }

// An answer about a CID that arrives while the run is stopping is still
// recorded, because the stop cannot have caused it; a request the stop
// cancelled is not, and no CID after the stop is tried.
func TestAnswersThatOverlapTheStopAreRecorded(t *testing.T) {
	f := newFolder(t, "pinned", "pinned", "pinned", "pinned", "pinned")
	o := &overlapping{answer: f.cids[0], cancelled: f.cids[1], last: f.cids[2],
		both: make(chan struct{}), tried: map[string]bool{}}
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: o, Concurrency: 3})
	if err != nil {
		t.Fatal(err)
	}
	var last *restore.StopAfterError
	if !errors.As(res.Stopped, &last) || res.Failed != 2 {
		t.Fatalf("result %+v", res)
	}
	if r := f.restore(o.answer, "overlapping"); r == nil || r.Status != manifest.RestoreFailed {
		t.Fatalf("the answer that came as the run stopped was not recorded: %+v", r)
	}
	if r := f.restore(o.last, "overlapping"); r == nil || r.Status != manifest.RestoreFailed {
		t.Fatalf("the answer that stopped the run was not recorded: %+v", r)
	}
	if r := f.restore(o.cancelled, "overlapping"); r != nil {
		t.Fatalf("a request the stop cancelled was recorded: %+v", r)
	}
	for _, c := range f.cids[3:] {
		if o.tried[c] {
			t.Fatalf("%s was tried after the stop", c)
		}
	}
}

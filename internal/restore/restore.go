// Package restore is the stage that pins each verified backup at a
// destination, and the check that follows it: a CID counts as pinned there
// only once the destination reports the pin and the content has been read
// back from it and verified block by block.
//
// The backups are only read. Nothing here changes or deletes a CAR.
package restore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/netutil"
)

// Destination is somewhere the backups can be pinned.
type Destination interface {
	// ID identifies the destination across runs; it holds no secret.
	ID() string
	Kind() string
	// Address is where the destination is reached now; it holds no secret.
	Address() string
	// Put sends the verified CAR at carPath and has the destination pin c.
	Put(ctx context.Context, c cid.Cid, carPath string) error
	// Check confirms c is pinned, reads it back, verifies every block and
	// proves the DAG complete. limit, if not zero, caps the bytes accepted.
	Check(ctx context.Context, c cid.Cid, tmpDir string, limit int64) (carfile.Stats, error)
	// Pinned asks whether c is still pinned there, without reading it.
	Pinned(ctx context.Context, c cid.Cid) (bool, error)
	// Probe checks that the destination still answers at all.
	Probe(ctx context.Context) error
	// Fatal reports whether err means every further CID would fail the same
	// way, such as an unreachable destination, refused credentials or a
	// full disk there.
	Fatal(err error) bool
}

// probeTimer is a Destination whose Probe needs longer than a node on the
// local network, such as a service whose calls are retried when it is busy.
type probeTimer interface {
	ProbeTimeout() time.Duration
}

// Config controls a restore run.
type Config struct {
	Dest        Destination
	Concurrency int
	// Recheck pins and checks again CIDs already recorded as pinned there,
	// instead of only asking whether they are still pinned.
	Recheck bool
	// ConfirmOnly asks about CIDs recorded as pinned there and records the
	// ones the destination no longer has, without pinning anything.
	ConfirmOnly bool
	// SkipConfirm leaves CIDs recorded as pinned there alone, for a run
	// that follows a ConfirmOnly run.
	SkipConfirm bool
	// OnEvent, if set, is called for progress. Calls are serialized.
	OnEvent func(Event)
}

// EventKind says what an Event reports.
type EventKind int

const (
	EvPinned EventKind = iota
	EvFailed
)

// Event reports progress of the pinning pass.
type Event struct {
	Kind  EventKind
	Done  int // CIDs finished so far
	Total int // CIDs to pin in this run
	CID   string
	Err   error
}

// Result summarizes a run.
type Result struct {
	Total int // CIDs with a verified backup
	// StillPinned were pinned there by an earlier run, and the destination
	// says they still are.
	StillPinned int
	// Lost were recorded as pinned there, but the destination no longer has
	// the pin; Unconfirmed did not get a clear answer. Both are recorded as
	// failed at once, and unless ConfirmOnly is set they are pinned again in
	// the same run.
	Lost        int
	Unconfirmed int
	Pinned      int // pinned and checked by this run
	Failed      int
	Remaining   int // not finished because the run stopped
	// Stopped is set when the run ended early: the destination could not
	// be used at all, the disk filled, progress could not be saved, or the
	// user interrupted.
	Stopped error
}

// ErrSave wraps a failure to save the manifest.
var ErrSave = errors.New("cannot save progress to the backup folder")

// errBadBackup marks a backup file that failed its check before sending.
var errBadBackup = errors.New("the backup file failed its check, so it was not sent; running the program again backs it up again")

// TmpDir is the scratch folder inside the working folder, shared with the
// backup stage.
const TmpDir = "tmp"

type job struct {
	cid, car string
	limit    int64
}

// Run pins every CID in m that has a verified backup at cfg.Dest, pinned
// pins first. CIDs an earlier run pinned there are only asked about, and
// pinned again if the destination has lost them.
func Run(ctx context.Context, m *manifest.Manifest, cfg Config) (Result, error) {
	var res Result
	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	tmpDir := filepath.Join(m.Dir(), TmpDir)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return res, err
	}
	cleanSpools(tmpDir)
	id := cfg.Dest.ID()
	if err := m.Update(func(m *manifest.Manifest) error {
		m.UseDestination(id, cfg.Dest.Kind(), cfg.Dest.Address())
		return nil
	}); err != nil {
		return res, fmt.Errorf("%w: %v", ErrSave, err)
	}

	var pinned, other, confirm []job
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if p.Backup == nil || p.Backup.Status != manifest.BackupOK {
				continue
			}
			res.Total++
			j := job{cid: p.CID, car: m.AbsPath(p.Backup.CAR), limit: limitFor(p.Backup.Bytes)}
			if r := p.Restores[id]; r != nil && r.Status == manifest.RestoreOK && !cfg.Recheck {
				if !cfg.SkipConfirm {
					confirm = append(confirm, j)
				}
				continue
			}
			if p.State == "pinned" {
				pinned = append(pinned, j)
			} else {
				other = append(other, j)
			}
		}
	})

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r := &runner{m: m, cfg: cfg, id: id, tmpDir: tmpDir, cancel: cancel}

	// Asking is cheap. A pin the destination no longer confirms is recorded
	// as failed straight away, so a run that stops before pinning it again
	// never leaves it counted as pinned, and it goes back on the list.
	var lost []job
	var lostMu sync.Mutex
	var unclear atomic.Int32
	r.pool(ctx, confirm, func(ctx context.Context, j job) {
		ok, err := false, error(nil)
		if c, derr := cid.Decode(j.cid); derr == nil {
			ok, err = cfg.Dest.Pinned(ctx, c)
		}
		var why string
		switch {
		case ctx.Err() != nil:
			// An interrupt during a pause between retries returns the
			// answer that caused the pause, which must not be taken for
			// the reason the run stopped.
			return
		case err != nil && cfg.Dest.Fatal(err):
			r.stop(err)
			return
		case err == nil && ok:
			r.still.Add(1)
			return
		case err == nil:
			why = "an earlier run pinned it, but it is no longer pinned there"
		default:
			unclear.Add(1)
			why = "an earlier run pinned it, but this run could not confirm it: " + err.Error()
		}
		if !r.record(j.cid, &manifest.Restore{Status: manifest.RestoreFailed, Error: netutil.Clean(why, 500), UpdatedAt: time.Now().UTC()}, nil) {
			return
		}
		lostMu.Lock()
		lost = append(lost, j)
		lostMu.Unlock()
	})
	res.StillPinned = int(r.still.Load())
	res.Unconfirmed = int(unclear.Load())
	res.Lost = len(lost) - res.Unconfirmed

	todo := append(append(pinned, other...), lost...)
	if cfg.ConfirmOnly {
		todo = nil
	}
	r.total = len(todo)
	if r.stopped() == nil && ctx.Err() == nil {
		r.pool(ctx, todo, func(ctx context.Context, j job) { r.one(ctx, j) })
	}

	res.Stopped = r.stopped()
	if res.Stopped == nil && ctx.Err() != nil {
		res.Stopped = ctx.Err()
	}
	res.Pinned = int(r.pinned.Load())
	res.Failed = int(r.failed.Load())
	res.Remaining = len(todo) - res.Pinned - res.Failed
	if res.Stopped != nil {
		// CIDs whose confirmation never finished are not known to be pinned.
		res.Remaining += len(confirm) - res.StillPinned - len(lost)
	}
	return res, nil
}

// limitFor bounds what a destination may send back for a backup of the
// given size, so a misbehaving one cannot fill the disk.
func limitFor(bytes int64) int64 {
	if bytes <= 0 {
		return 0
	}
	return max(4*bytes, 256<<20)
}

// cleanSpools removes temporary block stores a crashed run left behind.
func cleanSpools(tmpDir string) {
	matches, _ := filepath.Glob(filepath.Join(tmpDir, "spool-*.tmp"))
	for _, f := range matches {
		os.Remove(f)
	}
}

type runner struct {
	m      *manifest.Manifest
	cfg    Config
	id     string
	tmpDir string
	cancel context.CancelFunc
	total  int
	done   atomic.Int32
	pinned atomic.Int32
	failed atomic.Int32
	still  atomic.Int32

	mu      sync.Mutex
	stopErr error
	emitMu  sync.Mutex
}

func (r *runner) stop(err error) {
	r.mu.Lock()
	if r.stopErr == nil {
		r.stopErr = err
	}
	r.mu.Unlock()
	r.cancel()
}

func (r *runner) stopped() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopErr
}

func (r *runner) emit(e Event) {
	if r.cfg.OnEvent == nil {
		return
	}
	r.emitMu.Lock()
	defer r.emitMu.Unlock()
	r.cfg.OnEvent(e)
}

// pool runs fn over jobs with the configured number of workers, until the
// jobs run out or ctx ends.
func (r *runner) pool(ctx context.Context, jobs []job, fn func(context.Context, job)) {
	ch := make(chan job)
	var wg sync.WaitGroup
	for range r.cfg.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range ch {
				if ctx.Err() == nil {
					fn(ctx, j)
				}
			}
		}()
	}
feed:
	for _, j := range jobs {
		select {
		case ch <- j:
		case <-ctx.Done():
			break feed
		}
	}
	close(ch)
	wg.Wait()
}

// one pins and checks a single CID.
func (r *runner) one(ctx context.Context, j job) {
	stats, err := r.pinAndCheck(ctx, j.cid, j.car, j.limit)
	if err != nil && r.stopping(ctx, err) {
		// Nothing is recorded: the CID was not shown to fail, the run
		// could not go on.
		return
	}
	now := time.Now().UTC()
	rec := &manifest.Restore{UpdatedAt: now}
	if err != nil {
		rec.Status = manifest.RestoreFailed
		rec.Error = netutil.Clean(err.Error(), 500)
	} else {
		rec.Status = manifest.RestoreOK
		rec.Blocks = stats.Blocks
		rec.VerifiedAt = now
	}
	var badBackup *manifest.Backup
	if errors.Is(err, errBadBackup) {
		// The backup is no longer a good copy. Recording that makes the
		// next run's backup stage fetch it again and replace the file with
		// a verified one.
		badBackup = &manifest.Backup{
			Status:    manifest.BackupFailed,
			Attempts:  []manifest.Attempt{{Source: "check of the backup file", Error: rec.Error}},
			UpdatedAt: now,
		}
	}
	if !r.record(j.cid, rec, badBackup) {
		return
	}
	e := Event{Kind: EvPinned, CID: j.cid, Done: int(r.done.Add(1)), Total: r.total}
	if err != nil {
		r.failed.Add(1)
		e.Kind, e.Err = EvFailed, errors.New(rec.Error)
	} else {
		r.pinned.Add(1)
	}
	r.emit(e)
}

// record saves one CID's outcome at the destination, and replaces its
// backup record if backup is not nil. It stops the run and reports false
// if the manifest cannot be saved.
func (r *runner) record(c string, rec *manifest.Restore, backup *manifest.Backup) bool {
	serr := r.m.Update(func(m *manifest.Manifest) error {
		p := m.Get(c)
		if p.Restores == nil {
			p.Restores = map[string]*manifest.Restore{}
		}
		p.Restores[r.id] = rec
		if backup != nil {
			p.Backup = backup
		}
		return nil
	})
	if serr == nil {
		return true
	}
	if fsutil.IsDiskFull(serr) {
		r.stop(fmt.Errorf("%w: %v", fsutil.ErrDiskFull, serr))
	} else {
		r.stop(fmt.Errorf("%w: %v", ErrSave, serr))
	}
	return false
}

// stopping reports whether err from one CID ends the run, and stops it if
// so: an interrupt, a full disk here, an error the destination calls fatal,
// or a destination that no longer answers at all, which a failure partway
// through a transfer can hide.
func (r *runner) stopping(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return true
	}
	if fsutil.IsDiskFull(err) {
		r.stop(fmt.Errorf("%w: %v", fsutil.ErrDiskFull, err))
		return true
	}
	if r.cfg.Dest.Fatal(err) {
		r.stop(err)
		return true
	}
	if errors.Is(err, errBadBackup) {
		return false
	}
	wait := 15 * time.Second
	if pt, ok := r.cfg.Dest.(probeTimer); ok {
		wait = pt.ProbeTimeout()
	}
	pctx, cancel := context.WithTimeout(ctx, wait)
	perr := r.cfg.Dest.Probe(pctx)
	cancel()
	if perr != nil && r.cfg.Dest.Fatal(perr) {
		r.stop(perr)
		return true
	}
	return ctx.Err() != nil
}

func (r *runner) pinAndCheck(ctx context.Context, c, carAbs string, limit int64) (carfile.Stats, error) {
	id, err := cid.Decode(c)
	if err != nil {
		return carfile.Stats{}, fmt.Errorf("not a valid CID: %w", err)
	}
	// The backup is checked again before it is sent, so a file damaged on
	// disk since the backup is never pinned anywhere.
	if _, err := carfile.VerifyFile(carAbs, id); err != nil {
		return carfile.Stats{}, fmt.Errorf("%w: %v", errBadBackup, err)
	}
	if err := r.cfg.Dest.Put(ctx, id, carAbs); err != nil {
		return carfile.Stats{}, err
	}
	stats, err := r.cfg.Dest.Check(ctx, id, r.tmpDir, limit)
	if err != nil {
		return stats, fmt.Errorf("sent, but not confirmed: %w", err)
	}
	return stats, nil
}

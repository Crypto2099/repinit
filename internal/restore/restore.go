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
	"slices"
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
	// A destination that cannot take c by any route it offers sends
	// nothing and returns a NotSentError, which is recorded as not sent,
	// not as a failure.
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
	// Leave holds, by CID, files not to send there, each with the reason
	// recorded for it. Nothing is sent for them. One already recorded as
	// pinned there is only asked about, even with Recheck.
	Leave map[string]*NotSentError
	// OnEvent, if set, is called for progress. Calls are serialized.
	OnEvent func(Event)
}

// EventKind says what an Event reports.
type EventKind int

const (
	EvPinned EventKind = iota
	EvFailed
	// EvNotSent is a CID nothing was sent for; Err says why. It is not a
	// failure.
	EvNotSent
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
	// NotSent were not sent, because the destination cannot take them by
	// any route it offers or the user chose to keep them out.
	NotSent   int
	Remaining int // not finished because the run stopped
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
	state    string
	bytes    int64
}

// StopAfterError is a failure that is recorded against its CID and also
// ends the run. A destination returns it for the last of several failures
// in a row that may each have been about one CID, when so many in a row
// suggest they are not. Note says, for the user, why the run stopped.
type StopAfterError struct {
	Err  error
	Note string
}

func (e *StopAfterError) Error() string { return e.Err.Error() }
func (e *StopAfterError) Unwrap() error { return e.Err }

// workOrder splits the CIDs in m with a verified backup into those to ask
// about (recorded as pinned there, and not to be pinned again) and those
// to pin, in the order they are pinned:
//
//  1. CIDs never tried there, or not sent there, those Blockfrost lists as
//     pinned first. With Recheck, CIDs recorded as pinned are among them.
//  2. Pins an earlier run made that the destination no longer confirmed,
//     pinned ones first.
//  3. CIDs whose last attempt failed, the oldest attempt first.
//
// Failed CIDs go last so that a few that fail on every run cannot keep the
// rest from being pinned, and the oldest go first so that every one of
// them is tried again in turn. fresh is how many of todo are in the first
// group, and total counts the CIDs with a backup.
func workOrder(m *manifest.Manifest, id string, cfg Config) (confirm, todo []job, fresh, total int) {
	type failedJob struct {
		job
		at time.Time
	}
	var first, firstOther, lost, lostOther []job
	var failed []failedJob
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if p.Backup == nil || p.Backup.Status != manifest.BackupOK {
				continue
			}
			total++
			j := job{cid: p.CID, car: m.AbsPath(p.Backup.CAR), limit: limitFor(p.Backup.Bytes), state: p.State, bytes: p.Backup.Bytes}
			r := p.Restores[id]
			pinnedFirst := p.State == "pinned"
			switch {
			case r != nil && r.Status == manifest.RestoreOK && (!cfg.Recheck || cfg.Leave[p.CID] != nil):
				if !cfg.SkipConfirm {
					confirm = append(confirm, j)
				}
			case r != nil && r.Status == manifest.RestoreFailed && r.Reason == manifest.ReasonLost:
				if pinnedFirst {
					lost = append(lost, j)
				} else {
					lostOther = append(lostOther, j)
				}
			case r != nil && r.Status == manifest.RestoreFailed:
				failed = append(failed, failedJob{j, r.UpdatedAt})
			case pinnedFirst:
				first = append(first, j)
			default:
				firstOther = append(firstOther, j)
			}
		}
	})
	slices.SortStableFunc(failed, func(a, b failedJob) int { return a.at.Compare(b.at) })
	todo = slices.Concat(first, firstOther, lost, lostOther)
	for _, f := range failed {
		todo = append(todo, f.job)
	}
	return confirm, todo, len(first) + len(firstOther), total
}

// PendingPin is a CID a run would pin.
type PendingPin struct {
	CID, CAR string
	// State is Blockfrost's state for the pin.
	State string
	// Bytes is the size of the verified backup's blocks.
	Bytes int64
}

// Pending lists the CIDs a run with cfg would pin at the destination with
// the given ID, in the order it would pin them, without asking the
// destination anything. CIDs an earlier run pinned there that the run
// would ask about are not listed.
func Pending(m *manifest.Manifest, destID string, cfg Config) []PendingPin {
	_, todo, _, _ := workOrder(m, destID, cfg)
	out := make([]PendingPin, 0, len(todo))
	for _, j := range todo {
		out = append(out, PendingPin{CID: j.cid, CAR: j.car, State: j.state, Bytes: j.bytes})
	}
	return out
}

// Run pins every CID in m that has a verified backup at cfg.Dest, in the
// order workOrder gives. CIDs an earlier run pinned there are only asked
// about, and pinned again if the destination has lost them.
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

	confirm, queued, fresh, total := workOrder(m, id, cfg)
	res.Total = total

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
		if !r.record(j.cid, &manifest.Restore{Status: manifest.RestoreFailed, Reason: manifest.ReasonLost,
			Error: netutil.Clean(why, 500), UpdatedAt: time.Now().UTC()}, nil) {
			return
		}
		lostMu.Lock()
		lost = append(lost, j)
		lostMu.Unlock()
	})
	res.StillPinned = int(r.still.Load())
	res.Unconfirmed = int(unclear.Load())
	res.Lost = len(lost) - res.Unconfirmed

	// Pins lost now go where pins lost before go: after the CIDs never
	// tried, before those whose own attempt failed.
	todo := slices.Concat(queued[:fresh], lost, queued[fresh:])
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
	res.NotSent = int(r.notSent.Load())
	res.Remaining = len(todo) - res.Pinned - res.Failed - res.NotSent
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

	notSent atomic.Int32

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
	var stats carfile.Stats
	var err error
	if ns := r.cfg.Leave[j.cid]; ns != nil {
		err = ns
	} else {
		stats, err = r.pinAndCheck(ctx, j.cid, j.car, j.limit)
	}
	var ns *NotSentError
	if errors.As(err, &ns) {
		r.notSentOne(j.cid, ns)
		return
	}
	var last *StopAfterError
	if err != nil && r.stopping(ctx, err) && !errors.As(err, &last) && !aboutTheCID(err) {
		// Nothing is recorded: the CID was not shown to fail, the run
		// could not go on. The failure that ends a run of failures in a
		// row was shown, and is recorded although the run stops, and so
		// is the destination's answer about the CID itself, which the
		// stop cannot have caused.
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

// notSentOne records that nothing was sent for one CID, and why.
func (r *runner) notSentOne(c string, ns *NotSentError) {
	rec := &manifest.Restore{Status: manifest.RestoreNotSent, Reason: ns.Reason,
		Error: netutil.Clean(ns.Text, 500), UpdatedAt: time.Now().UTC()}
	if !r.record(c, rec, nil) {
		return
	}
	r.notSent.Add(1)
	r.emit(Event{Kind: EvNotSent, CID: c, Done: int(r.done.Add(1)), Total: r.total, Err: errors.New(rec.Error)})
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

// cidAnswer is an error that carries a destination's answer about the CID
// itself, such as a refusal of that one file.
type cidAnswer interface{ answered() bool }

// aboutTheCID reports whether err is the destination's answer about the
// CID itself: such an answer is recorded even when the run is stopping,
// because the stop cannot have caused it.
func aboutTheCID(err error) bool {
	var a cidAnswer
	return errors.Is(err, ErrWrongCID) || (errors.As(err, &a) && a.answered())
}

// stopping reports whether err from one CID ends the run, and stops it if
// so: an interrupt, a full disk here, an error the destination calls fatal,
// or a destination that no longer answers at all, which a failure partway
// through a transfer can hide.
func (r *runner) stopping(ctx context.Context, err error) bool {
	var last *StopAfterError
	if errors.As(err, &last) {
		r.stop(last)
		return true
	}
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

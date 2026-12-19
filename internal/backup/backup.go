// Package backup is the stage that gets a verified CAR of every pinned CID
// onto the user's disk, trying each source in turn.
//
// A CID is recorded as backed up only after its CAR has been written from a
// complete DAG and then read back from disk and verified block by block.
// Nothing here ever deletes a CAR.
package backup

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/blockfrost"
	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/netutil"
)

// TmpDir is the scratch folder inside the working folder.
const TmpDir = "tmp"

// Config controls a backup run.
type Config struct {
	// Sources are tried in order for each CID.
	Sources []Source
	// Concurrency is how many CIDs are worked on at once.
	Concurrency int
	// SetAsideAfter is how many CIDs in a row a networked source may fail,
	// with no success at all, before it is set aside for the rest of the
	// run. Zero means never.
	SetAsideAfter int
	// Reverify re-reads every existing backup and redoes any that fail.
	Reverify bool
	// Select, if set, limits the run to the pins it accepts; the others
	// are neither worked on nor counted.
	Select func(p *manifest.Pin) bool
	// MaxBytes, if above zero, caps the bytes accepted for any one CID,
	// whatever size its pin records: a root block can understate its DAG.
	MaxBytes int64
	// Limit, if set, gives each CID its own cap on the bytes accepted, in
	// place of MaxBytes. Zero from it means no cap of its own. A cap never
	// raises what the pin's listed size allows.
	Limit func(p *manifest.Pin) int64
	// Resume keeps the verified blocks of a transfer that broke off, and
	// asks the source again for the first block that is missing, instead of
	// starting over. It applies to sources that are Fillers.
	Resume bool
	// OnEvent, if set, is called for progress. Calls are serialized.
	OnEvent func(Event)
}

// EventKind says what an Event reports.
type EventKind int

const (
	EvBackedUp EventKind = iota
	EvFailed
	EvSetAside
	EvRetrying
	// EvSlowed: in the last pass a source's service refused a request
	// because too many had been sent, and the source leaves it alone for
	// Wait before asking again. No file has failed by it.
	EvSlowed
)

// Event reports progress.
type Event struct {
	Kind   EventKind
	Done   int // CIDs finished so far in this pass
	Total  int // CIDs to do in this pass
	CID    string
	Source string
	Err    error
	Wait   time.Duration // EvSlowed: how long the service is left alone
	// Again, with EvFailed: some source has not answered for this CID, and
	// a later pass of this run asks it.
	Again bool
}

// Result summarizes a run.
type Result struct {
	Total       int // every CID in the manifest
	AlreadyDone int // backed up by an earlier run
	BackedUp    int // backed up by this run
	Failed      int // tried and not backed up
	Remaining   int // not tried because the run stopped
	// Stopped is set when the run ended early: Blockfrost refused further
	// requests, or the user interrupted.
	Stopped  error
	SetAside []string
}

// Run backs up every pinned CID in m that does not have a verified backup.
func Run(ctx context.Context, m *manifest.Manifest, cfg Config) (Result, error) {
	var res Result
	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	carDir := filepath.Join(m.Dir(), manifest.CARDir)
	tmpDir := filepath.Join(m.Dir(), TmpDir)
	for _, d := range []string{carDir, tmpDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return res, err
		}
	}
	cleanTmp(tmpDir, carDir)

	// Every CID any listing has shown is worked on, whatever its state:
	// Blockfrost lists some pins as queued whose content is on the network,
	// and a listing can come back incomplete, so a CID it dropped is kept.
	// Pins in state pinned go first, so that misses on CIDs nobody has
	// cannot get a source set aside before the pinned ones are tried.
	var pinned, other []string
	limits := map[string]int64{}
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if cfg.Select != nil && !cfg.Select(p) {
				continue
			}
			res.Total++
			if !cfg.Reverify && Done(m, p) {
				res.AlreadyDone++
				continue
			}
			if p.State == "pinned" {
				pinned = append(pinned, p.CID)
			} else {
				other = append(other, p.CID)
			}
			limits[p.CID] = sizeLimit(p.Size)
			cap := cfg.MaxBytes
			if cfg.Limit != nil {
				cap = cfg.Limit(p)
			}
			if cap > 0 && (limits[p.CID] == 0 || limits[p.CID] > cap) {
				limits[p.CID] = cap
			}
		}
	})
	todo := append(pinned, other...)

	r := &runner{m: m, cfg: cfg, tmpDir: tmpDir, breakers: map[string]*breaker{}, limits: limits}
	defer r.dropAll()
	var limiting []limited
	for _, s := range cfg.Sources {
		r.breakers[s.Name()] = &breaker{}
		if l, ok := s.(limited); ok {
			name := s.Name()
			l.SetPatient(false)
			l.OnLimited(func(wait time.Duration) {
				r.emit(Event{Kind: EvSlowed, Source: name, Wait: wait})
			})
			defer l.OnLimited(nil)
			limiting = append(limiting, l)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r.cancel = cancel

	first := make([]job, len(todo))
	for i, c := range todo {
		first[i] = job{cid: c, sources: cfg.Sources}
	}
	retry := r.pass(ctx, first, passFirst)

	// A CID that failed while some source had not answered for it, because
	// the source was set aside or was refusing requests, is asked for at
	// those sources now. So neither costs a CID that the source has, unless
	// the source goes on refusing. With nothing else left to ask, a source
	// that limits requests is waited for.
	//
	// A source waits for one file for a share of its patience only, so that
	// a file it will not serve does not cost the files after it. A file
	// that used up its share may simply have come at a bad time, so it is
	// asked for once more when the others are done.
	for _, kind := range []passKind{passAgain, passFinal} {
		if len(retry) == 0 || r.stopped() != nil || ctx.Err() != nil {
			break
		}
		if kind == passAgain {
			for _, l := range limiting {
				l.SetPatient(true)
			}
		}
		r.emit(Event{Kind: EvRetrying, Total: len(retry)})
		retry = r.pass(ctx, retry, kind)
	}

	for _, s := range cfg.Sources {
		if r.breakers[s.Name()].isSetAside() {
			res.SetAside = append(res.SetAside, s.Name())
		}
	}
	res.Stopped = r.stopped()
	if res.Stopped == nil && ctx.Err() != nil {
		res.Stopped = ctx.Err()
	}
	m.View(func(m *manifest.Manifest) {
		for _, c := range todo {
			p := m.Get(c)
			switch {
			case p.Backup != nil && p.Backup.Status == manifest.BackupOK:
				res.BackedUp++
			case p.Backup != nil && p.Backup.Status == manifest.BackupFailed:
				res.Failed++
			default:
				res.Remaining++
			}
		}
	})
	return res, nil
}

// Done reports whether p has a backup that a run can trust without reading
// it: recorded as verified, and on disk at the size recorded. Call inside
// View or Update.
func Done(m *manifest.Manifest, p *manifest.Pin) bool {
	if p.Backup == nil || p.Backup.Status != manifest.BackupOK {
		return false
	}
	fi, err := os.Stat(m.AbsPath(p.Backup.CAR))
	return err == nil && fi.Size() == p.Backup.CARSize
}

// Pending counts the CIDs a run would work on: those without a backup, and
// those whose backup file is missing or has changed size since it was
// verified.
func Pending(m *manifest.Manifest) int {
	n := 0
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if !Done(m, p) {
				n++
			}
		}
	})
	return n
}

// CheckFiles re-reads every backup file that is missing or has changed size
// since it was verified, for when no backup can run. A file that still
// verifies is kept with its record updated; one that does not is recorded
// as failed, so the report no longer counts it as safe. It never deletes
// or changes a file.
func CheckFiles(m *manifest.Manifest) error {
	var suspect []*manifest.Pin
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if p.Backup != nil && p.Backup.Status == manifest.BackupOK && !Done(m, p) {
				suspect = append(suspect, p)
			}
		}
	})
	for _, p := range suspect {
		rel := manifest.CARPath(p.CID)
		var st carfile.Stats
		id, err := cid.Decode(p.CID)
		if err == nil {
			st, err = carfile.VerifyFile(m.AbsPath(rel), id)
		}
		uerr := m.Update(func(m *manifest.Manifest) error {
			now := time.Now().UTC()
			if err == nil {
				b := *p.Backup
				b.CAR, b.Blocks, b.Bytes, b.CARSize, b.VerifiedAt, b.UpdatedAt = rel, st.Blocks, st.Bytes, carSize(m, rel), now, now
				p.Backup = &b
				return nil
			}
			p.Backup = &manifest.Backup{
				Status:    manifest.BackupFailed,
				Attempts:  []manifest.Attempt{{Source: "check of the backup file", Error: oneLine(err)}},
				UpdatedAt: now,
			}
			return nil
		})
		if uerr != nil {
			return fmt.Errorf("%w: %v", ErrSave, uerr)
		}
	}
	return nil
}

// sizeLimit is the most a source may send for a pin of the listed size:
// generous, since what Blockfrost's size counts is not documented, but
// bounded, so one bad source cannot fill the disk.
func sizeLimit(listed int64) int64 {
	if listed <= 0 {
		return 0
	}
	if listed > math.MaxInt64/4 {
		return math.MaxInt64
	}
	return max(4*listed, 256<<20)
}

type runner struct {
	limits   map[string]int64
	m        *manifest.Manifest
	cfg      Config
	tmpDir   string
	breakers map[string]*breaker
	cancel   context.CancelFunc
	st       states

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

type progress struct {
	done  atomic.Int32
	total int
}

type outcome int

const (
	outOK outcome = iota
	outFailed
	outAbandoned // the run stopped before this CID finished
)

// job is one CID and the sources to try for it, in order.
type job struct {
	cid     string
	sources []Source
}

// passKind says which of a run's passes is being made.
type passKind int

const (
	// passFirst: every CID with every source. A source that keeps failing
	// is set aside, and no source that limits requests is waited for.
	passFirst passKind = iota
	// passAgain: the CIDs that failed while a source had not answered for
	// them, with those sources, which are now waited for.
	passAgain
	// passFinal: the CIDs a source went on refusing in passAgain, with
	// those sources once more.
	passFinal
)

// pass works through jobs. It returns a job for every CID that failed while
// some of its sources had not answered for it, naming those sources.
func (r *runner) pass(ctx context.Context, todo []job, kind passKind) []job {
	pr := &progress{total: len(todo)}
	jobs := make(chan job)
	var mu sync.Mutex
	var retry []job
	var wg sync.WaitGroup
	for range r.cfg.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				out, unanswered := r.one(ctx, j.cid, j.sources, kind, pr)
				if out == outFailed && len(unanswered) > 0 {
					mu.Lock()
					retry = append(retry, job{cid: j.cid, sources: unanswered})
					mu.Unlock()
				}
			}
		}()
	}
feed:
	for _, j := range todo {
		select {
		case jobs <- j:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	return retry
}

// one backs up a single CID. On the first pass networked sources that have
// been set aside are skipped and failures replace the attempts of earlier
// runs; on the later passes the new attempts are added to them.
//
// With a failure it returns the sources that have not answered for this
// CID and are worth asking again. From the first pass those are the sources
// skipped and the sources that refused the request because too many had
// been sent, or were not asked for that reason. Such a refusal says nothing
// about the content. From the pass after it they are the sources that were
// asked and went on refusing; one that was not asked had been given up on.
// From the final pass there are none.
func (r *runner) one(ctx context.Context, c string, sources []Source, kind passKind, pr *progress) (outcome, []Source) {
	firstPass := kind == passFirst
	if ctx.Err() != nil {
		return outAbandoned, nil
	}
	carRel := manifest.CARPath(c)
	carAbs := r.m.AbsPath(carRel)
	id, err := cid.Decode(c)
	if err != nil {
		if err := r.recordFailed(c, []manifest.Attempt{{Source: "check", Error: "not a valid CID: " + err.Error()}}, !firstPass); err != nil {
			r.stop(err)
			return outAbandoned, nil
		}
		r.emit(Event{Kind: EvFailed, CID: c, Err: err, Done: int(pr.done.Add(1)), Total: pr.total})
		return outFailed, nil
	}

	// A verified CAR already in place counts: an earlier run may have
	// stopped after writing it but before saving its result.
	if st, err := carfile.VerifyFile(carAbs, id); err == nil {
		if err := r.recordExisting(c, carRel, st); err != nil {
			r.stop(err)
			return outAbandoned, nil
		}
		r.emit(Event{Kind: EvBackedUp, CID: c, Source: "existing backup", Done: int(pr.done.Add(1)), Total: pr.total})
		return outOK, nil
	}

	var attempts []manifest.Attempt
	var unanswered []Source
	for _, s := range sources {
		b := r.breakers[s.Name()]
		if firstPass && b.isSetAside() {
			unanswered = append(unanswered, s)
			continue
		}
		var st *carfile.Store
		var detail string
		var err error
		shared := false
		if f, ok := s.(Filler); ok && r.cfg.Resume && id.Prefix().MhType != mh.IDENTITY {
			if err = r.fillSource(ctx, id, c, s, f, kind); err == nil {
				st, shared = r.state(c).spool, true
			}
		} else {
			st, detail, err = s.Fetch(ctx, id, r.tmpDir, r.limits[c])
		}
		if err == nil {
			var stats carfile.Stats
			stats, err = writeVerified(carAbs, id, st)
			src := s.Name()
			if shared {
				src = r.state(c).sourceNames()
			} else {
				st.Close()
			}
			if err == nil {
				b.success()
				if detail != "" {
					src += ": " + detail
				}
				r.drop(c)
				if err := r.recordOK(c, src, carRel, stats, attempts, !firstPass); err != nil {
					r.stop(err)
					return outAbandoned, nil
				}
				r.emit(Event{Kind: EvBackedUp, CID: c, Source: src, Done: int(pr.done.Add(1)), Total: pr.total})
				return outOK, nil
			}
		}
		if blockfrost.IsStop(err) || isDiskFull(err) || errors.Is(err, ErrSave) {
			if isDiskFull(err) {
				err = fmt.Errorf("%w: %v", ErrDiskFull, err)
			}
			r.stop(err)
			return outAbandoned, nil
		}
		if ctx.Err() != nil {
			return outAbandoned, nil
		}
		attempts = append(attempts, manifest.Attempt{Source: s.Name(), Error: oneLine(err)})
		switch {
		case kind == passFirst && (errors.Is(err, gateway.ErrLimited) || isResumable(err)):
			unanswered = append(unanswered, s)
		case kind == passAgain && errors.Is(err, gateway.ErrLimited) && !errors.Is(err, gateway.ErrNotAsked):
			unanswered = append(unanswered, s)
		}
		// A source that was not even asked, because it is being left alone
		// after a refusal, has not failed again.
		if firstPass && s.Networked() && !errors.Is(err, gateway.ErrNotAsked) && b.failure(r.cfg.SetAsideAfter) {
			r.emit(Event{Kind: EvSetAside, Source: s.Name()})
		}
	}
	// What is kept for a CID that no later pass will ask for is no use.
	if len(unanswered) == 0 {
		r.drop(c)
	}
	if err := r.recordFailed(c, attempts, !firstPass); err != nil {
		r.stop(err)
		return outAbandoned, nil
	}
	var last error
	if len(attempts) > 0 {
		last = errors.New(attempts[len(attempts)-1].Error)
	}
	r.emit(Event{Kind: EvFailed, CID: c, Err: last, Again: len(unanswered) > 0, Done: int(pr.done.Add(1)), Total: pr.total})
	return outFailed, unanswered
}

// writeVerified writes the CAR beside its final name, reads it back and
// verifies it, and only then moves it into place. The final name only ever
// holds a verified CAR.
func writeVerified(carAbs string, id cid.Cid, st *carfile.Store) (carfile.Stats, error) {
	tmp := carAbs + ".new"
	defer os.Remove(tmp)
	if _, err := carfile.WriteCAR(tmp, id, st); err != nil {
		return carfile.Stats{}, err
	}
	stats, err := carfile.VerifyFile(tmp, id)
	if err != nil {
		return stats, fmt.Errorf("the written backup failed verification: %w", err)
	}
	if err := fsutil.Rename(tmp, carAbs); err != nil {
		return stats, err
	}
	return stats, nil
}

// ErrSave wraps a failure to save the manifest. Progress that cannot be
// recorded would be lost, so the run stops.
var ErrSave = errors.New("cannot save progress to the backup folder")

func (r *runner) update(fn func(m *manifest.Manifest) error) error {
	if err := r.m.Update(fn); err != nil {
		return fmt.Errorf("%w: %v", ErrSave, err)
	}
	return nil
}

func carSize(m *manifest.Manifest, rel string) int64 {
	fi, err := os.Stat(m.AbsPath(rel))
	if err != nil {
		return 0
	}
	return fi.Size()
}

func (r *runner) recordOK(c, source, carRel string, st carfile.Stats, attempts []manifest.Attempt, appendAttempts bool) error {
	return r.update(func(m *manifest.Manifest) error {
		p := m.Get(c)
		if appendAttempts && p.Backup != nil {
			attempts = append(p.Backup.Attempts, attempts...)
		}
		now := time.Now().UTC()
		p.Backup = &manifest.Backup{
			Status: manifest.BackupOK, Source: source, CAR: carRel,
			Blocks: st.Blocks, Bytes: st.Bytes, CARSize: carSize(m, carRel),
			VerifiedAt: now, Attempts: attempts, UpdatedAt: now,
		}
		return nil
	})
}

func (r *runner) recordExisting(c, carRel string, st carfile.Stats) error {
	return r.update(func(m *manifest.Manifest) error {
		p := m.Get(c)
		now := time.Now().UTC()
		source := "found in the backup folder"
		var attempts []manifest.Attempt
		if p.Backup != nil && p.Backup.Status == manifest.BackupOK && p.Backup.Source != "" {
			source = p.Backup.Source
			attempts = p.Backup.Attempts
		}
		p.Backup = &manifest.Backup{
			Status: manifest.BackupOK, Source: source, CAR: carRel,
			Blocks: st.Blocks, Bytes: st.Bytes, CARSize: carSize(m, carRel),
			VerifiedAt: now, Attempts: attempts, UpdatedAt: now,
		}
		return nil
	})
}

func (r *runner) recordFailed(c string, attempts []manifest.Attempt, appendAttempts bool) error {
	return r.update(func(m *manifest.Manifest) error {
		p := m.Get(c)
		if appendAttempts && p.Backup != nil {
			attempts = append(p.Backup.Attempts, attempts...)
		}
		p.Backup = &manifest.Backup{
			Status: manifest.BackupFailed, Attempts: attempts, UpdatedAt: time.Now().UTC(),
		}
		return nil
	})
}

// ErrDiskFull wraps the error that stopped a run for lack of disk space.
var ErrDiskFull = fsutil.ErrDiskFull

func isDiskFull(err error) bool { return fsutil.IsDiskFull(err) }

// oneLine flattens an error for the manifest, report and screen. Errors can
// carry text from remote services, so control characters are removed.
func oneLine(err error) string {
	return netutil.Clean(err.Error(), 500)
}

// breaker tracks a networked source. One that has failed several CIDs in a
// row is set aside, even if it found some earlier: each miss can cost a
// minute or more, and the remaining sources produce the same verified
// blocks for any file. CIDs nothing else could produce get one more try
// with it at the end.
type breaker struct {
	mu        sync.Mutex
	successes int
	streak    int
	aside     bool
}

func (b *breaker) success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.successes++
	b.streak = 0
}

// failure records a failure and reports whether it set the source aside.
func (b *breaker) failure(limit int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.streak++
	if limit > 0 && !b.aside && b.streak >= limit {
		b.aside = true
		return true
	}
	return false
}

func (b *breaker) isSetAside() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.aside
}

// cleanTmp removes scratch files a crashed run may have left. It removes only
// names this program creates, and never a finished CAR.
func cleanTmp(tmpDir, carDir string) {
	for _, pat := range []string{
		filepath.Join(tmpDir, "spool-*.tmp"),
		filepath.Join(tmpDir, "download-*.bin"),
		filepath.Join(carDir, ".partial-*.car"),
		filepath.Join(carDir, "*.car.new"),
	} {
		matches, _ := filepath.Glob(pat)
		for _, f := range matches {
			os.Remove(f)
		}
	}
}

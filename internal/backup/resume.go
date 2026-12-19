package backup

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/blockfrost"
	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/gateway"
)

// Filler is implemented by a source that can be asked, in one request, for
// the DAG under any CID, and that puts what it gets into a store. With
// Config.Resume, a transfer that broke off is not started over: the blocks
// that arrived are kept, and the next request asks for the first block that
// is missing.
//
// Fill must verify every block it puts in st (Store.Put does), may leave
// blocks in st when it returns an error, and may put in blocks that are not
// part of the DAG asked for: the stage keeps only what is.
type Filler interface {
	Fill(ctx context.Context, c cid.Cid, st *carfile.Store) error
}

// Fill is one request for the DAG under c.
func (s GatewaySource) Fill(ctx context.Context, c cid.Cid, st *carfile.Store) error {
	return s.G.Fetch(ctx, c, st)
}

const (
	// firstPassRequests is how many requests the first pass makes to one
	// source for one CID: the whole DAG, then one resumed. A source that is
	// still not done is left, and asked again in the last passes, so that
	// the other sources get their turn at once.
	firstPassRequests = 2
	// maxErrorsInARow ends the loop in the last passes: that many requests
	// in a row ended in an error.
	maxErrorsInARow = 8
	// maxRequests is the most requests made for one CID in one run, to all
	// sources together.
	maxRequests = 500
)

// newSpool makes the stage's scratch spools. Tests replace it.
var newSpool = carfile.NewSpool

// cidState is what the stage keeps of one CID between requests, sources and
// passes of a run: the verified blocks of its DAG that have come, in one
// spool, and the account of the requests made.
type cidState struct {
	spool    *carfile.Store // nil until the first block of the DAG is copied
	walker   *carfile.Walker
	asked    map[string]int // requests made to each source
	requests int
	read     int64    // bytes read for this CID in the run, by every request
	errRun   int      // requests in a row that ended in an error
	gave     []string // sources that gave blocks, in the order they did
}

type states struct {
	mu sync.Mutex
	m  map[string]*cidState
}

func (r *runner) state(c string) *cidState {
	r.st.mu.Lock()
	defer r.st.mu.Unlock()
	if r.st.m == nil {
		r.st.m = map[string]*cidState{}
	}
	s := r.st.m[c]
	if s == nil {
		s = &cidState{asked: map[string]int{}}
		r.st.m[c] = s
	}
	return s
}

// drop closes and deletes the spool of c.
func (r *runner) drop(c string) {
	r.st.mu.Lock()
	s := r.st.m[c]
	delete(r.st.m, c)
	r.st.mu.Unlock()
	if s != nil && s.spool != nil {
		s.spool.Close()
	}
}

func (r *runner) dropAll() {
	r.st.mu.Lock()
	m := r.st.m
	r.st.m = nil
	r.st.mu.Unlock()
	for _, s := range m {
		if s.spool != nil {
			s.spool.Close()
		}
	}
}

// kept is the number of blocks of c's DAG that are held.
func (s *cidState) kept() int {
	if s.spool == nil {
		return 0
	}
	return s.spool.Len()
}

func (s *cidState) firstMissing(root cid.Cid) (cid.Cid, bool, error) {
	if s.walker == nil {
		return root, false, nil
	}
	return s.walker.FirstMissing()
}

func (s *cidState) noteSource(name string) {
	for _, g := range s.gave {
		if g == name {
			return
		}
	}
	s.gave = append(s.gave, name)
}

// incompleteError says a source did not give the whole DAG, and what is
// kept. It unwraps to the error that ended the last request, so that
// ErrCutOff, ErrLimited and the like still match.
type incompleteError struct {
	cause     error
	kept      int
	missing   cid.Cid
	requests  int
	resumable bool // the first pass's bound ended it; a later pass resumes
}

func (e *incompleteError) Unwrap() error { return e.cause }

func (e *incompleteError) Error() string {
	cause := "the source's answer held no more of this file"
	if e.cause != nil {
		cause = e.cause.Error()
	}
	if e.kept == 0 {
		return cause
	}
	return fmt.Sprintf("%s; %s of this file %s kept, and block %s did not come in %s",
		cause, plural(e.kept, "block"), map[bool]string{true: "is", false: "are"}[e.kept == 1], e.missing, plural(e.requests, "request"))
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func (s *cidState) incomplete(cause error, missing cid.Cid, resumable bool) error {
	return &incompleteError{cause: cause, kept: s.kept(), missing: missing, requests: s.requests, resumable: resumable}
}

// isResumable reports whether err is an incomplete transfer that the first
// pass left at its bound.
func isResumable(err error) bool {
	var ie *incompleteError
	return errors.As(err, &ie) && ie.resumable
}

// fillSource asks one source for c until its DAG is complete in c's spool,
// or the source cannot go on. It returns nil only when every block is held.
// The first request to a source asks for the CID itself, the whole DAG;
// only a later request to the same source asks for the first block that is
// missing. The loop ends when:
//   - a request brings no block of the DAG, whatever it answered;
//   - the first pass has made its two requests, or a later pass has had
//     eight requests in a row end in an error, or 500 requests have been
//     made for the CID in the run;
//   - the source refuses for coming too soon, or the CID's spool is full;
//   - a stop that ends the run: a full disk, or the interrupt.
func (r *runner) fillSource(ctx context.Context, root cid.Cid, c string, s Source, f Filler, kind passKind) error {
	stt := r.state(c)
	name := s.Name()
	var last error
	stt.errRun = 0
	for {
		missing, done, err := stt.firstMissing(root)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		n := stt.asked[name]
		switch {
		case stt.requests >= maxRequests || (r.limits[c] > 0 && stt.read > readBudget(r.limits[c])):
			return stt.incomplete(last, missing, false)
		case kind == passFirst && n >= firstPassRequests:
			return stt.incomplete(last, missing, true)
		case kind != passFirst && stt.errRun >= maxErrorsInARow:
			return stt.incomplete(last, missing, false)
		}
		target := root
		if n > 0 {
			target = missing
		}
		stt.asked[name]++
		stt.requests++
		got, found, err := r.fillOnce(ctx, f, target, c, stt)
		if got > 0 {
			stt.noteSource(name)
		}
		if err != nil && (blockfrost.IsStop(err) || isDiskFull(err) || errors.Is(err, ErrSave)) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A request that brought the last blocks has finished the DAG,
		// whatever else it ended in.
		if got > 0 {
			if _, done, ferr := stt.firstMissing(root); ferr == nil && done {
				return nil
			}
		}
		if err != nil {
			stt.errRun++
			last = err
		} else {
			stt.errRun = 0
		}
		if errors.Is(err, gateway.ErrLimited) || errors.Is(err, carfile.ErrSpoolFull) || isBadAnswer(err) {
			return stt.incomplete(err, missing, false)
		}
		// The first request to a source asks for the whole DAG, and may
		// only repeat blocks an earlier source gave. That is not the end:
		// the source is asked for the blocks still missing.
		if got == 0 && n == 0 && found > 0 {
			continue
		}
		if got == 0 {
			return stt.incomplete(err, missing, false)
		}
	}
}

// fillOnce makes one request and copies into c's spool the blocks of the
// DAG under target that came, and only those. It returns how many it
// copied, with the error that ended the request: blocks before a break are
// kept. Blocks outside the DAG count for nothing and use none of the CID's
// limit.
func (r *runner) fillOnce(ctx context.Context, f Filler, target cid.Cid, c string, stt *cidState) (int, int, error) {
	limit := r.limits[c]
	scratch, err := newSpool(r.tmpDir)
	if err != nil {
		return 0, 0, err
	}
	defer scratch.Close()
	// What the CID already holds counts against its limit, and so does
	// everything a request is sent, repeats and unrelated blocks included.
	if limit > 0 {
		left := limit
		// A request for the root is a whole-DAG request and sends the kept
		// blocks again, so only a resumed request is held to what is left.
		if stt.spool != nil && !target.Equals(rootOf(c)) {
			left -= stt.spool.Bytes()
		}
		scratch.SetLimit(max(left, 1))
	}
	ferr := f.Fill(ctx, target, scratch)
	stt.read += scratch.Received()
	if ferr != nil && (blockfrost.IsStop(ferr) || isDiskFull(ferr)) || ctx.Err() != nil {
		return 0, 0, ferr
	}
	held, n, found, cerr := carfile.CopyReachable(target, scratch, stt.spool, func() (*carfile.Store, error) {
		sp, err := newSpool(r.tmpDir)
		if err == nil {
			sp.SetLimit(limit)
		}
		return sp, err
	})
	if held != nil && stt.spool == nil {
		stt.spool = held
		stt.walker = carfile.NewWalker(rootOf(c), held)
	}
	if cerr != nil && (ferr == nil || isDiskFull(cerr)) {
		ferr = cerr
	}
	return n, found, ferr
}

func rootOf(c string) cid.Cid { return cid.MustParse(c) }

// sourceNames is the source recorded for a CID that came from several
// sources' blocks.
func (s *cidState) sourceNames() string { return strings.Join(s.gave, ", ") }

// readBudget is the most bytes all the requests for one CID may read in a
// run: twice its limit, with room for the repeats a source may send.
func readBudget(limit int64) int64 {
	if limit > (math.MaxInt64-8<<20)/2 {
		return math.MaxInt64
	}
	return 2*limit + 8<<20
}

// isBadAnswer reports whether err says the source sent something that is
// not the DAG asked for: a block that does not match its CID or is too
// large, a CAR for another root, or not a CAR. A source that does that is
// not trusted for the rest of the CID, as ReadCAR does not trust it.
func isBadAnswer(err error) bool {
	return errors.Is(err, carfile.ErrHashMismatch) || errors.Is(err, carfile.ErrBlockTooLarge) ||
		errors.Is(err, carfile.ErrWrongRoot) || errors.Is(err, carfile.ErrNotCARv1) ||
		errors.Is(err, gateway.ErrNotCAR)
}

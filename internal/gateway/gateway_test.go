package gateway_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/testutil"
)

// fake is a gateway that holds every file made with file, and refuses the
// requests its refuse function picks with HTTP 429.
type fake struct {
	t   *testing.T
	dag *testutil.MemDAG
	srv *httptest.Server

	mu         sync.Mutex
	calls      int
	arrivals   []time.Time
	refusedBy  map[string]int   // refusals for each path
	refuse     func(n int) bool // n is the request's number, from 1
	refusePath func(path string) bool
	retryAfter string      // sent with a refusal when not empty
	hold       func(n int) // if set, called before request n is answered
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, dag: testutil.NewMemDAG()}
	f.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls++
		f.arrivals = append(f.arrivals, time.Now())
		n := f.calls
		refuse, refusePath, retryAfter, hold := f.refuse, f.refusePath, f.retryAfter, f.hold
		f.mu.Unlock()
		if hold != nil {
			hold(n)
		}
		if (refuse != nil && refuse(n)) || (refusePath != nil && refusePath(r.URL.Path)) {
			f.mu.Lock()
			if f.refusedBy == nil {
				f.refusedBy = map[string]int{}
			}
			f.refusedBy[r.URL.Path]++
			f.mu.Unlock()
			if retryAfter != "" {
				rw.Header().Set("Retry-After", retryAfter)
			}
			rw.Header().Set("Content-Type", "text/html")
			rw.WriteHeader(http.StatusTooManyRequests)
			rw.Write([]byte("<html><head><title>Too Many Requests</title></head></html>"))
			return
		}
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		rw.Write(testutil.CAR(t, f.dag, cid.MustParse(strings.TrimPrefix(r.URL.Path, "/ipfs/"))))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) file(seed int64) cid.Cid {
	return testutil.ImportFile(f.t, f.dag, testutil.RandomBytes(seed, 1000), testutil.KuboDefault)
}

func (f *fake) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// times is when each request arrived.
func (f *fake) times() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.arrivals...)
}

// client is a client with no pacing and no pause after a refusal, in the
// default mode. A patient one gives up on the gateway after two seconds of
// refusals, and on one file after half a second.
func (f *fake) client() *gateway.Client {
	g := gateway.New(f.srv.URL)
	g.Idle = 5 * time.Second
	g.Pace = 0
	g.Backoff = 0
	g.Patience = 2 * time.Second
	return g
}

// patient is client in the mode of a backup's last pass.
func (f *fake) patient() *gateway.Client {
	g := f.client()
	g.SetPatient(true)
	return g
}

// waits collects what a client reports through OnLimited.
type waits struct {
	mu sync.Mutex
	d  []time.Duration
}

func (w *waits) watch(g *gateway.Client) {
	g.OnLimited = func(d time.Duration) {
		w.mu.Lock()
		w.d = append(w.d, d)
		w.mu.Unlock()
	}
}

func (w *waits) all() []time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]time.Duration(nil), w.d...)
}

// fetch fetches c and verifies what arrived as a complete DAG.
func fetch(t *testing.T, ctx context.Context, g *gateway.Client, c cid.Cid) error {
	t.Helper()
	s, err := carfile.NewSpool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := g.Fetch(ctx, c, s); err != nil {
		return err
	}
	if _, err := carfile.WriteCAR(t.TempDir()+"/out.car", c, s); err != nil {
		t.Fatalf("the fetched DAG is not complete: %v", err)
	}
	return nil
}

func mustFetch(t *testing.T, g *gateway.Client, c cid.Cid) {
	t.Helper()
	if err := fetch(t, context.Background(), g, c); err != nil {
		t.Fatal(err)
	}
}

// mustBeLimited fetches c and fails unless the gateway's limit is the error.
func mustBeLimited(t *testing.T, g *gateway.Client, c cid.Cid) error {
	t.Helper()
	err := fetch(t, context.Background(), g, c)
	if !errors.Is(err, gateway.ErrLimited) {
		t.Fatalf("err = %v, want one that matches ErrLimited", err)
	}
	return err
}

func TestNewPacesRequests(t *testing.T) {
	g := gateway.New("https://example.invalid/")
	if g.Pace != gateway.DefaultPace || g.Backoff != gateway.DefaultBackoff || g.Patience != gateway.DefaultPatience {
		t.Fatalf("pace %s, backoff %s, patience %s", g.Pace, g.Backoff, g.Patience)
	}
	if g.Pace <= 0 || g.Backoff <= 0 || g.Patience <= gateway.MaxPause {
		t.Fatalf("pace %s, backoff %s, patience %s", g.Pace, g.Backoff, g.Patience)
	}
	// A gateway that asks for more time than a patient client has must not
	// be waited for, so the longest rest kept is longer than the patience.
	if gateway.MaxRest <= gateway.DefaultPatience {
		t.Fatalf("longest rest %s, patience %s", gateway.MaxRest, gateway.DefaultPatience)
	}
	// One file gets a quarter of the patience: four files refused one after
	// another, with no answer between them, are what gives a gateway up.
	if gateway.FileShare != 4 {
		t.Fatalf("one file's share is 1/%d of the patience", gateway.FileShare)
	}
}

func TestRequestsFromAllWorkersAreSpaced(t *testing.T) {
	f := newFake(t)
	g := f.client()
	g.Pace = 100 * time.Millisecond
	const workers, each = 3, 2
	var cids []cid.Cid
	for i := range workers * each {
		cids = append(cids, f.file(int64(i)))
	}
	start := time.Now()
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				if err := fetch(t, context.Background(), g, cids[w*each+i]); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	// Six requests have five gaps between their starts.
	if got, least := time.Since(start), 5*g.Pace; got < least {
		t.Fatalf("six requests took %s, less than the %s their spacing needs", got, least)
	}
	if n := f.count(); n != workers*each {
		t.Fatalf("%d requests", n)
	}
}

// While other sources are left to ask, a refusal is returned at once, and
// the gateway is left alone for a while: files asked for meanwhile are
// turned away without a request.
func TestRefusalIsNotWaitedForByDefault(t *testing.T) {
	f := newFake(t)
	f.refuse = func(n int) bool { return n == 1 }
	g := f.client()
	g.Backoff = time.Hour // far longer than the test: the rest it sets is still on at the end
	var w waits
	w.watch(g)

	start := time.Now()
	err := mustBeLimited(t, g, f.file(1))
	if errors.Is(err, gateway.ErrNotAsked) || !strings.Contains(err.Error(), "HTTP 429") {
		t.Fatalf("err = %v, want the refusal itself", err)
	}
	err = mustBeLimited(t, g, f.file(2))
	if !errors.Is(err, gateway.ErrNotAsked) || !strings.Contains(err.Error(), "not asked") {
		t.Fatalf("err = %v, want one that matches ErrNotAsked", err)
	}
	if n := f.count(); n != 1 {
		t.Fatalf("%d requests: the gateway was asked while it was being left alone", n)
	}
	if got := w.all(); len(got) != 0 {
		t.Fatalf("waits %v, want none", got)
	}
	if got := time.Since(start); got > 10*time.Second {
		t.Fatalf("took %s", got)
	}
}

// After the rest the gateway is asked again.
func TestRestEndsAndTheGatewayIsAskedAgain(t *testing.T) {
	f := newFake(t)
	f.refuse = func(n int) bool { return n == 1 }
	g := f.client()
	g.Backoff = 100 * time.Millisecond
	mustBeLimited(t, g, f.file(1))
	time.Sleep(150 * time.Millisecond)
	mustFetch(t, g, f.file(2))
	at := f.times()
	if len(at) != 2 {
		t.Fatalf("%d requests, want 2", len(at))
	}
	if gap := at[1].Sub(at[0]); gap < 100*time.Millisecond {
		t.Fatalf("asked %s after the refusal, before the rest of 100ms was over", gap)
	}
}

// within reports whether a rest is the one wanted, give or take the time the
// test itself takes.
func within(got, want time.Duration) bool {
	return got >= want && got < want+want/2
}

// Each refusal in a row doubles the rest, up to the longest pause. A longer
// Retry-After replaces it, up to the longest rest. These are the real
// values: nothing is waited for here.
func TestRestGrowsWithRefusalsInARow(t *testing.T) {
	g := gateway.New("https://example.invalid")
	refuse := func(retryAfter time.Duration) time.Duration {
		time.Sleep(time.Millisecond) // so that each refusal is later than the last
		return g.Refuse(retryAfter)
	}
	for i, want := range []time.Duration{
		gateway.DefaultBackoff, 2 * gateway.DefaultBackoff, gateway.MaxPause, gateway.MaxPause, gateway.MaxPause,
	} {
		if got := refuse(0); !within(got, want) {
			t.Fatalf("refusal %d: the gateway is left alone for %s, want %s", i+1, got, want)
		}
	}
	if gateway.MaxPause != 4*gateway.DefaultBackoff {
		t.Fatalf("longest pause %s", gateway.MaxPause)
	}
	if got := refuse(3 * time.Second); !within(got, gateway.MaxPause) {
		t.Fatalf("a Retry-After shorter than the pause: left alone for %s", got)
	}
	if got := refuse(90 * time.Second); !within(got, 90*time.Second) {
		t.Fatalf("Retry-After of 90s: left alone for %s", got)
	}
	if got := refuse(time.Hour); !within(got, gateway.MaxRest) {
		t.Fatalf("Retry-After of an hour: left alone for %s, want %s", got, gateway.MaxRest)
	}
}

// An answer, and a change of mode, start the count of refusals in a row
// afresh, so the next rest is the short one again.
func TestRestStartsShortAgain(t *testing.T) {
	for name, afresh := range map[string]func(g *gateway.Client){
		"an answer":     func(g *gateway.Client) { g.Answered() },
		"SetPatient":    func(g *gateway.Client) { g.SetPatient(true) },
		"SetPatient no": func(g *gateway.Client) { g.SetPatient(false) },
	} {
		t.Run(name, func(t *testing.T) {
			g := gateway.New("https://example.invalid")
			g.Backoff = 20 * time.Millisecond
			for _, want := range []time.Duration{20, 40, 80} {
				time.Sleep(time.Millisecond)
				if got := g.Refuse(0); !within(got, want*time.Millisecond) {
					t.Fatalf("left alone for %s, want %dms", got, want)
				}
			}
			time.Sleep(100 * time.Millisecond) // the rest of 80ms is over
			afresh(g)
			if got := g.Refuse(0); !within(got, 20*time.Millisecond) {
				t.Fatalf("left alone for %s after %s, want 20ms", got, name)
			}
		})
	}
}

func TestPatientRefusalIsWaitedOutAndAskedAgain(t *testing.T) {
	f := newFake(t)
	f.refuse = func(n int) bool { return n <= 2 }
	f.retryAfter = "0" // what gateway.pinata.cloud sends
	g := f.patient()
	g.Backoff = 30 * time.Millisecond
	var w waits
	w.watch(g)

	mustFetch(t, g, f.file(1))
	if n := f.count(); n != 3 {
		t.Fatalf("%d requests, want two refused and one answered", n)
	}
	if got := w.all(); len(got) != 2 || got[0] != 30*time.Millisecond || got[1] != 60*time.Millisecond {
		t.Fatalf("waits %v, want 30ms then 60ms", got)
	}
	at := f.times()
	for i, least := range []time.Duration{30 * time.Millisecond, 60 * time.Millisecond} {
		if gap := at[i+1].Sub(at[i]); gap < least {
			t.Errorf("request %d came %s after a refusal, want at least %s", i+2, gap, least)
		}
	}
}

func TestPatientWaitsAsLongAsRetryAfterSays(t *testing.T) {
	f := newFake(t)
	f.refuse = func(n int) bool { return n == 1 }
	f.retryAfter = "1"
	g := f.patient()
	var w waits
	w.watch(g)
	start := time.Now()
	mustFetch(t, g, f.file(1))
	if got := w.all(); len(got) != 1 || got[0] != time.Second {
		t.Fatalf("waits %v, want the second the gateway asked for", got)
	}
	if got := time.Since(start); got < time.Second {
		t.Fatalf("took %s", got)
	}
}

// A gateway that asks to be left alone for longer than a patient client
// waits is left alone, and nothing is asked of it meanwhile.
func TestRetryAfterBeyondPatienceIsKeptButNotWaitedFor(t *testing.T) {
	for name, header := range map[string]string{
		"seconds": "3600",
		"date":    time.Now().Add(time.Hour).UTC().Format(http.TimeFormat),
	} {
		for _, patient := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, patient %v", name, patient), func(t *testing.T) {
				f := newFake(t)
				f.refuse = func(int) bool { return true }
				f.retryAfter = header
				g := f.client()
				g.Patience = gateway.DefaultPatience
				g.SetPatient(patient)
				var w waits
				w.watch(g)
				start := time.Now()
				mustBeLimited(t, g, f.file(1))
				if err := mustBeLimited(t, g, f.file(2)); !errors.Is(err, gateway.ErrNotAsked) {
					t.Errorf("err = %v", err)
				}
				if n := f.count(); n != 1 {
					t.Fatalf("%d requests: the gateway was asked again while it wanted to be left alone", n)
				}
				if got := w.all(); len(got) != 0 {
					t.Fatalf("waits %v, want none", got)
				}
				if got := time.Since(start); got > 10*time.Second {
					t.Fatalf("took %s", got)
				}
			})
		}
	}
}

func TestRetryAfterValues(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"":         0,
		"soon":     0,
		"0":        0,
		"-5":       0,
		" 7 ":      7 * time.Second,
		"99999999": gateway.MaxRest,
		"1e3":      0,
		now.Add(30 * time.Second).Format(http.TimeFormat): 30 * time.Second,
		now.Add(-time.Hour).Format(http.TimeFormat):       0,
		now.Add(48 * time.Hour).Format(http.TimeFormat):   gateway.MaxRest,
	} {
		if got := gateway.RetryAfter(v, now); got != want {
			t.Errorf("RetryAfter(%q) = %s, want %s", v, got, want)
		}
	}
}

// Stopping the run ends every kind of wait at once: for the rest after a
// refusal, for the floor, and for the refused files to be through.
func TestStoppingTheRunEndsEveryWait(t *testing.T) {
	f := newFake(t)
	// Requests 1 and 2 are held until both have arrived, then refused: two
	// files are refused together, and one of them gets the floor.
	arrived := make(chan struct{})
	var seen atomic.Int32
	f.hold = func(n int) {
		if n > 2 {
			return
		}
		if seen.Add(1) == 2 {
			close(arrived)
		}
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
		}
	}
	f.refuse = func(int) bool { return true }
	g := f.patient()
	g.Backoff = 15 * time.Second
	g.Patience = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	told := make(chan struct{}, 1)
	g.OnLimited = func(time.Duration) { told <- struct{}{} }

	errs := make(chan error, 3)
	for i := range 2 {
		go func() { errs <- fetch(t, ctx, g, f.file(int64(i))) }()
	}
	select {
	case <-told:
	case <-time.After(10 * time.Second):
		t.Fatal("no refusal was waited for")
	}
	// A third file is asked for while the two refused ones are waiting.
	go func() { errs <- fetch(t, ctx, g, f.file(2)) }()
	time.Sleep(200 * time.Millisecond)
	stopped := time.Now()
	cancel()
	for range 3 {
		select {
		case err := <-errs:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("a fetch went on waiting %s after the run was stopped", time.Since(stopped))
		}
	}
	if n := f.count(); n != 2 {
		t.Fatalf("%d requests, want the two that were refused", n)
	}
}

// A patient client gives one file a share of its patience and then asks for
// the next. When the gateway has done nothing but refuse for the whole of
// the patience it is given up on, and files are turned away without a
// request while it is being left alone.
func TestPatientGivesUpOnAGatewayThatOnlyRefuses(t *testing.T) {
	f := newFake(t)
	f.refuse = func(int) bool { return true }
	g := f.patient()
	// One file's share is 250ms. The first file is refused at 0 and at
	// 100ms, and waiting again would take it to 300ms. The second is
	// refused at 300ms and at 700ms, and the rest after that ends at 1.5s,
	// past the patience.
	g.Backoff = 100 * time.Millisecond
	g.Patience = time.Second
	var w waits
	w.watch(g)

	start := time.Now()
	asked := 0
	for i := 0; ; i++ {
		if time.Since(start) > 8*time.Second {
			t.Fatalf("still asking a gateway that only refuses after %s and %d files", time.Since(start), i)
		}
		before := f.count()
		err := mustBeLimited(t, g, f.file(int64(i)))
		if errors.Is(err, gateway.ErrNotAsked) {
			if n := f.count(); n != before {
				t.Fatalf("turned away, yet the gateway was sent %d requests", n-before)
			}
			break
		}
		if !strings.Contains(err.Error(), "HTTP 429") {
			t.Fatalf("file %d: %v", i, err)
		}
		asked++
	}
	// The first file was asked for again before it was given up on, and
	// it did not use up the patience by itself.
	if asked < 2 {
		t.Fatalf("the gateway was given up on after %d files, want more than one to have been asked for", asked)
	}
	if n := f.count(); n < 3 {
		t.Fatalf("%d requests before giving up, want 3 at least", n)
	}
	if got := w.all(); len(got) == 0 || got[0] != 100*time.Millisecond {
		t.Fatalf("waits %v, want the first to be 100ms", got)
	}
}

// One file that a gateway will not serve does not cost the others. It gets
// its refusal back after its share of the patience, and the files waiting
// behind it are asked for and fetched.
func TestFileTheGatewayWillNotServeDoesNotCostTheOthers(t *testing.T) {
	f := newFake(t)
	stubborn := f.file(0)
	f.refusePath = func(path string) bool { return path == "/ipfs/"+stubborn.String() }
	g := f.patient()
	g.Backoff = 50 * time.Millisecond
	g.Patience = 2 * time.Second

	const others, workers = 12, 4
	jobs := make(chan cid.Cid, others+1)
	jobs <- stubborn
	for i := 1; i <= others; i++ {
		jobs <- f.file(int64(i))
	}
	close(jobs)
	var stubbornErr error
	var took time.Duration
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range jobs {
				start := time.Now()
				err := fetch(t, context.Background(), g, c)
				switch {
				case c == stubborn:
					stubbornErr, took = err, time.Since(start)
				case err != nil:
					t.Errorf("a file the gateway serves: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	if !errors.Is(stubbornErr, gateway.ErrLimited) || errors.Is(stubbornErr, gateway.ErrNotAsked) ||
		!strings.Contains(stubbornErr.Error(), "HTTP 429") || !strings.Contains(stubbornErr.Error(), "asked ") {
		t.Fatalf("the refused file: %v", stubbornErr)
	}
	// Refused at 0, 50, 150 and 350ms; the next rest would end past the
	// half second that is the file's share.
	if took >= g.Patience {
		t.Fatalf("the refused file was asked for during %s, the whole patience of %s", took, g.Patience)
	}
	f.set(func() {
		if n := f.refusedBy["/ipfs/"+stubborn.String()]; n < 2 {
			t.Errorf("the refused file was asked for %d times, want it asked again", n)
		}
	})
}

// Answers start the account afresh: a gateway that refuses every other
// request for longer than the patience is waited for every time.
func TestPatientKeepsOnWhileTheGatewayAnswersNowAndThen(t *testing.T) {
	f := newFake(t)
	f.refuse = func(n int) bool { return n%2 == 1 }
	g := f.patient()
	g.Backoff = 20 * time.Millisecond
	g.Patience = 800 * time.Millisecond
	var w waits
	w.watch(g)
	const files = 50
	start := time.Now()
	for i := range files {
		mustFetch(t, g, f.file(int64(i)))
	}
	if n, got := f.count(), w.all(); n != 2*files || len(got) != files {
		t.Fatalf("%d requests and %d waits, want %d and %d", n, len(got), 2*files, files)
	}
	if got := time.Since(start); got < g.Patience {
		t.Fatalf("took %s, less than the patience of %s", got, g.Patience)
	}
}

func TestOneRefusalMetByManyWorkersIsOnePause(t *testing.T) {
	const workers = 4
	f := newFake(t)
	// The first four requests are held until all four have arrived, then all
	// refused: the gateway started refusing while they were on their way.
	arrived := make(chan struct{})
	var seen atomic.Int32
	f.hold = func(n int) {
		if n > workers {
			return
		}
		if seen.Add(1) == workers {
			close(arrived)
		}
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
		}
	}
	f.refuse = func(n int) bool { return n <= workers }
	g := f.patient()
	g.Backoff = 30 * time.Millisecond
	var w waits
	w.watch(g)

	var cids []cid.Cid
	for i := range workers {
		cids = append(cids, f.file(int64(i)))
	}
	var wg sync.WaitGroup
	for _, c := range cids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fetch(t, context.Background(), g, c); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	// One refusal, with one pause, not four with pauses of 30, 60, 120 and
	// 240ms.
	if got := w.all(); len(got) != 1 || got[0] != 30*time.Millisecond {
		t.Fatalf("waits %v, want one of 30ms", got)
	}
	if n := f.count(); n != 2*workers {
		t.Fatalf("%d requests, want %d", n, 2*workers)
	}
}

// Several workers ask a gateway that answers one request in four. Every
// answer goes to a file, so 24 files take exactly 96 requests, and none is
// given up on.
func TestPatientWorkersAllGetTheirAnswers(t *testing.T) {
	f := newFake(t)
	f.refuse = func(n int) bool { return n%4 != 0 }
	g := f.patient()
	// A file queued behind the others may wait longer than a quarter of the
	// patience on a slow machine, and is then given back its refusal. This
	// test is about the number of requests, so the patience is out of reach.
	g.Patience = time.Hour
	const files, workers = 24, 4
	jobs := make(chan cid.Cid, files)
	for i := range files {
		jobs <- f.file(int64(i))
	}
	close(jobs)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range jobs {
				if err := fetch(t, context.Background(), g, c); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if n := f.count(); n != 4*files {
		t.Fatalf("%d requests, want %d", n, 4*files)
	}
}

// A refused file asks again before any other file is asked for. Here the
// gateway refuses requests 1 and 3: the refused file gets the answer at
// request 2 unless another file is let in ahead of it.
func TestRefusedFileAsksAgainBeforeAnyOther(t *testing.T) {
	for round := range 6 {
		f := newFake(t)
		f.refuse = func(n int) bool { return n == 1 || n == 3 }
		g := f.patient()
		g.Backoff = 30 * time.Millisecond
		g.Pace = 5 * time.Millisecond
		first, other := f.file(1), f.file(2)
		var wg sync.WaitGroup
		wg.Add(2)
		// The other file is asked for while the first waits to ask again.
		var once sync.Once
		g.OnLimited = func(time.Duration) {
			once.Do(func() {
				go func() {
					defer wg.Done()
					if err := fetch(t, context.Background(), g, other); err != nil {
						t.Error(err)
					}
				}()
			})
		}
		go func() {
			defer wg.Done()
			if err := fetch(t, context.Background(), g, first); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		f.set(func() {
			if n := f.refusedBy["/ipfs/"+first.String()]; n != 1 || f.calls != 4 {
				t.Fatalf("round %d: the first file was refused %d times in %d requests, want once in 4: %v",
					round, n, f.calls, f.refusedBy)
			}
		})
	}
}

// After a refusal that four workers met together, one request goes out at a
// time: each of the four asks again only when the one before it has been
// answered.
func TestRefusedFilesAskAgainOneAtATime(t *testing.T) {
	const workers = 4
	f := newFake(t)
	arrived := make(chan struct{})
	var seen atomic.Int32
	f.hold = func(n int) {
		if n <= workers {
			if seen.Add(1) == workers {
				close(arrived)
			}
			select {
			case <-arrived:
			case <-time.After(5 * time.Second):
			}
			return
		}
		time.Sleep(150 * time.Millisecond) // every later request is answered slowly
	}
	f.refuse = func(n int) bool { return n <= workers }
	g := f.patient()
	g.Backoff = 30 * time.Millisecond
	var wg sync.WaitGroup
	for i := range workers {
		c := f.file(int64(i))
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fetch(t, context.Background(), g, c); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	at := f.times()
	if len(at) != 2*workers {
		t.Fatalf("%d requests, want %d", len(at), 2*workers)
	}
	// Requests 5 to 8 take 150ms each to be answered.
	for i := workers + 1; i < len(at); i++ {
		if gap := at[i].Sub(at[i-1]); gap < 100*time.Millisecond {
			t.Errorf("request %d came %s after request %d, before that one was answered", i+1, gap, i)
		}
	}
}

// A worker waiting for the refused files to be through is woken when they
// are, also when another refused file joined them after it began to wait.
func TestWaitingFileIsWokenAfterALaterRefusal(t *testing.T) {
	f := newFake(t)
	release := make(chan struct{})
	f.hold = func(n int) {
		if n == 1 {
			<-release
		}
	}
	f.refuse = func(n int) bool { return n <= 2 }
	g := f.patient()
	g.Backoff = 50 * time.Millisecond
	a, b, c := f.file(1), f.file(2), f.file(3)
	done := make(chan error, 3)
	go func() { done <- fetch(t, context.Background(), g, b) }() // held, then refused
	for f.count() < 1 {
		time.Sleep(time.Millisecond)
	}
	var once sync.Once
	g.OnLimited = func(time.Duration) {
		once.Do(func() {
			// C begins to wait for the refused files to be through, and
			// then B's refusal arrives.
			go func() { done <- fetch(t, context.Background(), g, c) }()
			go func() { time.Sleep(20 * time.Millisecond); close(release) }()
		})
	}
	go func() { done <- fetch(t, context.Background(), g, a) }() // refused at once
	for range 3 {
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("a fetch never returned; %d requests", f.count())
		}
	}
}

// A caller whose own context ends stops waiting, although the refused file
// that is asking again belongs to another caller and still waits. floor:
// the caller was refused too and waits for its turn to ask again. clear: it
// was not refused and waits for the refused files to be through.
func TestOwnContextEndsAWait(t *testing.T) {
	for _, mode := range []string{"floor", "clear"} {
		t.Run(mode, func(t *testing.T) {
			f := newFake(t)
			release := make(chan struct{})
			f.hold = func(n int) {
				if n == 1 && mode == "floor" {
					<-release
				}
			}
			f.refuse = func(int) bool { return true }
			g := f.patient()
			g.Backoff = 4 * time.Second
			g.Patience = time.Hour
			holderCtx, stopHolder := context.WithCancel(context.Background())
			defer stopHolder()
			mine, stopMine := context.WithCancel(context.Background())
			defer stopMine()
			mineErr := make(chan error, 1)
			holderErr := make(chan error, 1)
			var once sync.Once
			g.OnLimited = func(time.Duration) {
				once.Do(func() {
					if mode == "floor" {
						close(release)
					} else {
						go func() { mineErr <- fetch(t, mine, g, f.file(2)) }()
					}
				})
			}
			if mode == "floor" {
				go func() { mineErr <- fetch(t, mine, g, f.file(2)) }()
				for f.count() < 1 {
					time.Sleep(time.Millisecond)
				}
			}
			go func() { holderErr <- fetch(t, holderCtx, g, f.file(1)) }()
			time.Sleep(300 * time.Millisecond)
			stopMine()
			select {
			case err := <-mineErr:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("err = %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Errorf("still waiting two seconds after its own context ended; %d requests", f.count())
			}
			stopHolder()
			if err := <-holderErr; !errors.Is(err, context.Canceled) {
				t.Errorf("the other caller: %v", err)
			}
		})
	}
}

// The refused file that is asking again gets no answer at all: the
// connection is cut, or nothing comes within Idle. The other refused file
// and a file waiting behind both go on.
func TestRefusedFileThatGetsNoAnswerLetsTheOthersOn(t *testing.T) {
	for _, mode := range []string{"cut", "idle"} {
		t.Run(mode, func(t *testing.T) {
			f := newFake(t)
			inner := f.srv.Config.Handler
			var n atomic.Int32
			f.srv.Config.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				k := n.Add(1)
				switch {
				case k <= 2:
					rw.WriteHeader(http.StatusTooManyRequests)
				case k == 3 && mode == "cut":
					c, _, _ := rw.(http.Hijacker).Hijack()
					c.Close()
				case k == 3:
					time.Sleep(400 * time.Millisecond)
					rw.WriteHeader(http.StatusTooManyRequests)
				default:
					inner.ServeHTTP(rw, r)
				}
			})
			g := f.patient()
			g.Backoff = 30 * time.Millisecond
			g.Idle = 200 * time.Millisecond
			res := make(chan error, 3)
			var once sync.Once
			g.OnLimited = func(time.Duration) {
				once.Do(func() { go func() { res <- fetch(t, context.Background(), g, f.file(3)) }() })
			}
			for i := range 2 {
				c := f.file(int64(i))
				go func() { res <- fetch(t, context.Background(), g, c) }()
			}
			failed := 0
			for range 3 {
				select {
				case err := <-res:
					if err != nil {
						failed++
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("a fetch never returned; %d requests", n.Load())
				}
			}
			// Only the file whose request got no answer may have failed.
			if failed > 1 {
				t.Fatalf("%d of 3 fetches failed", failed)
			}
		})
	}
}

// A gateway that refuses nothing is asked by all workers side by side, also
// by a patient client: its slow "not found" answers must not queue up.
func TestPatientClientAsksSideBySideUnlessRefused(t *testing.T) {
	const workers = 4
	f := newFake(t)
	// Every request is held until four are in flight at once.
	arrived := make(chan struct{})
	var seen atomic.Int32
	f.hold = func(int) {
		if seen.Add(1) == workers {
			close(arrived)
		}
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			t.Error("the requests came one at a time")
		}
	}
	g := f.patient()
	var wg sync.WaitGroup
	for i := range workers {
		c := f.file(int64(i))
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fetch(t, context.Background(), g, c); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

// One question at a time does not mean one transfer at a time: the next
// file is asked for as soon as the gateway has begun to answer the last.
func TestPatientTransfersRunSideBySide(t *testing.T) {
	dag := testutil.NewMemDAG()
	a := testutil.ImportFile(t, dag, testutil.RandomBytes(1, 1000), testutil.KuboDefault)
	b := testutil.ImportFile(t, dag, testutil.RandomBytes(2, 1000), testutil.KuboDefault)
	second := make(chan struct{})
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch n.Add(1) {
		case 1:
			// The first file is refused, so it asks again with the floor.
			rw.WriteHeader(http.StatusTooManyRequests)
			return
		case 2:
			// Its second request is answered, and the transfer waits for
			// the other file's request to arrive.
			rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
			rw.WriteHeader(http.StatusOK)
			rw.(http.Flusher).Flush()
			select {
			case <-second:
			case <-time.After(5 * time.Second):
				t.Error("no other request while the first transfer was running")
			}
		default:
			rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
			close(second)
		}
		rw.Write(testutil.CAR(t, dag, cid.MustParse(strings.TrimPrefix(r.URL.Path, "/ipfs/"))))
	}))
	defer srv.Close()
	g := gateway.New(srv.URL)
	g.Pace = 0
	g.Backoff = 0
	g.Idle = 10 * time.Second
	g.SetPatient(true)
	var wg sync.WaitGroup
	wg.Add(2)
	// The other file is asked for once the first has been refused.
	g.OnLimited = func(time.Duration) {
		go func() {
			defer wg.Done()
			if err := fetch(t, context.Background(), g, b); err != nil {
				t.Error(err)
			}
		}()
	}
	go func() {
		defer wg.Done()
		if err := fetch(t, context.Background(), g, a); err != nil {
			t.Error(err)
		}
	}()
	wg.Wait()
	if got := n.Load(); got != 3 {
		t.Fatalf("%d requests, want 3", got)
	}
}

// A rest that began before the client was patient is reported when a
// patient worker waits for it, once, however many workers wait.
func TestRestCarriedIntoThePatientPassIsReported(t *testing.T) {
	f := newFake(t)
	f.refuse = func(n int) bool { return n == 1 }
	f.retryAfter = "1"
	g := f.client()
	var w waits
	w.watch(g)
	mustBeLimited(t, g, f.file(0))
	if got := w.all(); len(got) != 0 {
		t.Fatalf("waits %v before the client was patient", got)
	}
	g.SetPatient(true)
	start := time.Now()
	var wg sync.WaitGroup
	for i := range 3 {
		c := f.file(int64(i))
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fetch(t, context.Background(), g, c); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	got := w.all()
	if len(got) != 1 || got[0] <= 0 || got[0] > time.Second {
		t.Fatalf("waits %v, want one of a second at most", got)
	}
	if spent := time.Since(start); spent < got[0] {
		t.Fatalf("asked after %s, before the rest of %s was over", spent, got[0])
	}
	if n := f.count(); n != 4 {
		t.Fatalf("%d requests, want 4", n)
	}
}

// The last pass starts its own account. A gateway that refused for longer
// than the patience during the first pass is still waited for and asked.
func TestSetPatientStartsAfresh(t *testing.T) {
	f := newFake(t)
	f.refuse = func(n int) bool { return n <= 2 }
	g := f.client()
	g.Backoff = 150 * time.Millisecond
	g.Patience = 350 * time.Millisecond
	mustBeLimited(t, g, f.file(1)) // refused: rest of 150ms
	time.Sleep(200 * time.Millisecond)
	mustBeLimited(t, g, f.file(1)) // refused again: rest of 300ms, 500ms after the first
	if n := f.count(); n != 2 {
		t.Fatalf("%d requests, want 2", n)
	}
	g.SetPatient(true)
	mustFetch(t, g, f.file(1))
	at := f.times()
	if len(at) != 3 {
		t.Fatalf("%d requests, want 3", len(at))
	}
	if gap := at[2].Sub(at[1]); gap < 300*time.Millisecond {
		t.Fatalf("asked %s after the second refusal, before its rest of 300ms was over", gap)
	}
}

// Whether a refusal is news depends on the order of the turns, never on the
// clock: on Windows two events in one clock tick carry equal times. All of
// this happens with no time passing between the calls.
func TestRefusalIsNewOnlyForATurnGivenAfterTheLastRefusal(t *testing.T) {
	g := gateway.New("https://example.invalid")
	first, second := g.GiveTurn(), g.GiveTurn()
	if !g.RefuseTurn(first) {
		t.Fatal("the first refusal is news")
	}
	if g.RefuseTurn(second) {
		t.Fatal("a refusal of a turn given before the last refusal was recorded is not news")
	}
	if g.RefuseTurn(first) {
		t.Fatal("the same turn refused again is not news")
	}
	third := g.GiveTurn()
	if !g.RefuseTurn(third) {
		t.Fatal("a refusal of a turn given after the last refusal is news")
	}
	if g.RefuseTurn(third) {
		t.Fatal("the same turn refused twice is news once")
	}
}

func TestDefaultListLeavesOutTheGatewayThatIsDown(t *testing.T) {
	for _, base := range gateway.Default {
		if strings.Contains(base, "trustless-gateway.link") {
			t.Fatalf("%s is in the default list", base)
		}
	}
	if len(gateway.Default) == 0 {
		t.Fatal("the default list is empty")
	}
}

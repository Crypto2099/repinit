package backup_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/backup"
	"github.com/crypto2099/repinit/internal/blockfrost"
	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/kubo"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/testutil"
)

// world is a set of fake services and the content they hold.
type world struct {
	t       *testing.T
	dag     *testutil.MemDAG
	onGW    map[string]bool   // CIDs the public gateway can serve
	files   map[string][]byte // file bytes Blockfrost's gateway returns
	onKubo  map[string]bool   // CIDs the user's node can find
	gwCalls atomic.Int32
	// gwRefuse, if set, picks the gateway requests (numbered from 1) that
	// are answered "too many requests". gwRefuseCID does so by the CID
	// asked for, and gwMissing picks requests answered as not found.
	gwRefuse    func(n int32) bool
	gwRefuseCID func(c string) bool
	gwMissing   func(n int32) bool
	bfCode      int // if set, Blockfrost's gateway answers with this status

	gw, bf, kubo *httptest.Server
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, dag: testutil.NewMemDAG(), onGW: map[string]bool{}, files: map[string][]byte{}, onKubo: map[string]bool{}}
	w.gw = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		n := w.gwCalls.Add(1)
		c := strings.TrimPrefix(r.URL.Path, "/ipfs/")
		if (w.gwRefuse != nil && w.gwRefuse(n)) || (w.gwRefuseCID != nil && w.gwRefuseCID(c)) {
			rw.Header().Set("Content-Type", "text/html")
			rw.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.URL.Query().Get("format") != "car" || !w.onGW[c] || (w.gwMissing != nil && w.gwMissing(n)) {
			rw.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		rw.Write(testutil.CAR(t, w.dag, cid.MustParse(c)))
	}))
	w.bf = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("Blockfrost got a %s", r.Method)
		}
		if w.bfCode != 0 {
			rw.WriteHeader(w.bfCode)
			return
		}
		b, ok := w.files[strings.TrimPrefix(r.URL.Path, "/ipfs/gateway/")]
		if !ok {
			rw.WriteHeader(http.StatusNotFound)
			rw.Write([]byte(`{"status_code":404,"message":"not found"}`))
			return
		}
		rw.Write(b)
	}))
	w.kubo = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			rw.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		c := r.URL.Query().Get("arg")
		switch r.URL.Path {
		case "/api/v0/pin/add":
			if !w.onKubo[c] {
				rw.WriteHeader(500)
				rw.Write([]byte(`{"Message":"context deadline exceeded","Code":0,"Type":"error"}`))
				return
			}
			rw.Write([]byte(`{"Progress":1}` + "\n" + `{"Pins":["` + c + `"]}` + "\n"))
		case "/api/v0/dag/export":
			rw.Write(testutil.CAR(t, w.dag, cid.MustParse(c)))
		default:
			rw.WriteHeader(404)
		}
	}))
	t.Cleanup(func() { w.gw.Close(); w.bf.Close(); w.kubo.Close() })
	return w
}

func (w *world) gatewaySource() backup.Source {
	return backup.GatewaySource{G: w.gatewayClient()}
}

// gatewayClient is a client for the fake gateway with no pacing and no rest
// after a refusal. In the last pass it gives up on a gateway that has only
// refused for two seconds.
func (w *world) gatewayClient() *gateway.Client {
	g := gateway.New(w.gw.URL)
	g.Idle = 5 * time.Second
	g.Pace = 0
	g.Backoff = 0
	g.Patience = 2 * time.Second
	return g
}

func (w *world) kuboSource() backup.Source {
	k, err := kubo.New(w.kubo.URL)
	if err != nil {
		w.t.Fatal(err)
	}
	return backup.KuboSource{K: k}
}

func (w *world) rebuildSource() backup.Source {
	bf := blockfrost.New("ipfsTEST")
	bf.BaseURL = w.bf.URL
	bf.Backoff = time.Millisecond
	return backup.RebuildSource{BF: bf}
}

func (w *world) file(seed int64, size int) string {
	data := testutil.RandomBytes(seed, size)
	c := testutil.ImportFile(w.t, w.dag, data, testutil.KuboDefault).String()
	w.files[c] = data
	return c
}

func newManifest(t *testing.T, pins map[string]string) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.Update(func(m *manifest.Manifest) error {
		for c, state := range pins {
			m.Add(&manifest.Pin{CID: c, State: state})
		}
		return nil
	})
	return m
}

func backupOf(m *manifest.Manifest, c string) *manifest.Backup {
	var b *manifest.Backup
	m.View(func(m *manifest.Manifest) { b = m.Get(c).Backup })
	return b
}

func TestEachSourceIsUsedAndEveryCARVerifies(t *testing.T) {
	w := newWorld(t)
	onGateway := w.file(1, 600_000)
	w.onGW[onGateway] = true
	onlyBlockfrost := w.file(2, 300_000)
	onKubo := w.file(3, 1000)
	delete(w.files, onKubo)
	w.onKubo[onKubo] = true
	dir := testutil.ImportDir(t, w.dag, map[string][]byte{"x": []byte("x")}).String()
	queued := w.file(4, 10) // content exists although Blockfrost does not say pinned

	m := newManifest(t, map[string]string{
		onGateway: "pinned", onlyBlockfrost: "pinned", onKubo: "pinned", dir: "pinned", queued: "queued",
	})
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources:     []backup.Source{w.gatewaySource(), w.kuboSource(), w.rebuildSource()},
		Concurrency: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 5 || res.BackedUp != 4 || res.Failed != 1 || res.Stopped != nil {
		t.Fatalf("result %+v", res)
	}
	for c, want := range map[string]string{onGateway: "gateway", onKubo: "your IPFS node", onlyBlockfrost: "Blockfrost download"} {
		b := backupOf(m, c)
		if b.Status != manifest.BackupOK || !strings.HasPrefix(b.Source, want) {
			t.Errorf("%s: %+v, want source %q", c, b, want)
		}
		if _, err := carfile.VerifyFile(m.AbsPath(b.CAR), cid.MustParse(c)); err != nil {
			t.Errorf("%s: CAR does not verify: %v", c, err)
		}
	}
	if b := backupOf(m, dir); b.Status != manifest.BackupFailed || len(b.Attempts) != 3 {
		t.Errorf("directory: %+v", b)
	}
	if b := backupOf(m, queued); b == nil || b.Status != manifest.BackupOK {
		t.Errorf("a queued pin with findable content was not backed up: %+v", b)
	}
	left, _ := os.ReadDir(m.AbsPath(backup.TmpDir))
	if len(left) != 0 {
		t.Errorf("scratch files left: %v", left)
	}
}

func TestSecondRunSkipsFinishedWork(t *testing.T) {
	w := newWorld(t)
	c := w.file(5, 1000)
	m := newManifest(t, map[string]string{c: "pinned"})
	cfg := backup.Config{Sources: []backup.Source{w.rebuildSource()}, Concurrency: 1}
	if res, _ := backup.Run(context.Background(), m, cfg); res.BackedUp != 1 {
		t.Fatalf("first run %+v", res)
	}
	w.bfCode = 500 // any further download would fail
	res, _ := backup.Run(context.Background(), m, cfg)
	if res.AlreadyDone != 1 || res.BackedUp != 0 || res.Failed != 0 {
		t.Fatalf("second run %+v", res)
	}
}

func TestUnreachableGatewayIsSetAsideThenRetried(t *testing.T) {
	w := newWorld(t)
	m, err := manifest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Six files, then a directory nothing but the gateway could produce. The
	// order is fixed so the gateway is set aside before the directory.
	var order []string
	for i := range 6 {
		order = append(order, w.file(int64(10+i), 1000))
	}
	dir := testutil.ImportDir(t, w.dag, map[string][]byte{"y": []byte("y")}).String()
	order = append(order, dir)
	m.Update(func(m *manifest.Manifest) error {
		for _, c := range order {
			m.Add(&manifest.Pin{CID: c, State: "pinned"})
		}
		return nil
	})

	var asides int
	res, _ := backup.Run(context.Background(), m, backup.Config{
		Sources:       []backup.Source{w.gatewaySource(), w.rebuildSource()},
		Concurrency:   1,
		SetAsideAfter: 2,
		OnEvent: func(e backup.Event) {
			if e.Kind == backup.EvSetAside {
				asides++
			}
		},
	})
	if res.BackedUp != 6 || res.Failed != 1 || asides != 1 || len(res.SetAside) != 1 {
		t.Fatalf("result %+v, set aside %d times", res, asides)
	}
	// Two failures set the gateway aside; the directory, which nothing else
	// could produce, was then retried with it once.
	if n := w.gwCalls.Load(); n != 3 {
		t.Fatalf("gateway called %d times", n)
	}
	b := backupOf(m, dir)
	if b.Status != manifest.BackupFailed || b.Attempts[len(b.Attempts)-1].Source != w.gatewaySource().Name() {
		t.Fatalf("directory attempts: %+v", b.Attempts)
	}
}

func TestQuotaStopsTheRunWithoutRecordingFailures(t *testing.T) {
	w := newWorld(t)
	a, b := w.file(20, 1000), w.file(21, 1000)
	w.bfCode = http.StatusPaymentRequired
	m := newManifest(t, map[string]string{a: "pinned", b: "pinned"})
	res, _ := backup.Run(context.Background(), m, backup.Config{
		Sources: []backup.Source{w.rebuildSource()}, Concurrency: 1,
	})
	var q blockfrost.QuotaError
	if !errors.As(res.Stopped, &q) {
		t.Fatalf("Stopped = %v", res.Stopped)
	}
	if res.Failed != 0 || res.Remaining != 2 {
		t.Fatalf("result %+v", res)
	}
	if backupOf(m, a) != nil || backupOf(m, b) != nil {
		t.Fatal("a stop was recorded as a failure")
	}
}

func TestCorruptGatewayDataIsRejected(t *testing.T) {
	w := newWorld(t)
	c := w.file(30, 600_000)
	delete(w.files, c)
	// A gateway that sends a CAR with one block altered.
	bad := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b := testutil.CAR(t, w.dag, cid.MustParse(c))
		b[len(b)-5] ^= 1
		rw.Header().Set("Content-Type", "application/vnd.ipld.car")
		rw.Write(b)
	}))
	defer bad.Close()
	m := newManifest(t, map[string]string{c: "pinned"})
	res, _ := backup.Run(context.Background(), m, backup.Config{
		Sources: []backup.Source{backup.GatewaySource{G: gateway.New(bad.URL)}}, Concurrency: 1,
	})
	if res.Failed != 1 {
		t.Fatalf("result %+v", res)
	}
	if !strings.Contains(backupOf(m, c).Attempts[0].Error, "does not match") {
		t.Fatalf("attempts %+v", backupOf(m, c).Attempts)
	}
	if _, err := os.Stat(m.AbsPath(manifest.CARPath(c))); !os.IsNotExist(err) {
		t.Fatal("a CAR was written from corrupt data")
	}
}

func TestDroppedPinIsStillBackedUp(t *testing.T) {
	w := newWorld(t)
	c := w.file(40, 1000)
	m := newManifest(t, map[string]string{c: "pinned"})
	m.Update(func(m *manifest.Manifest) error { m.Get(c).Gone = true; return nil })
	res, _ := backup.Run(context.Background(), m, backup.Config{Sources: []backup.Source{w.rebuildSource()}, Concurrency: 1})
	if res.BackedUp != 1 {
		t.Fatalf("result %+v", res)
	}
}

func TestTruncatedBackupIsRedone(t *testing.T) {
	w := newWorld(t)
	c := w.file(41, 600_000)
	m := newManifest(t, map[string]string{c: "pinned"})
	cfg := backup.Config{Sources: []backup.Source{w.rebuildSource()}, Concurrency: 1}
	backup.Run(context.Background(), m, cfg)
	path := m.AbsPath(backupOf(m, c).CAR)
	fi, _ := os.Stat(path)
	os.Truncate(path, fi.Size()/2)

	res, _ := backup.Run(context.Background(), m, cfg)
	if res.AlreadyDone != 0 || res.BackedUp != 1 {
		t.Fatalf("result %+v", res)
	}
	if _, err := carfile.VerifyFile(path, cid.MustParse(c)); err != nil {
		t.Fatalf("not repaired: %v", err)
	}
}

func TestGatewayIsSetAsideEvenAfterAnEarlySuccess(t *testing.T) {
	w := newWorld(t)
	m, _ := manifest.Open(t.TempDir())
	var order []string
	for i := range 8 {
		order = append(order, w.file(int64(50+i), 1000))
	}
	w.onGW[order[0]] = true // only the first is on the network
	m.Update(func(m *manifest.Manifest) error {
		for _, c := range order {
			m.Add(&manifest.Pin{CID: c, State: "pinned"})
		}
		return nil
	})
	res, _ := backup.Run(context.Background(), m, backup.Config{
		Sources:       []backup.Source{w.gatewaySource(), w.rebuildSource()},
		Concurrency:   1,
		SetAsideAfter: 3,
	})
	if res.BackedUp != 8 || len(res.SetAside) != 1 {
		t.Fatalf("result %+v", res)
	}
	if n := w.gwCalls.Load(); n != 4 {
		t.Fatalf("gateway called %d times, want 1 success and 3 misses", n)
	}
}

// orderedManifest lists n files as pinned, in a fixed order. With onGateway
// the public gateway has them.
func orderedManifest(t *testing.T, w *world, seed int64, n int, onGateway bool) (*manifest.Manifest, []string) {
	t.Helper()
	m, err := manifest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for i := range n {
		c := w.file(seed+int64(i), 1000)
		w.onGW[c] = onGateway
		order = append(order, c)
	}
	m.Update(func(m *manifest.Manifest) error {
		for _, c := range order {
			m.Add(&manifest.Pin{CID: c, State: "pinned"})
		}
		return nil
	})
	return m, order
}

// events counts what a run reports.
type events struct {
	slowed, failed, again, asides, retrying int
	slowedBeforeLastPass                    int
	retryTotals                             []int // how many files each later pass asked for
	bad                                     []string
}

func (ev *events) on(e backup.Event) {
	switch e.Kind {
	case backup.EvSlowed:
		ev.slowed++
		if ev.retrying == 0 {
			ev.slowedBeforeLastPass++
		}
		if e.Wait < 0 || !strings.HasPrefix(e.Source, "gateway ") {
			ev.bad = append(ev.bad, "slowed event with a bad wait or no gateway")
		}
	case backup.EvFailed:
		if e.Again {
			ev.again++
		} else {
			ev.failed++
		}
	case backup.EvSetAside:
		ev.asides++
	case backup.EvRetrying:
		ev.retrying++
		ev.retryTotals = append(ev.retryTotals, e.Total)
	}
}

// allBackedUp fails the test unless every CID has a backup that verifies.
func allBackedUp(t *testing.T, m *manifest.Manifest, order []string) {
	t.Helper()
	for _, c := range order {
		b := backupOf(m, c)
		if b == nil || b.Status != manifest.BackupOK {
			t.Errorf("%s: not backed up: %+v", c, b)
			continue
		}
		if _, err := carfile.VerifyFile(m.AbsPath(b.CAR), cid.MustParse(c)); err != nil {
			t.Errorf("%s: CAR does not verify: %v", c, err)
		}
	}
}

// The only gateway refuses a request now and then. A refusal says nothing
// about the file, so the files it met are asked for again at the end.
func TestRefusedFilesAreAskedForAgainAtTheEnd(t *testing.T) {
	w := newWorld(t)
	m, order := orderedManifest(t, w, 100, 12, true)
	w.gwRefuse = func(n int32) bool { return n == 5 || n == 11 }
	var ev events
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources:       []backup.Source{w.gatewaySource()},
		Concurrency:   1,
		SetAsideAfter: 2,
		OnEvent:       ev.on,
	})
	if err != nil {
		t.Fatal(err)
	}
	allBackedUp(t, m, order)
	if res.BackedUp != 12 || res.Failed != 0 || len(res.SetAside) != 0 {
		t.Fatalf("result %+v", res)
	}
	// Two files were held over, none was shown as failed, and the first
	// pass did not wait for the gateway.
	if ev.again != 2 || ev.failed != 0 || ev.retrying != 1 || ev.slowedBeforeLastPass != 0 || len(ev.bad) != 0 {
		t.Fatalf("events %+v", ev)
	}
	if n := w.gwCalls.Load(); n != 14 {
		t.Fatalf("%d requests, want 12 and the two asked again", n)
	}
	// The record keeps the refusal each of the two met on the way.
	for i, c := range order {
		a := backupOf(m, c).Attempts
		if held := i == 4 || i == 10; held != (len(a) == 1) {
			t.Errorf("file %d: attempts %+v", i, a)
		} else if held && !strings.Contains(a[0].Error, "HTTP 429") {
			t.Errorf("file %d: attempts %+v", i, a)
		}
	}
}

// A gateway that refuses two requests in three is the only place that has
// the files. Refusals alone must not cost a file.
func TestHeavyRefusalsFromTheOnlySourceLoseNothing(t *testing.T) {
	for _, workers := range []int{1, 4} {
		t.Run(fmt.Sprintf("%d workers", workers), func(t *testing.T) {
			w := newWorld(t)
			m, order := orderedManifest(t, w, 100, 20, true)
			w.gwRefuse = func(n int32) bool { return n%3 != 0 }
			var ev events
			// A file refused more than once is held over once it has used
			// a quarter of the patience, however slowly the machine ran.
			// This test is about refusals costing no file, not about that
			// bound, so the patience is out of reach.
			g := w.gatewayClient()
			g.Patience = time.Hour
			res, err := backup.Run(context.Background(), m, backup.Config{
				Sources:       []backup.Source{backup.GatewaySource{G: g}},
				Concurrency:   workers,
				SetAsideAfter: 5,
				OnEvent:       ev.on,
			})
			if err != nil {
				t.Fatal(err)
			}
			allBackedUp(t, m, order)
			if res.BackedUp != 20 || res.Failed != 0 || res.Remaining != 0 {
				t.Fatalf("result %+v", res)
			}
			if ev.retrying != 1 || ev.failed != 0 || ev.slowedBeforeLastPass != 0 {
				t.Fatalf("events %+v", ev)
			}
			// Every third request is answered and every answer saves a
			// file, unless the gateway was set aside and files skipped it.
			if n := w.gwCalls.Load(); n > 60 {
				t.Fatalf("%d requests, want 60 at most", n)
			}
		})
	}
}

func TestGatewayThatKeepsRefusingIsSetAside(t *testing.T) {
	w := newWorld(t)
	m, order := orderedManifest(t, w, 300, 6, true)
	w.gwRefuse = func(int32) bool { return true }
	var ev events
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources:       []backup.Source{w.gatewaySource(), w.rebuildSource()},
		Concurrency:   1,
		SetAsideAfter: 2,
		OnEvent:       ev.on,
	})
	if err != nil {
		t.Fatal(err)
	}
	allBackedUp(t, m, order)
	if res.BackedUp != 6 || res.Failed != 0 || ev.asides != 1 || len(res.SetAside) != 1 {
		t.Fatalf("result %+v, events %+v", res, ev)
	}
	// Two files were refused, which set the gateway aside. Every file was
	// rebuilt, so nothing was asked of it again.
	if n := w.gwCalls.Load(); n != 2 {
		t.Fatalf("gateway asked %d times, want 2", n)
	}
	if ev.slowed != 0 || ev.retrying != 0 {
		t.Fatalf("events %+v", ev)
	}
}

// One refusal leaves the gateway alone for a while. Files turned away from
// it meanwhile were never asked for there, so they do not count as its
// failures and do not get it set aside.
func TestFilesTurnedAwayDoNotSetAGatewayAside(t *testing.T) {
	w := newWorld(t)
	m, order := orderedManifest(t, w, 350, 8, true)
	w.gwRefuse = func(n int32) bool { return n == 1 }
	g := w.gatewayClient()
	g.Backoff = time.Hour
	var ev events
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources:       []backup.Source{backup.GatewaySource{G: g}, w.rebuildSource()},
		Concurrency:   1,
		SetAsideAfter: 2,
		OnEvent:       ev.on,
	})
	if err != nil {
		t.Fatal(err)
	}
	allBackedUp(t, m, order)
	if res.BackedUp != 8 || ev.asides != 0 || len(res.SetAside) != 0 {
		t.Fatalf("result %+v, events %+v", res, ev)
	}
	if n := w.gwCalls.Load(); n != 1 {
		t.Fatalf("gateway asked %d times while it was being left alone, want 1", n)
	}
}

// The files whose refusals got a gateway set aside were never answered for.
// They are asked for again at the end like the files that skipped it.
func TestFilesRefusedBeforeAGatewayIsSetAsideAreAskedForAgain(t *testing.T) {
	w := newWorld(t)
	m, order := orderedManifest(t, w, 400, 6, true)
	w.gwRefuse = func(n int32) bool { return n <= 6 }
	var ev events
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources:       []backup.Source{w.gatewaySource()},
		Concurrency:   1,
		SetAsideAfter: 2,
		OnEvent:       ev.on,
	})
	if err != nil {
		t.Fatal(err)
	}
	allBackedUp(t, m, order)
	if res.BackedUp != 6 || res.Failed != 0 || ev.asides != 1 || len(res.SetAside) != 1 {
		t.Fatalf("result %+v, events %+v", res, ev)
	}
	// Two refusals set the gateway aside. At the end the first file is
	// refused four more times before its answer, and five answers follow.
	if n := w.gwCalls.Load(); n != 12 {
		t.Fatalf("%d requests, want 12", n)
	}
	if ev.again != 6 || ev.failed != 0 || ev.slowed != 4 || ev.slowedBeforeLastPass != 0 {
		t.Fatalf("events %+v", ev)
	}
	b := backupOf(m, order[0])
	if len(b.Attempts) == 0 || !strings.Contains(b.Attempts[0].Error, "HTTP 429") {
		t.Fatalf("attempts of the first file: %+v", b.Attempts)
	}
}

// The first gateway answers one request in four. A healthy gateway behind it
// has every file. No worker waits for the first: a refused file goes
// straight on.
func TestGatewayThatRefusesMostRequestsDoesNotHoldUpTheRun(t *testing.T) {
	w := newWorld(t)
	m, order := orderedManifest(t, w, 500, 40, true)
	w.gwRefuse = func(n int32) bool { return n%4 != 0 }
	healthy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		rw.Write(testutil.CAR(t, w.dag, cid.MustParse(strings.TrimPrefix(r.URL.Path, "/ipfs/"))))
	}))
	defer healthy.Close()
	second := gateway.New(healthy.URL)
	second.Pace = 0

	var ev events
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources:       []backup.Source{w.gatewaySource(), backup.GatewaySource{G: second}},
		Concurrency:   4,
		SetAsideAfter: 5,
		OnEvent:       ev.on,
	})
	if err != nil {
		t.Fatal(err)
	}
	allBackedUp(t, m, order)
	if res.BackedUp != 40 || res.Failed != 0 {
		t.Fatalf("result %+v", res)
	}
	// No wait, no file held over, and no more than one request to the first
	// gateway for each file.
	if ev.slowed != 0 || ev.again != 0 || ev.failed != 0 || ev.retrying != 0 {
		t.Fatalf("events %+v", ev)
	}
	if n := w.gwCalls.Load(); n > 40 {
		t.Fatalf("%d requests to the gateway that refuses, want 40 at most", n)
	}
}

// At the end the only gateway still does nothing but refuse. It is given up
// on when its patience is used up, the run ends, and the files are recorded
// as failed with the reason.
func TestLastPassGivesUpOnAGatewayThatOnlyRefuses(t *testing.T) {
	w := newWorld(t)
	m, order := orderedManifest(t, w, 600, 8, true)
	w.gwRefuse = func(int32) bool { return true }
	g := w.gatewayClient()
	g.Backoff = 100 * time.Millisecond
	g.Patience = 500 * time.Millisecond
	var ev events
	var atFinal int32 = -1 // the gateway's requests when the final pass began
	start := time.Now()
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources:     []backup.Source{backup.GatewaySource{G: g}},
		Concurrency: 4,
		OnEvent: func(e backup.Event) {
			ev.on(e)
			if e.Kind == backup.EvRetrying && ev.retrying == 2 {
				atFinal = w.gwCalls.Load()
			}
		},
		SetAsideAfter: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := time.Since(start); got > 30*time.Second {
		t.Fatalf("the run took %s", got)
	}
	if res.BackedUp != 0 || res.Failed != 8 || res.Remaining != 0 || res.Stopped != nil {
		t.Fatalf("result %+v", res)
	}
	if ev.retrying < 1 || ev.failed != 8 || ev.slowed == 0 {
		t.Fatalf("events %+v", ev)
	}
	// Files that were turned away without a request, because the gateway
	// had been given up on, are not asked for once more.
	if len(ev.retryTotals) > 1 && ev.retryTotals[1] >= ev.retryTotals[0] {
		t.Fatalf("later passes asked for %v files", ev.retryTotals)
	}
	// The final pass gives a gateway that was given up on no new patience:
	// each file it is asked for is sent one request and, refused, returns at
	// once instead of waiting and asking again. A gateway that was still
	// being left alone would be sent fewer. The count is independent of how
	// long the machine took between the passes, which decides only whether
	// the gateway's rest had ended by then.
	if n := w.gwCalls.Load(); atFinal >= 0 && len(ev.retryTotals) > 1 && int(n-atFinal) > ev.retryTotals[1] {
		t.Fatalf("%d requests in the final pass for %d files, to a gateway that had been given up on", n-atFinal, ev.retryTotals[1])
	}
	for _, c := range order {
		a := backupOf(m, c).Attempts
		if len(a) < 2 {
			t.Errorf("%s: attempts %+v, want one from each pass", c, a)
			continue
		}
		for _, at := range a {
			if !strings.Contains(at.Error, "limiting how many requests") {
				t.Errorf("%s: attempt %+v", c, at)
			}
		}
	}
}

// A file that every source has answered for is not asked for again.
func TestFileEverySourceAnsweredForIsNotAskedForAgain(t *testing.T) {
	w := newWorld(t)
	m, _ := orderedManifest(t, w, 700, 3, false) // the gateway answers 504 for each
	var ev events
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources:       []backup.Source{w.gatewaySource()},
		Concurrency:   1,
		SetAsideAfter: 5,
		OnEvent:       ev.on,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Failed != 3 || ev.failed != 3 || ev.again != 0 || ev.retrying != 0 {
		t.Fatalf("result %+v, events %+v", res, ev)
	}
	if n := w.gwCalls.Load(); n != 3 {
		t.Fatalf("%d requests, want one for each file", n)
	}
}

// A run that Blockfrost stops has no later pass, although a file is waiting
// for one: it stays as it is for the next run.
func TestNoLaterPassAfterAStop(t *testing.T) {
	w := newWorld(t)
	m, _ := orderedManifest(t, w, 800, 3, true)
	// The gateway refuses the first file, and Blockfrost does not have it,
	// so it waits for the last pass. For the second the gateway finds
	// nothing, and Blockfrost answers that the day's quota is used up.
	w.gwRefuse = func(n int32) bool { return n == 1 }
	w.gwMissing = func(n int32) bool { return n == 2 }
	bfCalls := 0
	w.bf.Config.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		bfCalls++
		if bfCalls == 1 {
			rw.WriteHeader(http.StatusNotFound)
			rw.Write([]byte(`{"status_code":404,"message":"not found"}`))
			return
		}
		rw.WriteHeader(http.StatusPaymentRequired)
	})
	var ev events
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources:       []backup.Source{w.gatewaySource(), w.rebuildSource()},
		Concurrency:   1,
		SetAsideAfter: 5,
		OnEvent:       ev.on,
	})
	if err != nil {
		t.Fatal(err)
	}
	var q blockfrost.QuotaError
	if !errors.As(res.Stopped, &q) {
		t.Fatalf("Stopped = %v", res.Stopped)
	}
	if ev.again != 1 || ev.retrying != 0 || bfCalls != 2 {
		t.Fatalf("events %+v, %d Blockfrost requests", ev, bfCalls)
	}
	if n := w.gwCalls.Load(); n != 2 {
		t.Fatalf("%d gateway requests, want none after the stop", n)
	}
}

// A second run with the same sources starts like the first: its first pass
// does not wait for a gateway, although the run before ended patiently.
func TestSecondRunDoesNotStartPatient(t *testing.T) {
	w := newWorld(t)
	g := w.gatewayClient()
	sources := []backup.Source{backup.GatewaySource{G: g}, w.rebuildSource()}

	// First run: one file, held over by a refusal and fetched at the end.
	m, order := orderedManifest(t, w, 900, 1, true)
	delete(w.files, order[0])
	w.gwRefuse = func(n int32) bool { return n == 1 }
	var ev events
	res, err := backup.Run(context.Background(), m, backup.Config{Sources: sources, Concurrency: 1, OnEvent: ev.on})
	if err != nil || res.BackedUp != 1 || ev.retrying != 1 {
		t.Fatalf("first run: %+v, %v, events %+v", res, err, ev)
	}

	// Second run: the gateway refuses everything, and Blockfrost has the files.
	m2, order2 := orderedManifest(t, w, 950, 4, true)
	w.gwRefuse = func(int32) bool { return true }
	before := w.gwCalls.Load()
	var ev2 events
	res, err = backup.Run(context.Background(), m2, backup.Config{Sources: sources, Concurrency: 1, SetAsideAfter: 2, OnEvent: ev2.on})
	if err != nil {
		t.Fatal(err)
	}
	allBackedUp(t, m2, order2)
	if res.BackedUp != 4 || ev2.slowed != 0 {
		t.Fatalf("second run: %+v, events %+v", res, ev2)
	}
	if n := w.gwCalls.Load() - before; n != 2 {
		t.Fatalf("%d gateway requests in the second run, want the two that set it aside", n)
	}
}

// Failures after the first pass do not set a source aside: nothing is
// skipped there, so the note would be false.
func TestNoSourceIsSetAsideAfterTheFirstPass(t *testing.T) {
	w := newWorld(t)
	m, _ := orderedManifest(t, w, 1000, 6, true)
	// In the first pass every other file is refused. After it the gateway
	// finds nothing.
	w.gwRefuse = func(n int32) bool { return n <= 6 && n%2 == 1 }
	w.gwMissing = func(n int32) bool { return n > 6 }
	var ev events
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources:       []backup.Source{w.gatewaySource()},
		Concurrency:   1,
		SetAsideAfter: 2,
		OnEvent:       ev.on,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.BackedUp != 3 || res.Failed != 3 || len(res.SetAside) != 0 {
		t.Fatalf("result %+v", res)
	}
	if ev.asides != 0 || ev.retrying != 1 || ev.again != 3 || ev.failed != 3 {
		t.Fatalf("events %+v", ev)
	}
	if n := w.gwCalls.Load(); n != 9 {
		t.Fatalf("%d requests, want 9", n)
	}
}

// A source waits with one file for a share of its patience only. The file
// may just have come at a bad time, so it is asked for once more when the
// others are done.
func TestFileThatUsedUpItsShareIsAskedForOnceMore(t *testing.T) {
	w := newWorld(t)
	m, order := orderedManifest(t, w, 1100, 3, true)
	// The gateway refuses the first file four times and then serves it.
	var mu sync.Mutex
	asked := 0
	w.gwRefuseCID = func(c string) bool {
		if c != order[0] {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		asked++
		return asked <= 4
	}
	// One file's share is 100ms: refused in the first pass, then at 0, 20
	// and 60ms of the next, where waiting again would take it to 140ms.
	g := w.gatewayClient()
	g.Backoff = 20 * time.Millisecond
	g.Patience = 400 * time.Millisecond
	var ev events
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources:       []backup.Source{backup.GatewaySource{G: g}},
		Concurrency:   1,
		SetAsideAfter: 5,
		OnEvent:       ev.on,
	})
	if err != nil {
		t.Fatal(err)
	}
	allBackedUp(t, m, order)
	if res.BackedUp != 3 || res.Failed != 0 {
		t.Fatalf("result %+v", res)
	}
	if ev.retrying != 2 || ev.failed != 0 || ev.retryTotals[1] != 1 {
		t.Fatalf("events %+v", ev)
	}
	mu.Lock()
	defer mu.Unlock()
	if asked != 5 {
		t.Fatalf("the refused file was asked for %d times, want 5", asked)
	}
	a := backupOf(m, order[0]).Attempts
	if len(a) != 2 || !strings.Contains(a[0].Error, "HTTP 429") || !strings.Contains(a[1].Error, "asked ") {
		t.Fatalf("attempts on the way: %+v", a)
	}
}

// A gateway that will not serve one file, whatever is done, costs that file
// and nothing else.
func TestFileAGatewayWillNotServeCostsOnlyItself(t *testing.T) {
	w := newWorld(t)
	m, order := orderedManifest(t, w, 1200, 8, true)
	w.gwRefuseCID = func(c string) bool { return c == order[0] }
	g := w.gatewayClient()
	g.Backoff = 50 * time.Millisecond
	var ev events
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources:       []backup.Source{backup.GatewaySource{G: g}},
		Concurrency:   2,
		SetAsideAfter: 5,
		OnEvent:       ev.on,
	})
	if err != nil {
		t.Fatal(err)
	}
	allBackedUp(t, m, order[1:])
	if res.BackedUp != 7 || res.Failed != 1 || res.Remaining != 0 {
		t.Fatalf("result %+v", res)
	}
	if ev.retrying != 2 || ev.failed != 1 || ev.retryTotals[1] != 1 {
		t.Fatalf("events %+v", ev)
	}
	// One attempt from each pass, each a refusal after a request.
	b := backupOf(m, order[0])
	if b.Status != manifest.BackupFailed || len(b.Attempts) != 3 {
		t.Fatalf("the refused file: %+v", b)
	}
	for _, a := range b.Attempts {
		if !strings.Contains(a.Error, "HTTP 429") {
			t.Errorf("attempt %+v", a)
		}
	}
}

func TestMaxBytesCapsAPinThatUnderstatesItsSize(t *testing.T) {
	w := newWorld(t)
	big := w.file(91, 600_000)
	w.onGW[big] = true
	m := newManifest(t, map[string]string{big: "pinned"})
	m.Update(func(m *manifest.Manifest) error { m.Get(big).Size = -5; return nil })
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources: []backup.Source{w.gatewaySource()}, Concurrency: 1, MaxBytes: 100_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.BackedUp != 0 || res.Failed != 1 {
		t.Fatalf("a 600 kB DAG was accepted under a 100 kB cap: %+v", res)
	}
}

func TestSelectLimitsTheRun(t *testing.T) {
	w := newWorld(t)
	a, b := w.file(92, 1000), w.file(93, 1000)
	w.onGW[a], w.onGW[b] = true, true
	m := newManifest(t, map[string]string{a: "pinned", b: "pinned"})
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources: []backup.Source{w.gatewaySource()}, Concurrency: 1,
		Select: func(p *manifest.Pin) bool { return p.CID == a },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 1 || res.BackedUp != 1 || backupOf(m, b) != nil {
		t.Fatalf("result %+v; unselected pin %+v", res, backupOf(m, b))
	}
}

package backup_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/backup"
	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/testutil"
)

// cutGW is a gateway that serves a CAR in depth-first order and breaks the
// answer off after cutAfter blocks, or just before a block it lacks.
type cutGW struct {
	t   *testing.T
	dag *testutil.MemDAG
	srv *httptest.Server

	mu       sync.Mutex
	reqs     []string        // the CID of each request, in order
	cutAfter int             // blocks in an answer before it is cut; 0 means no cut
	lacks    map[string]bool // blocks it never has: the answer stops before one
	refuse   func(n int) bool
	// unrelated, if set, makes every answer the requested root in the
	// header, one valid block that belongs to no DAG asked for, and a clean
	// end. It is called with the request's number.
	unrelated func(n int) []byte
}

func newCutGW(t *testing.T, dag *testutil.MemDAG) *cutGW {
	g := &cutGW{t: t, dag: dag, lacks: map[string]bool{}}
	g.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		c := cid.MustParse(strings.TrimPrefix(r.URL.Path, "/ipfs/"))
		g.mu.Lock()
		g.reqs = append(g.reqs, c.String())
		n := len(g.reqs)
		cutAfter, lacks, refuse, unrelated := g.cutAfter, g.lacks, g.refuse, g.unrelated
		g.mu.Unlock()
		if refuse != nil && refuse(n) {
			rw.WriteHeader(http.StatusTooManyRequests)
			return
		}
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		if unrelated != nil {
			rw.Write(testutil.CARWith(t, g.dag, []cid.Cid{c}, cid.MustParse(string(unrelated(n)))))
			return
		}
		var order []cid.Cid
		cut := false
		carfile.Walk(c, g.dag, func(b cid.Cid, _ []byte) error {
			if cut {
				return nil
			}
			if lacks[b.String()] || (cutAfter > 0 && len(order) == cutAfter) {
				cut = true
				return nil
			}
			order = append(order, b)
			return nil
		})
		if len(order) == 0 {
			rw.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		body := testutil.CARWith(t, g.dag, []cid.Cid{c}, order...)
		if cut {
			rw.Header().Set("Content-Length", "99999999")
		}
		rw.Write(body)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *cutGW) source() backup.Source {
	c := gateway.New(g.srv.URL)
	c.Idle, c.Pace, c.Backoff, c.Patience = 5*time.Second, 0, 0, 2*time.Second
	return backup.GatewaySource{G: c}
}

func (g *cutGW) requests() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.reqs...)
}

// treeFile is a file of 6 leaves under inner nodes of 2 links, and every
// block of it in the order a walk visits them.
func treeFile(t *testing.T, d *testutil.MemDAG, seed int64) (cid.Cid, []cid.Cid) {
	t.Helper()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(seed, 6000), testutil.Params{ChunkSize: 1000, MaxLinks: 2})
	var all []cid.Cid
	if _, err := carfile.Walk(root, d, func(c cid.Cid, _ []byte) error { all = append(all, c); return nil }); err != nil {
		t.Fatal(err)
	}
	return root, all
}

// flatFile is a file of one root over 20 leaves.
func flatFile(t *testing.T, d *testutil.MemDAG, seed int64) (cid.Cid, []cid.Cid) {
	t.Helper()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(seed, 20_000), testutil.Params{ChunkSize: 1000, MaxLinks: 174})
	var all []cid.Cid
	carfile.Walk(root, d, func(c cid.Cid, _ []byte) error { all = append(all, c); return nil })
	if len(all) != 21 {
		t.Fatalf("%d blocks", len(all))
	}
	return root, all
}

func pinned(t *testing.T, cs ...cid.Cid) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.Update(func(m *manifest.Manifest) error {
		for _, c := range cs {
			m.Add(&manifest.Pin{CID: c.String(), State: "pinned"})
		}
		return nil
	})
	return m
}

func run(t *testing.T, m *manifest.Manifest, cfg backup.Config) (backup.Result, *events) {
	t.Helper()
	ev := &events{}
	cfg.OnEvent = ev.on
	if cfg.Concurrency == 0 {
		cfg.Concurrency = 1
	}
	res, err := backup.Run(context.Background(), m, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return res, ev
}

func spoolFiles(m *manifest.Manifest) int {
	f, _ := filepath.Glob(filepath.Join(m.Dir(), backup.TmpDir, "spool-*.tmp"))
	return len(f)
}

// The first request to a source asks for the CID itself, the whole DAG, and
// a gateway that does not cut is asked once.
func TestResumeFirstRequestAsksForTheWholeFile(t *testing.T) {
	d := testutil.NewMemDAG()
	root, _ := flatFile(t, d, 1)
	g := newCutGW(t, d)
	m := pinned(t, root)
	res, _ := run(t, m, backup.Config{Sources: []backup.Source{g.source()}, Resume: true})
	if res.BackedUp != 1 {
		t.Fatalf("%+v", res)
	}
	if r := g.requests(); len(r) != 1 || r[0] != root.String() {
		t.Fatalf("requests %v, want one for the root", r)
	}
	if spoolFiles(m) != 0 {
		t.Fatal("a spool is left behind")
	}
}

// Every answer is cut after 3 blocks. The first pass makes two requests and
// leaves the file; the last pass finishes it. No block is asked for twice
// after the first request.
func TestResumeFinishesACutFileInTheLastPass(t *testing.T) {
	d := testutil.NewMemDAG()
	root, all := flatFile(t, d, 2)
	g := newCutGW(t, d)
	g.cutAfter = 3
	m := pinned(t, root)
	res, ev := run(t, m, backup.Config{Sources: []backup.Source{g.source()}, Resume: true, SetAsideAfter: 5})
	if res.BackedUp != 1 || res.Failed != 0 {
		t.Fatalf("%+v", res)
	}
	allBackedUp(t, m, []string{root.String()})
	if ev.retrying != 1 || ev.again != 1 {
		t.Fatalf("retrying %d, again %d: the first pass should have left the file for the last", ev.retrying, ev.again)
	}
	reqs := g.requests()
	if reqs[0] != root.String() {
		t.Fatalf("first request %s", reqs[0])
	}
	seen := map[string]bool{}
	for _, c := range reqs[1:] {
		if seen[c] {
			t.Fatalf("block %s asked for twice: %v", c, reqs)
		}
		seen[c] = true
		// Only a block after the three that came with the first request.
		for _, k := range all[:3] {
			if k.String() == c {
				t.Fatalf("block %s was already held", c)
			}
		}
	}
	b := backupOf(m, root.String())
	if !strings.Contains(b.Source, "gateway") {
		t.Fatalf("source %q", b.Source)
	}
	if spoolFiles(m) != 0 {
		t.Fatal("a spool is left behind")
	}
}

// A gateway that always breaks off at one block it does not have, and a
// second one that has it: the file is backed up and both are named.
func TestResumeTwoGatewaysBothNamed(t *testing.T) {
	d := testutil.NewMemDAG()
	root, all := treeFile(t, d, 3)
	a := newCutGW(t, d)
	a.lacks[all[4].String()] = true
	b := newCutGW(t, d)
	m := pinned(t, root)
	res, _ := run(t, m, backup.Config{Sources: []backup.Source{a.source(), b.source()}, Resume: true})
	if res.BackedUp != 1 {
		t.Fatalf("%+v", res)
	}
	allBackedUp(t, m, []string{root.String()})
	src := backupOf(m, root.String()).Source
	ua, ub := strings.TrimPrefix(a.srv.URL, "http://"), strings.TrimPrefix(b.srv.URL, "http://")
	if !strings.Contains(src, ua) || !strings.Contains(src, ub) {
		t.Fatalf("source %q names neither both gateways", src)
	}
}

// Answers that hold only the requested root in the header, an unrelated
// block and a clean end add nothing: the loop ends after that request, the
// file fails, and nothing outside the DAG is kept or counted.
func TestResumeUnrelatedBlocksAreNoProgress(t *testing.T) {
	d := testutil.NewMemDAG()
	root, _ := treeFile(t, d, 4)
	other := testutil.ImportFile(t, d, testutil.RandomBytes(40, 500), testutil.KuboDefault)
	g := newCutGW(t, d)
	g.unrelated = func(int) []byte { return []byte(other.String()) }
	m := pinned(t, root)
	res, ev := run(t, m, backup.Config{Sources: []backup.Source{g.source()}, Resume: true})
	if res.Failed != 1 || ev.failed != 1 || len(g.requests()) != 1 {
		t.Fatalf("%+v, %d requests", res, len(g.requests()))
	}
	if spoolFiles(m) != 0 {
		t.Fatal("a spool is left behind")
	}
}

func TestResumeFailureNamesKeptBlocksAndTheMissingOne(t *testing.T) {
	d := testutil.NewMemDAG()
	root, all := flatFile(t, d, 5)
	other := testutil.ImportFile(t, d, testutil.RandomBytes(50, 500), testutil.KuboDefault)
	var mu sync.Mutex
	n := 0
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		c := cid.MustParse(strings.TrimPrefix(r.URL.Path, "/ipfs/"))
		mu.Lock()
		n++
		k := n
		asked = append(asked, c.String())
		mu.Unlock()
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		if k == 1 { // a real cut after 3 blocks
			rw.Header().Set("Content-Length", "99999999")
			rw.Write(testutil.CARWith(t, d, []cid.Cid{c}, all[:3]...))
			return
		}
		rw.Write(testutil.CARWith(t, d, []cid.Cid{c}, other))
	}))
	defer srv.Close()
	gc := gateway.New(srv.URL)
	gc.Pace, gc.Backoff = 0, 0
	m := pinned(t, root)
	res, _ := run(t, m, backup.Config{Sources: []backup.Source{backup.GatewaySource{G: gc}}, Resume: true})
	if res.Failed != 1 || len(asked) != 2 {
		t.Fatalf("%+v, asked %v", res, asked)
	}
	b := backupOf(m, root.String())
	got := b.Attempts[len(b.Attempts)-1].Error
	want := "3 blocks of this file are kept, and block " + all[3].String() + " did not come in 2 requests"
	if !strings.Contains(got, want) {
		t.Fatalf("error %q lacks %q", got, want)
	}
}

// A pin whose size is unknown has no limit, and a gateway that answers
// every request with unrelated blocks still ends the loop.
func TestResumeUnknownSizeStillEnds(t *testing.T) {
	d := testutil.NewMemDAG()
	root, _ := treeFile(t, d, 6)
	var others []cid.Cid
	for i := range 30 {
		others = append(others, testutil.ImportFile(t, d, testutil.RandomBytes(int64(600+i), 300), testutil.KuboDefault))
	}
	g := newCutGW(t, d)
	g.unrelated = func(n int) []byte { return []byte(others[(n-1)%len(others)].String()) }
	m := pinned(t, root)
	m.Update(func(m *manifest.Manifest) error { m.Get(root.String()).Size = 0; return nil })
	res, _ := run(t, m, backup.Config{Sources: []backup.Source{g.source()}, Resume: true})
	if res.Failed != 1 || len(g.requests()) > 2 {
		t.Fatalf("%+v after %d requests", res, len(g.requests()))
	}
}

// A cut, and then a refusal for coming too soon in the first pass: the last
// pass finishes the file from the blocks that were kept.
func TestResumeCutThenRefusedFinishesInTheLastPass(t *testing.T) {
	d := testutil.NewMemDAG()
	root, all := flatFile(t, d, 7)
	g := newCutGW(t, d)
	g.cutAfter = 3
	g.refuse = func(n int) bool { return n == 2 }
	m := pinned(t, root)
	res, ev := run(t, m, backup.Config{Sources: []backup.Source{g.source()}, Resume: true})
	if res.BackedUp != 1 || ev.again != 1 {
		t.Fatalf("%+v, again %d", res, ev.again)
	}
	allBackedUp(t, m, []string{root.String()})
	for _, c := range g.requests()[2:] {
		for _, k := range all[:3] {
			if k.String() == c {
				t.Fatalf("block %s was kept and asked for again", c)
			}
		}
	}
}

// A source that leaves five files in a row incomplete in the first pass is
// set aside, and is still asked in the last pass. At the end of the first
// pass, tmp holds spools only for the files that will be asked again.
func TestResumeSourceSetAsideIsAskedInTheLastPass(t *testing.T) {
	d := testutil.NewMemDAG()
	g := newCutGW(t, d)
	g.cutAfter = 2
	var cs []cid.Cid
	for i := range 6 {
		root, _ := treeFile(t, d, int64(70+i))
		cs = append(cs, root)
	}
	whole := testutil.ImportFile(t, d, testutil.RandomBytes(79, 500), testutil.KuboDefault) // one block
	m := pinned(t, append([]cid.Cid{whole}, cs...)...)
	files := -1
	var retryTotal int
	res, ev := func() (backup.Result, *events) {
		ev := &events{}
		r, err := backup.Run(context.Background(), m, backup.Config{
			Sources: []backup.Source{g.source()}, Concurrency: 1, Resume: true, SetAsideAfter: 5,
			OnEvent: func(e backup.Event) {
				ev.on(e)
				if e.Kind == backup.EvRetrying && files < 0 {
					files, retryTotal = spoolFiles(m), e.Total
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return r, ev
	}()
	if res.BackedUp != 7 || res.Failed != 0 {
		t.Fatalf("%+v", res)
	}
	if ev.asides != 1 {
		t.Fatalf("%d sources set aside", ev.asides)
	}
	// Six files are asked for again; the sixth was never asked for in the
	// first pass, so it has no spool.
	if retryTotal != 6 || files != 5 {
		t.Fatalf("the last pass asks for %d files, and %d spools are held then; want 6 and 5", retryTotal, files)
	}
	allBackedUp(t, m, nil)
	if spoolFiles(m) != 0 {
		t.Fatal("a spool is left behind")
	}
}

// With Resume off the stage does as it did: a cut transfer is thrown away,
// one request per file, and nothing is kept.
func TestResumeOffThrowsACutTransferAway(t *testing.T) {
	d := testutil.NewMemDAG()
	root, _ := flatFile(t, d, 8)
	g := newCutGW(t, d)
	g.cutAfter = 3
	m := pinned(t, root)
	res, _ := run(t, m, backup.Config{Sources: []backup.Source{g.source()}})
	if res.Failed != 1 || len(g.requests()) != 1 || spoolFiles(m) != 0 {
		t.Fatalf("%+v, %d requests, %d spools", res, len(g.requests()), spoolFiles(m))
	}
	b := backupOf(m, root.String())
	if !strings.Contains(b.Attempts[0].Error, "cut the transfer off") {
		t.Fatalf("attempt %q", b.Attempts[0].Error)
	}
}

// A write to the spool that fails with a full disk stops the run and
// records no failure, whatever the gateway had been doing.
func TestResumeFullDiskDuringATransferStopsTheRun(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /dev/full")
	}
	d := testutil.NewMemDAG()
	root, _ := flatFile(t, d, 9)
	g := newCutGW(t, d)
	restore := backup.SetSpoolFactory(func(string) (*carfile.Store, error) {
		f, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
		if err != nil {
			return nil, err
		}
		return carfile.NewSpoolOnFile(f), nil
	})
	defer restore()
	m := pinned(t, root)
	res, _ := run(t, m, backup.Config{Sources: []backup.Source{g.source()}, Resume: true})
	if !errors.Is(res.Stopped, backup.ErrDiskFull) || res.Failed != 0 {
		t.Fatalf("stopped %v, %+v", res.Stopped, res)
	}
	if b := backupOf(m, root.String()); b != nil {
		t.Fatalf("a result was recorded: %+v", b)
	}
}

// Limit gives each CID its own cap, inside what the pin's size allows, and
// takes MaxBytes's place.
func TestLimitGivesEachCIDItsOwnCap(t *testing.T) {
	w := newWorld(t)
	a, b := w.file(95, 600_000), w.file(96, 600_000)
	w.onGW[a], w.onGW[b] = true, true
	m := newManifest(t, map[string]string{a: "pinned", b: "pinned"})
	res, err := backup.Run(context.Background(), m, backup.Config{
		Sources: []backup.Source{w.gatewaySource()}, Concurrency: 1,
		MaxBytes: 1, // ignored when Limit is set
		Limit: func(p *manifest.Pin) int64 {
			if p.CID == a {
				return 100_000
			}
			return 0
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.BackedUp != 1 || res.Failed != 1 {
		t.Fatalf("%+v", res)
	}
	if backupOf(m, a).Status != manifest.BackupFailed || backupOf(m, b).Status != manifest.BackupOK {
		t.Fatalf("a: %+v, b: %+v", backupOf(m, a), backupOf(m, b))
	}
}

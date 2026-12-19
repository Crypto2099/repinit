package backup_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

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

// Two gateways that both cut every answer, the first lacking a block the
// second has: the second's whole-file answer repeats only blocks that are
// kept, and it is still asked for the blocks that are missing.
func TestResumeSecondCuttingGatewayIsAskedForTheMissingBlocks(t *testing.T) {
	d := testutil.NewMemDAG()
	root, all := flatFile(t, d, 11)
	a := newCutGW(t, d)
	a.lacks[all[4].String()] = true
	b := newCutGW(t, d)
	b.cutAfter = 3
	m := pinned(t, root)
	res, _ := run(t, m, backup.Config{Sources: []backup.Source{a.source(), b.source()}, Resume: true})
	if res.BackedUp != 1 {
		t.Fatalf("%+v; b was asked %v", res, b.requests())
	}
	allBackedUp(t, m, []string{root.String()})
	if r := b.requests(); len(r) < 2 || r[0] != root.String() || r[1] == root.String() {
		t.Fatalf("b was asked %v", r)
	}
}

// A block that does not match its CID ends the loop for that source, and the
// reason recorded is the corruption, with Resume as without it.
func TestResumeCorruptBlockEndsTheSourceAndIsTheReason(t *testing.T) {
	d := testutil.NewMemDAG()
	root, _ := flatFile(t, d, 12)
	var mu sync.Mutex
	n := 0
	bad := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		mu.Unlock()
		b := testutil.CAR(t, d, cid.MustParse(strings.TrimPrefix(r.URL.Path, "/ipfs/")))
		b[len(b)-5] ^= 1
		rw.Header().Set("Content-Type", "application/vnd.ipld.car")
		rw.Write(b)
	}))
	defer bad.Close()
	for _, resume := range []bool{false, true} {
		mu.Lock()
		n = 0
		mu.Unlock()
		m := pinned(t, root)
		gc := gateway.New(bad.URL)
		gc.Pace, gc.Backoff = 0, 0
		res, _ := run(t, m, backup.Config{Sources: []backup.Source{backup.GatewaySource{G: gc}}, Resume: resume})
		if res.Failed != 1 || n != 1 {
			t.Fatalf("resume %v: %+v after %d requests", resume, res, n)
		}
		if !strings.Contains(backupOf(m, root.String()).Attempts[0].Error, "does not match") {
			t.Fatalf("resume %v: attempts %+v", resume, backupOf(m, root.String()).Attempts)
		}
	}
}

// A CID whose hash is the identity carries its data inline, and is backed up
// with Resume as without it.
func TestResumeIdentityCIDIsBackedUp(t *testing.T) {
	d := testutil.NewMemDAG()
	id, err := cid.Prefix{Version: 1, Codec: cid.Raw, MhType: mh.IDENTITY, MhLength: -1}.Sum([]byte("inline"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		rw.Write(testutil.CARWith(t, d, []cid.Cid{id}))
	}))
	defer srv.Close()
	for _, resume := range []bool{false, true} {
		m := pinned(t, id)
		gc := gateway.New(srv.URL)
		gc.Pace, gc.Backoff = 0, 0
		res, _ := run(t, m, backup.Config{Sources: []backup.Source{backup.GatewaySource{G: gc}}, Resume: resume})
		if res.BackedUp != 1 {
			t.Fatalf("resume %v: %+v, %+v", resume, res, backupOf(m, id.String()))
		}
	}
}

// A gateway that repeats one valid block without end is stopped by the
// CID's limit, counting what it sends and not what is new, in a bounded
// time and with a bounded read; with Resume the CID's total read is bounded
// too.
func TestResumeRepeatedBlocksAreBounded(t *testing.T) {
	d := testutil.NewMemDAG()
	root, all := flatFile(t, d, 13)
	var readN atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		c := cid.MustParse(strings.TrimPrefix(r.URL.Path, "/ipfs/"))
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		hdr := testutil.CARWith(t, d, []cid.Cid{c}) // header only
		rw.Write(hdr)
		one := testutil.CARWith(t, d, []cid.Cid{c}, all[1])
		sec := one[len(hdr):]
		for i := 0; i < 20000; i++ {
			if _, err := rw.Write(sec); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	for _, resume := range []bool{false, true} {
		readN.Store(0)
		gc := gateway.New(srv.URL)
		gc.Pace, gc.Backoff = 0, 0
		gc.HTTP.Transport = &countRT{n: &readN}
		m := pinned(t, root)
		m.Update(func(m *manifest.Manifest) error { m.Get(root.String()).Size = 20_000; return nil })
		res, _ := run(t, m, backup.Config{
			Sources: []backup.Source{backup.GatewaySource{G: gc}}, Resume: resume,
			Limit: func(*manifest.Pin) int64 { return 100_000 },
		})
		// What counts is what the client read. The server's own count also
		// holds bytes it wrote into socket buffers after the client had
		// stopped reading, which varies with the machine.
		got := readN.Load()
		if res.Failed != 1 || got > 12<<20 {
			t.Fatalf("resume %v: %+v, the client read %d bytes", resume, res, got)
		}
	}
}

// A request that brings the last blocks finishes the DAG even when it then
// ends in an error (here a full spool, from blocks of another file past the
// limit), and the source that sent them is the one named, and a source after
// it is not asked.
func TestResumeLastBlocksThenAnErrorStillFinish(t *testing.T) {
	d := testutil.NewMemDAG()
	root, all := flatFile(t, d, 14)
	var dagBytes int64
	for _, c := range all {
		b, _ := d.Get(c)
		dagBytes += int64(len(b))
	}
	// Another file of 5 MiB: more than the 4 MiB a spool is offered beyond
	// its limit.
	extra := testutil.ImportFile(t, d, testutil.RandomBytes(140, 5<<20), testutil.KuboDefault)
	var ex []cid.Cid
	carfile.Walk(extra, d, func(c cid.Cid, _ []byte) error { ex = append(ex, c); return nil })
	a := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		rw.Write(testutil.CARWith(t, d, []cid.Cid{root}, append(append([]cid.Cid{}, all...), ex...)...))
	}))
	defer a.Close()
	for _, second := range []bool{false, true} {
		b := newCutGW(t, d)
		gc := gateway.New(a.URL)
		gc.Pace, gc.Backoff = 0, 0
		srcs := []backup.Source{backup.GatewaySource{G: gc}}
		if second {
			srcs = append(srcs, b.source())
		}
		m := pinned(t, root)
		res, _ := run(t, m, backup.Config{
			Sources: srcs, Resume: true,
			Limit: func(*manifest.Pin) int64 { return dagBytes + 1000 },
		})
		if res.BackedUp != 1 || len(b.requests()) != 0 {
			t.Fatalf("second %v: %+v; the second gateway was asked %v", second, res, b.requests())
		}
		if src := backupOf(m, root.String()).Source; strings.Contains(src, strings.TrimPrefix(b.srv.URL, "http://")) {
			t.Fatalf("source %q names a gateway that was never asked", src)
		}
	}
}

// Under a tight limit, a second gateway's whole-file answer sends the blocks
// already kept again; it is not held to what the CID has left, only a
// resumed request is.
func TestResumeSecondGatewayWholeAnswerUnderATightLimit(t *testing.T) {
	d := testutil.NewMemDAG()
	root, all := flatFile(t, d, 15)
	var dagBytes int64
	for _, c := range all {
		b, _ := d.Get(c)
		dagBytes += int64(len(b))
	}
	a := newCutGW(t, d)
	a.lacks[all[15].String()] = true // keeps 15 blocks
	b := newCutGW(t, d)
	m := pinned(t, root)
	res, _ := run(t, m, backup.Config{
		Sources: []backup.Source{a.source(), b.source()}, Resume: true,
		Limit: func(*manifest.Pin) int64 { return dagBytes + 1000 },
	})
	if res.BackedUp != 1 {
		t.Fatalf("%+v: %+v", res, backupOf(m, root.String()))
	}
}

// repeatingGW answers the first request for the root with its first cutAfter
// blocks and then cuts, and every request with the blocks it asks for and
// then repeats of one held block until extra bytes more have been sent; it
// ends cleanly except for the cut. extra(n) is called with the request's
// number.
func repeatingGW(t *testing.T, d *testutil.MemDAG, all []cid.Cid, cutAfter int, extra func(n int) int) *httptest.Server {
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		c := cid.MustParse(strings.TrimPrefix(r.URL.Path, "/ipfs/"))
		mu.Lock()
		n++
		k := n
		mu.Unlock()
		var order []cid.Cid
		carfile.Walk(c, d, func(b cid.Cid, _ []byte) error { order = append(order, b); return nil })
		cut := k == 1 && len(order) > cutAfter
		if cut {
			order = order[:cutAfter]
		}
		hdr := testutil.CARWith(t, d, []cid.Cid{c})
		body := testutil.CARWith(t, d, []cid.Cid{c}, order...)
		sec := testutil.CARWith(t, d, []cid.Cid{c}, all[1])[len(hdr):]
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		if cut {
			rw.Header().Set("Content-Length", "99999999")
		}
		rw.Write(body)
		bd, _ := d.Get(all[1])
		for sent := 0; sent < extra(k); sent += len(bd) { // counted as the spool does
			if _, err := rw.Write(sec); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A resumed request is held to the limit less what the CID already holds,
// with the 4 MiB beyond it: an answer between that and the whole limit is
// refused.
func TestResumeResumedRequestIsHeldToWhatIsLeft(t *testing.T) {
	const slack = 4 << 20 // what a spool is offered beyond its limit
	d := testutil.NewMemDAG()
	root, all := flatFile(t, d, 16)
	var kept int64
	for _, c := range all[:10] {
		b, _ := d.Get(c)
		kept += int64(len(b))
	}
	const limit = 100_000
	// Request 2 sends a whole limit's worth plus slack, less half of what
	// is kept: over the reduced limit, under the full one.
	srv := repeatingGW(t, d, all, 10, func(n int) int {
		if n == 2 {
			return limit + slack - int(kept/2)
		}
		return 0
	})
	gc := gateway.New(srv.URL)
	gc.Pace, gc.Backoff = 0, 0
	m := pinned(t, root)
	res, _ := run(t, m, backup.Config{
		Sources: []backup.Source{backup.GatewaySource{G: gc}}, Resume: true,
		Limit: func(*manifest.Pin) int64 { return limit },
	})
	b := backupOf(m, root.String())
	if res.Failed != 1 || !strings.Contains(b.Attempts[len(b.Attempts)-1].Error, "more data than this CID should need") {
		t.Fatalf("%+v: %+v", res, b)
	}
}

// All the requests for one CID together may read twice its limit and a
// little more, however small each is.
func TestResumeReadBudgetEndsALoopThatKeepsMakingProgress(t *testing.T) {
	d := testutil.NewMemDAG()
	root, all := flatFile(t, d, 17)
	const limit = 100_000
	// Every request reads 3 MiB, under its own limit, and brings one block.
	srv := repeatingGW(t, d, all, 3, func(int) int { return 3 << 20 })
	gc := gateway.New(srv.URL)
	gc.Pace, gc.Backoff = 0, 0
	m := pinned(t, root)
	res, _ := run(t, m, backup.Config{
		Sources: []backup.Source{backup.GatewaySource{G: gc}}, Resume: true,
		Limit: func(*manifest.Pin) int64 { return limit },
	})
	if res.Failed != 1 {
		t.Fatalf("%+v: %+v", res, backupOf(m, root.String()))
	}
}

// countRT counts the bytes the client reads from response bodies.
type countRT struct{ n *atomic.Int64 }

func (c *countRT) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		resp.Body = &countBody{ReadCloser: resp.Body, n: c.n}
	}
	return resp, err
}

type countBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (b *countBody) Read(p []byte) (int, error) {
	k, err := b.ReadCloser.Read(p)
	b.n.Add(int64(k))
	return k, err
}

package backup_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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
	bfCode  int // if set, Blockfrost's gateway answers with this status

	gw, bf, kubo *httptest.Server
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, dag: testutil.NewMemDAG(), onGW: map[string]bool{}, files: map[string][]byte{}, onKubo: map[string]bool{}}
	w.gw = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.gwCalls.Add(1)
		c := strings.TrimPrefix(r.URL.Path, "/ipfs/")
		if r.URL.Query().Get("format") != "car" || !w.onGW[c] {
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
	g := gateway.New(w.gw.URL)
	g.Idle = 5 * time.Second
	return backup.GatewaySource{G: g}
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

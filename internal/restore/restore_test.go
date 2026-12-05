package restore_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/kubo"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/restore"
	"github.com/crypto2099/repinit/internal/testutil"
)

// newFakeNode starts a fake Kubo node for one test.
func newFakeNode(t *testing.T) *testutil.FakeKubo { return testutil.NewFakeKubo(t) }

func client(t *testing.T, n *testutil.FakeKubo) *kubo.Client {
	c, err := kubo.New(n.URL())
	if err != nil {
		t.Fatal(err)
	}
	c.Idle = 5 * time.Second
	return c
}

// folder is a working folder with verified backups.
type folder struct {
	m    *manifest.Manifest
	cids []string
}

// newFolder backs up one CID per state given, and adds one CID whose backup
// failed.
func newFolder(t *testing.T, states ...string) *folder {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, manifest.CARDir), 0o755)
	m, err := manifest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	d := testutil.NewMemDAG()
	f := &folder{m: m}
	m.Update(func(m *manifest.Manifest) error {
		for i, state := range states {
			// 300 kB makes a multi-block DAG; the others are one block.
			size := 1000 + i
			if i == 0 {
				size = 300_000
			}
			root := testutil.ImportFile(t, d, testutil.RandomBytes(int64(i), size), testutil.KuboDefault)
			c := root.String()
			rel := manifest.CARPath(c)
			if err := os.WriteFile(m.AbsPath(rel), testutil.CAR(t, d, root), 0o644); err != nil {
				t.Fatal(err)
			}
			st, err := carfile.VerifyFile(m.AbsPath(rel), root)
			if err != nil {
				t.Fatal(err)
			}
			m.Add(&manifest.Pin{CID: c, State: state, Size: int64(size), Backup: &manifest.Backup{
				Status: manifest.BackupOK, CAR: rel, Blocks: st.Blocks, Bytes: st.Bytes, VerifiedAt: time.Now(),
			}})
			f.cids = append(f.cids, c)
		}
		m.Add(&manifest.Pin{CID: "QmNeverBackedUpNeverBackedUpNeverBackedUp1234", State: "pinned",
			Backup: &manifest.Backup{Status: manifest.BackupFailed}})
		return nil
	})
	return f
}

func (f *folder) restore(c string, id string) *manifest.Restore {
	var r *manifest.Restore
	f.m.View(func(m *manifest.Manifest) { r = m.Get(c).Restores[id] })
	return r
}

func dest(t *testing.T, n *testutil.FakeKubo) restore.Kubo {
	return restore.Kubo{K: client(t, n), PeerID: n.PeerID}
}

func TestPinsAndChecksEveryBackupPinnedFirst(t *testing.T) {
	n := newFakeNode(t)
	f := newFolder(t, "queued", "pinned", "pinned")
	var events []restore.Event
	res, err := restore.Run(context.Background(), f.m, restore.Config{
		Dest: dest(t, n), Concurrency: 1,
		OnEvent: func(e restore.Event) { events = append(events, e) },
	})
	if err != nil || res.Stopped != nil {
		t.Fatalf("err=%v stopped=%v", err, res.Stopped)
	}
	if res.Total != 3 || res.Pinned != 3 || res.Failed != 0 || res.Remaining != 0 {
		t.Fatalf("result %+v", res)
	}
	if len(events) != 3 || events[2].Done != 3 || events[2].Total != 3 {
		t.Fatalf("events %+v", events)
	}
	// Pinned pins go first; the queued one is last.
	if len(n.Imports) != 3 || n.Imports[2] != f.cids[0] {
		t.Fatalf("import order %v, queued is %s", n.Imports, f.cids[0])
	}
	if n.Offline != 3 || n.Exports != 3 {
		t.Fatalf("%d exports, %d offline; every check must stay offline", n.Exports, n.Offline)
	}
	id := "kubo:" + n.PeerID
	for _, c := range f.cids {
		r := f.restore(c, id)
		if r == nil || r.Status != manifest.RestoreOK || r.VerifiedAt.IsZero() || r.Blocks == 0 {
			t.Errorf("%s: %+v", c, r)
		}
	}
	if r := f.restore(f.cids[0], id); r.Blocks < 2 {
		t.Errorf("multi-block DAG recorded %d blocks", r.Blocks)
	}
	f.m.View(func(m *manifest.Manifest) {
		d := m.Destination(id)
		if d == nil || d.Kind != "kubo" || d.Address != n.URL() {
			t.Errorf("destination %+v", d)
		}
	})
}

func TestSecondRunAsksAndRecheckRedoes(t *testing.T) {
	n := newFakeNode(t)
	f := newFolder(t, "pinned", "pinned")
	if _, err := restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n)}); err != nil {
		t.Fatal(err)
	}
	res, _ := restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n)})
	if res.StillPinned != 2 || res.Lost != 0 || res.Pinned != 0 || len(n.Imports) != 2 {
		t.Fatalf("second run %+v, %d imports", res, len(n.Imports))
	}
	res, _ = restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n), Recheck: true})
	if res.StillPinned != 0 || res.Pinned != 2 || len(n.Imports) != 4 {
		t.Fatalf("recheck %+v, %d imports", res, len(n.Imports))
	}
}

// A pin recorded by an earlier run but since removed from the node, by the
// user or a reset, is found and pinned again.
func TestLostPinIsPinnedAgain(t *testing.T) {
	n := newFakeNode(t)
	f := newFolder(t, "pinned", "pinned")
	restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n)})
	n.Mu.Lock()
	delete(n.Pinned, f.cids[1])
	n.Mu.Unlock()
	res, _ := restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n)})
	if res.StillPinned != 1 || res.Lost != 1 || res.Pinned != 1 || res.Failed != 0 || len(n.Imports) != 3 || n.Imports[2] != f.cids[1] {
		t.Fatalf("result %+v, imports %v", res, n.Imports)
	}
}

func TestNodeDiskFullStopsTheRun(t *testing.T) {
	n := newFakeNode(t)
	n.DiskFull = true
	f := newFolder(t, "pinned", "pinned", "pinned")
	res, _ := restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n)})
	if !restore.NodeDiskFull(res.Stopped) || res.Failed != 0 || res.Remaining != 3 {
		t.Fatalf("result %+v", res)
	}
	for _, c := range f.cids {
		if r := f.restore(c, "kubo:"+n.PeerID); r != nil {
			t.Errorf("%s recorded %+v", c, r)
		}
	}
}

// A node that dies partway through a read-back fails that CID with an
// ordinary read error. The probe that follows finds the node gone, so the
// run stops and nothing is recorded against the CID.
func TestNodeDyingMidTransferIsNotRecorded(t *testing.T) {
	n := newFakeNode(t)
	n.DieOnExport = true
	f := newFolder(t, "pinned", "pinned", "pinned")
	res, _ := restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n), Concurrency: 1})
	if !errors.Is(res.Stopped, kubo.ErrUnreachable) || res.Failed != 0 || res.Pinned != 0 || res.Remaining != 3 {
		t.Fatalf("result %+v", res)
	}
	for _, c := range f.cids {
		if r := f.restore(c, "kubo:"+n.PeerID); r != nil {
			t.Errorf("%s recorded %+v", c, r)
		}
	}
}

func TestLeftoverSpoolsAreRemoved(t *testing.T) {
	n := newFakeNode(t)
	f := newFolder(t, "pinned")
	tmp := filepath.Join(f.m.Dir(), restore.TmpDir)
	os.MkdirAll(tmp, 0o755)
	left := filepath.Join(tmp, "spool-123.tmp")
	os.WriteFile(left, []byte("x"), 0o644)
	restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n)})
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Fatalf("leftover spool still there: %v", err)
	}
}

// Pinned means verified: a pin error, a pin the node does not list, and a
// read-back that does not verify are all failures.
func TestOnlyAVerifiedReadBackCounts(t *testing.T) {
	n := newFakeNode(t)
	f := newFolder(t, "pinned", "pinned", "pinned", "pinned")
	n.PinErr[f.cids[0]] = "datastore full"
	n.DropPin[f.cids[1]] = true
	n.Corrupt[f.cids[2]] = true
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n), Concurrency: 2})
	if err != nil || res.Stopped != nil {
		t.Fatal(err, res.Stopped)
	}
	if res.Pinned != 1 || res.Failed != 3 {
		t.Fatalf("result %+v", res)
	}
	id := "kubo:" + n.PeerID
	for i, want := range []string{"could not pin it: datastore full", "does not list it as pinned", "reading it back failed"} {
		r := f.restore(f.cids[i], id)
		if r == nil || r.Status != manifest.RestoreFailed || !strings.Contains(r.Error, want) {
			t.Errorf("cid %d: %+v, want error containing %q", i, r, want)
		}
	}
	if r := f.restore(f.cids[3], id); r == nil || r.Status != manifest.RestoreOK {
		t.Errorf("good cid: %+v", r)
	}
}

func TestUnreachableNodeStopsWithoutRecordingFailures(t *testing.T) {
	n := newFakeNode(t)
	f := newFolder(t, "pinned", "pinned", "pinned")
	d := dest(t, n)
	n.Srv.Close()
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: d, Concurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(res.Stopped, kubo.ErrUnreachable) || res.Failed != 0 || res.Remaining != 3 {
		t.Fatalf("result %+v", res)
	}
	for _, c := range f.cids {
		if r := f.restore(c, d.ID()); r != nil {
			t.Errorf("%s recorded %+v for an unreachable node", c, r)
		}
	}
}

func TestRefusedPasswordStopsTheRun(t *testing.T) {
	n := newFakeNode(t)
	n.Password = "right"
	f := newFolder(t, "pinned", "pinned")
	d := dest(t, n)
	d.K.Auth = "bearer:wrong"
	res, _ := restore.Run(context.Background(), f.m, restore.Config{Dest: d})
	var ke *kubo.Error
	if !errors.As(res.Stopped, &ke) || ke.Status != 401 || res.Failed != 0 {
		t.Fatalf("result %+v", res)
	}
}

func TestDamagedBackupIsNeverSent(t *testing.T) {
	n := newFakeNode(t)
	f := newFolder(t, "pinned", "pinned")
	var rel string
	f.m.View(func(m *manifest.Manifest) { rel = m.Get(f.cids[1]).Backup.CAR })
	p := f.m.AbsPath(rel)
	b, _ := os.ReadFile(p)
	b[len(b)-1] ^= 0xff
	os.WriteFile(p, b, 0o644)

	res, _ := restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n)})
	if res.Pinned != 1 || res.Failed != 1 {
		t.Fatalf("result %+v", res)
	}
	for _, c := range n.Imports {
		if c == f.cids[1] {
			t.Fatal("a damaged backup was sent to the node")
		}
	}
	if r := f.restore(f.cids[1], "kubo:"+n.PeerID); r == nil || !strings.Contains(r.Error, "backup file failed its check") {
		t.Fatalf("record %+v", r)
	}
	// The backup is no longer counted as good, so the next run's backup
	// stage fetches it again.
	f.m.View(func(m *manifest.Manifest) {
		b := m.Get(f.cids[1]).Backup
		if b.Status != manifest.BackupFailed || len(b.Attempts) != 1 || !strings.Contains(b.Attempts[0].Error, "failed its check") {
			t.Errorf("backup record %+v", b)
		}
	})
}

func TestPasswordNeverReachesTheManifest(t *testing.T) {
	n := newFakeNode(t)
	n.Password = "s3cretPassw0rd"
	f := newFolder(t, "pinned")
	d := dest(t, n)
	d.K.Auth = "bearer:s3cretPassw0rd"
	res, _ := restore.Run(context.Background(), f.m, restore.Config{Dest: d})
	if res.Pinned != 1 {
		t.Fatalf("result %+v", res)
	}
	b, err := os.ReadFile(filepath.Join(f.m.Dir(), manifest.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("s3cretPassw0rd")) {
		t.Fatal("the node password is in the manifest")
	}
}

func TestPutRejectsAnotherRoot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Write([]byte(`{"Root":{"Cid":{"/":"QmNeverBackedUpNeverBackedUpNeverBackedUp1234"},"PinErrorMsg":""}}` + "\n"))
	}))
	defer srv.Close()
	k, _ := kubo.New(srv.URL)
	f := newFolder(t, "pinned")
	var rel string
	f.m.View(func(m *manifest.Manifest) { rel = m.Get(f.cids[0]).Backup.CAR })
	err := restore.Kubo{K: k, PeerID: "12D3KooWPeer"}.Put(context.Background(), cid.MustParse(f.cids[0]), f.m.AbsPath(rel))
	if err == nil || !strings.Contains(err.Error(), "did not report pinning") {
		t.Fatalf("err = %v", err)
	}
}

// A pin the node has lost is recorded as failed as soon as it is found, so
// a run that stops before pinning it again cannot leave it counted.
func TestLostPinIsRecordedBeforeTheRunCanStop(t *testing.T) {
	n := newFakeNode(t)
	f := newFolder(t, "pinned", "pinned")
	restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n)})
	n.Mu.Lock()
	n.Pinned = map[string]bool{}
	n.DiskFull = true
	n.Mu.Unlock()
	res, _ := restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n)})
	if !restore.NodeDiskFull(res.Stopped) || res.Lost != 2 || res.Pinned != 0 {
		t.Fatalf("result %+v", res)
	}
	for _, c := range f.cids {
		r := f.restore(c, "kubo:"+n.PeerID)
		if r == nil || r.Status != manifest.RestoreFailed || !strings.Contains(r.Error, "no longer pinned on the node") {
			t.Errorf("%s: %+v", c, r)
		}
	}
}

func TestConfirmOnlyPinsNothing(t *testing.T) {
	n := newFakeNode(t)
	f := newFolder(t, "pinned", "pinned")
	restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n)})
	n.Mu.Lock()
	delete(n.Pinned, f.cids[0])
	n.Mu.Unlock()
	res, _ := restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n), ConfirmOnly: true})
	if res.StillPinned != 1 || res.Lost != 1 || res.Pinned != 0 || len(n.Imports) != 2 {
		t.Fatalf("result %+v, %d imports", res, len(n.Imports))
	}
	// The run that follows pins it, without asking about the other again.
	asked := n.Exports
	res, _ = restore.Run(context.Background(), f.m, restore.Config{Dest: dest(t, n), SkipConfirm: true})
	if res.Pinned != 1 || res.StillPinned != 0 || len(n.Imports) != 3 || n.Exports != asked+1 {
		t.Fatalf("result %+v, %d imports", res, len(n.Imports))
	}
}

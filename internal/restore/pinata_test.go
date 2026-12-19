package restore_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/pinata"
	"github.com/crypto2099/repinit/internal/restore"
	"github.com/crypto2099/repinit/internal/testutil"
)

// pnJWT is shaped like a Pinata key's JWT, with an id, an email and a key
// pair in its payload, so tests can look for any of them in what is saved.
var pnJWT, pnSecrets = func() (string, []string) {
	enc := base64.RawURLEncoding.EncodeToString
	head := enc([]byte(`{"alg":"HS256","typ":"JWT"}`))
	body := enc([]byte(`{"userInformation":{"id":"5f0c3d1e-aaaa-bbbb-cccc-1234567890ab","email":"owner@example.com"},` +
		`"authenticationType":"scopedKey","scopedKeyKey":"0123456789abcdef0123","scopedKeySecret":"fedcba9876543210fedcba9876543210"}`))
	sig := enc([]byte("a signature that is not a real one"))
	jwt := head + "." + body + "." + sig
	return jwt, []string{jwt, body, sig, "owner@example.com", "5f0c3d1e-aaaa-bbbb-cccc-1234567890ab",
		"0123456789abcdef0123", "fedcba9876543210fedcba9876543210"}
}()

// noPnSecret fails if any part of the JWT is in s.
func noPnSecret(t *testing.T, where, s string) {
	t.Helper()
	for _, x := range pnSecrets {
		if strings.Contains(s, x) {
			t.Fatalf("%s holds a secret from the JWT: %q", where, s)
		}
	}
}

// v2025 is Pinata's unixfs-v1-2025 profile.
var v2025 = testutil.Params{CIDv1: true, RawLeaves: true, ChunkSize: 1 << 20, MaxLinks: 1024}

// pnItem is one backup in a test folder: a file's bytes imported with p, or
// a folder of files.
type pnItem struct {
	data  []byte
	p     testutil.Params
	dir   map[string][]byte
	state string
}

func pnFile(seed int64, size int, p testutil.Params, state string) pnItem {
	return pnItem{data: testutil.RandomBytes(seed, size), p: p, state: state}
}

// pnFolder backs up each item and returns the folder.
func pnFolder(t *testing.T, items ...pnItem) *folder {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, manifest.CARDir), 0o755)
	m, err := manifest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := &folder{m: m}
	m.Update(func(m *manifest.Manifest) error {
		for _, it := range items {
			d := testutil.NewMemDAG()
			var root cid.Cid
			if it.dir != nil {
				root = testutil.ImportDir(t, d, it.dir)
			} else {
				root = testutil.ImportFile(t, d, it.data, it.p)
			}
			c := root.String()
			rel := manifest.CARPath(c)
			if err := os.WriteFile(m.AbsPath(rel), testutil.CAR(t, d, root), 0o644); err != nil {
				t.Fatal(err)
			}
			st, err := carfile.VerifyFile(m.AbsPath(rel), root)
			if err != nil {
				t.Fatal(err)
			}
			state := it.state
			if state == "" {
				state = "pinned"
			}
			m.Add(&manifest.Pin{CID: c, State: state, Size: int64(len(it.data)), Backup: &manifest.Backup{
				Status: manifest.BackupOK, CAR: rel, Blocks: st.Blocks, Bytes: st.Bytes, VerifiedAt: time.Now(),
			}})
			f.cids = append(f.cids, c)
		}
		return nil
	})
	return f
}

func (f *folder) car(c string) string {
	var p string
	f.m.View(func(m *manifest.Manifest) { p = m.AbsPath(m.Get(c).Backup.CAR) })
	return p
}

// pnDest is a destination at the fake, with no pace and short pauses.
func pnDest(fp *testutil.FakePinata, jwt string) *restore.Pinata {
	c := pinata.New(fp.URL(), fp.URL(), jwt, 0)
	c.Idle = 5 * time.Second
	d := restore.NewPinata(c, fp.URL())
	d.Wait = func(int) time.Duration { return time.Millisecond }
	d.Settle = func(int) time.Duration { return time.Millisecond }
	return d
}

func pnRun(t *testing.T, f *folder, d *restore.Pinata, concurrency int) (restore.Result, []restore.Event) {
	t.Helper()
	var mu sync.Mutex
	var evs []restore.Event
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: d, Concurrency: concurrency,
		OnEvent: func(e restore.Event) { mu.Lock(); evs = append(evs, e); mu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	return res, evs
}

func TestPinataUploadsWithTheProfileThatReproducesTheCID(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t,
		pnFile(1, 300_000, testutil.KuboDefault, "pinned"),
		pnFile(2, 1000, testutil.KuboCIDv1, "pinned"),
		pnFile(3, 300_000, testutil.KuboCIDv1, "queued"),
		pnFile(4, 1_500_000, v2025, "queued"),
	)
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 2)
	if res.Stopped != nil || res.Pinned != 4 || res.Failed != 0 || res.NotSent != 0 {
		t.Fatalf("result %+v", res)
	}
	want := map[string]string{f.cids[0]: "v0", f.cids[1]: "v1", f.cids[2]: "v1", f.cids[3]: "unixfs-v1-2025"}
	fp.Mu.Lock()
	ups := append([]testutil.PinataUpload(nil), fp.Uploads...)
	atGateway := fp.JWTAtGateway
	fp.Mu.Unlock()
	if len(ups) != 4 {
		t.Fatalf("%d uploads", len(ups))
	}
	for _, u := range ups {
		if want[u.CID] != u.CIDVersion || u.Name != u.CID {
			t.Errorf("upload %+v", u)
		}
	}
	for _, c := range f.cids {
		if r := f.restore(c, manifest.KindPinata); r == nil || r.Status != manifest.RestoreOK {
			t.Errorf("%s: %+v", c, r)
		}
	}
	if atGateway {
		t.Error("the JWT was sent to the gateway")
	}
	f.m.View(func(m *manifest.Manifest) {
		if d := m.Destination(manifest.KindPinata); d == nil || d.Kind != manifest.KindPinata {
			t.Errorf("destination %+v", d)
		}
	})

	// A second run asks the file list and sends nothing.
	res, _ = pnRun(t, f, pnDest(fp, pnJWT), 2)
	if res.StillPinned != 4 || res.Pinned != 0 || fp.CallCount("upload") != 4 {
		t.Fatalf("second run %+v, %d uploads", res, fp.CallCount("upload"))
	}
}

func TestPinataLeavesOutWhatItCannotTake(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t,
		pnItem{dir: map[string][]byte{"a.txt": []byte("one"), "b.txt": []byte("two")}},
		// CIDv1 without raw leaves, in more than one chunk: no profile
		// Pinata offers makes it.
		pnFile(5, 300_000, testutil.Params{CIDv1: true, ChunkSize: 256 << 10, MaxLinks: 174}, "pinned"),
		// CIDv0 with 1 MiB chunks: neither.
		pnFile(6, 1_500_000, testutil.Params{ChunkSize: 1 << 20, MaxLinks: 174}, "queued"),
		pnFile(7, 1000, testutil.KuboDefault, "queued"),
	)
	res, evs := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Pinned != 1 || res.Failed != 0 || res.NotSent != 3 || res.Remaining != 0 {
		t.Fatalf("result %+v", res)
	}
	reasons := map[string]string{f.cids[0]: manifest.NotSentNotFile, f.cids[1]: manifest.NotSentNoProfile, f.cids[2]: manifest.NotSentNoProfile}
	for c, why := range reasons {
		r := f.restore(c, manifest.KindPinata)
		if r == nil || r.Status != manifest.RestoreNotSent || r.Reason != why || !strings.HasPrefix(r.Error, "not sent: ") {
			t.Errorf("%s: %+v", c, r)
		}
	}
	notSent := 0
	for _, e := range evs {
		if e.Kind == restore.EvNotSent {
			notSent++
			if e.Err == nil {
				t.Error("a not-sent event without its reason")
			}
		}
	}
	if notSent != 3 || fp.CallCount("upload") != 1 {
		t.Fatalf("%d not-sent events, %d uploads", notSent, fp.CallCount("upload"))
	}

	// A later run looks at them again, and sends nothing for them again.
	res, _ = pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.NotSent != 3 || res.StillPinned != 1 || fp.CallCount("upload") != 1 {
		t.Fatalf("second run %+v", res)
	}
}

func TestPinataLeavesOutFilesOver100MB(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, make([]byte, restore.LargeFile+1), testutil.KuboDefault)
	car := filepath.Join(t.TempDir(), "big.car")
	if err := os.WriteFile(car, testutil.CAR(t, d, root), 0o644); err != nil {
		t.Fatal(err)
	}
	size, file, err := restore.BackupSize(car, root)
	if err != nil || !file || size != restore.LargeFile+1 {
		t.Fatalf("BackupSize %d %v %v", size, file, err)
	}
	err = pnDest(fp, pnJWT).Put(context.Background(), root, car)
	var ns *restore.NotSentError
	if !errors.As(err, &ns) || !errors.Is(err, restore.ErrNotSent) || ns.Reason != manifest.NotSentLarge {
		t.Fatalf("Put: %v", err)
	}
	if n := fp.CallCount("list") + fp.CallCount("upload"); n != 0 {
		t.Fatalf("%d requests for a file over 100 MB", n)
	}
}

func nFiles(fp *testutil.FakePinata) int {
	fp.Mu.Lock()
	defer fp.Mu.Unlock()
	return len(fp.Files)
}

// fill puts n files of the given DAG size in the fake account, without
// their bytes.
func fill(fp *testutil.FakePinata, n int, size int64) {
	fp.Mu.Lock()
	defer fp.Mu.Unlock()
	for i := range n {
		fp.Files = append(fp.Files, testutil.PinataFile{ID: fmt.Sprintf("0000aaaa-%08d", i), Name: "old", Size: size})
	}
}

func TestPinataFreePlanSendsOnlyWhatFits(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fill(fp, restore.PinataFreeFiles-2, 10)
	f := pnFolder(t,
		pnFile(10, 1000, testutil.KuboDefault, "queued"),
		pnFile(11, 1000, testutil.KuboDefault, "pinned"),
		pnFile(12, 1000, testutil.KuboDefault, "queued"),
		pnFile(13, 1000, testutil.KuboDefault, "pinned"),
	)
	d := pnDest(fp, pnJWT)
	d.Free = true
	res, _ := pnRun(t, f, d, 1)
	if res.Stopped != nil || res.Pinned != 2 || res.NotSent != 2 || res.Failed != 0 {
		t.Fatalf("result %+v", res)
	}
	for i, c := range f.cids {
		r := f.restore(c, manifest.KindPinata)
		pinnedState := i == 1 || i == 3
		switch {
		case pinnedState && r.Status != manifest.RestoreOK:
			t.Errorf("pinned CID %s: %+v", c, r)
		case !pinnedState && (r.Status != manifest.RestoreNotSent || r.Reason != manifest.NotSentNoRoom):
			t.Errorf("queued CID %s: %+v", c, r)
		}
	}
	if n := nFiles(fp); n != restore.PinataFreeFiles {
		t.Fatalf("the account holds %d files", n)
	}
}

func TestPinataFreePlanCountsBytes(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fill(fp, 1, restore.PinataFreeBytes-500)
	f := pnFolder(t, pnFile(14, 1000, testutil.KuboDefault, "pinned"))
	d := pnDest(fp, pnJWT)
	d.Free = true
	res, _ := pnRun(t, f, d, 1)
	if res.NotSent != 1 || fp.CallCount("upload") != 0 {
		t.Fatalf("result %+v, %d uploads", res, fp.CallCount("upload"))
	}
	// On a paid plan the same file is sent.
	res, _ = pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Pinned != 1 {
		t.Fatalf("paid plan %+v", res)
	}
}

func TestPinataRoomIsReservedAcrossWorkers(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fill(fp, restore.PinataFreeFiles-5, 10)
	var items []pnItem
	for i := range 12 {
		items = append(items, pnFile(int64(20+i), 1000, testutil.KuboDefault, "pinned"))
	}
	f := pnFolder(t, items...)
	d := pnDest(fp, pnJWT)
	d.Free = true
	res, _ := pnRun(t, f, d, 8)
	if res.Pinned != 5 || res.NotSent != 7 || res.Failed != 0 {
		t.Fatalf("result %+v", res)
	}
	if n := nFiles(fp); n != restore.PinataFreeFiles {
		t.Fatalf("the account holds %d files", n)
	}
}

func TestPinataDuplicateAnswerIsSuccessAndCountsByID(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fill(fp, restore.PinataFreeFiles-1, 10)
	f := pnFolder(t, pnFile(40, 1000, testutil.KuboDefault, "pinned"), pnFile(41, 1000, testutil.KuboDefault, "pinned"))
	d := pnDest(fp, pnJWT)
	d.Free = true
	ctx := context.Background()
	if _, err := d.Walk(ctx); err != nil {
		t.Fatal(err)
	}
	// The account gets the first file's bytes after the walk, so its
	// upload is answered as a duplicate.
	data := testutil.RandomBytes(40, 1000)
	fp.Add(data, testutil.KuboDefault)
	c0, _ := cid.Decode(f.cids[0])
	c1, _ := cid.Decode(f.cids[1])
	if err := d.Put(ctx, c0, f.car(f.cids[0])); err != nil {
		t.Fatal(err)
	}
	fp.Mu.Lock()
	dup := fp.Uploads[0].Duplicate
	fp.Mu.Unlock()
	if !dup {
		t.Fatal("the fake did not answer a duplicate")
	}
	if _, err := d.Check(ctx, c0, t.TempDir(), 0); err != nil {
		t.Fatal(err)
	}
	// The walk did not list the duplicate's id, so it takes room: the
	// account now holds 500 files, and the second file does not fit.
	if err := d.Put(ctx, c1, f.car(f.cids[1])); !errors.Is(err, restore.ErrNotSent) {
		t.Fatalf("Put: %v", err)
	}
}

func TestPinataSkipsWhatTheAccountHolds(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	data := testutil.RandomBytes(42, 1000)
	f := pnFolder(t, pnItem{data: data, p: testutil.KuboDefault})
	c, _ := cid.Decode(f.cids[0])
	// The account lists it under its CIDv1 text.
	v1 := cid.NewCidV1(c.Type(), c.Hash()).String()
	fp.Mu.Lock()
	fp.Files = append(fp.Files, testutil.PinataFile{ID: "0000bbbb-00000001", CID: v1, Name: v1, Size: 1011, Data: data})
	fp.Mu.Unlock()

	// Without a walk, Pinned asks under each text form.
	ok, err := pnDest(fp, pnJWT).Pinned(context.Background(), c)
	if err != nil || !ok {
		t.Fatalf("Pinned %v %v", ok, err)
	}
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Pinned != 1 || fp.CallCount("upload") != 0 {
		t.Fatalf("result %+v, %d uploads", res, fp.CallCount("upload"))
	}
}

// pnWrong makes d upload the v0 file with the v1 profile, so Pinata
// answers with another CID.
func pnWrong(t *testing.T, fp *testutil.FakePinata) (*restore.Pinata, *folder, cid.Cid) {
	f := pnFolder(t, pnFile(50, 1000, testutil.KuboDefault, "pinned"))
	d := pnDest(fp, pnJWT)
	restore.SetForcedProfile(d, "v1")
	c, _ := cid.Decode(f.cids[0])
	return d, f, c
}

func TestPinataWrongCIDIsDeletedAndRecorded(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fill(fp, 3, 10)
	d, f, _ := pnWrong(t, fp)
	res, _ := pnRun(t, f, d, 1)
	if res.Stopped != nil || res.Failed != 1 {
		t.Fatalf("result %+v", res)
	}
	r := f.restore(f.cids[0], manifest.KindPinata)
	if r == nil || r.Status != manifest.RestoreFailed || !strings.Contains(r.Error, "deleted") {
		t.Fatalf("record %+v", r)
	}
	fp.Mu.Lock()
	defer fp.Mu.Unlock()
	if len(fp.Deleted) != 1 || len(fp.Files) != 3 {
		t.Fatalf("deleted %v, %d files left", fp.Deleted, len(fp.Files))
	}
}

func TestPinataWrongCIDDeleteGuards(t *testing.T) {
	answer := func(id, c string, dup bool) *testutil.FakeAnswer {
		d := ""
		if dup {
			d = `,"is_duplicate":true`
		}
		return &testutil.FakeAnswer{Status: 200, Body: fmt.Sprintf(`{"data":{"id":%q,"cid":%q,"size":80%s}}`, id, c, d)}
	}
	other := testutil.ImportFile(t, testutil.NewMemDAG(), []byte("other bytes"), testutil.KuboCIDv1).String()
	cases := []struct {
		name  string
		setup func(t *testing.T, fp *testutil.FakePinata, d *restore.Pinata, c cid.Cid)
		why   string
	}{
		{"not an id", func(t *testing.T, fp *testutil.FakePinata, d *restore.Pinata, c cid.Cid) {
			fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
				if kind == "upload" {
					return answer("../files", other, false)
				}
				return nil
			}
		}, "shape of an id"},
		{"incomplete walk", func(t *testing.T, fp *testutil.FakePinata, d *restore.Pinata, c cid.Cid) {
			fill(fp, 15, 10)
			fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
				if kind == "list" && r.URL.Query().Get("pageToken") != "" {
					return &testutil.FakeAnswer{Status: 500, Body: `{"error":"internal"}`}
				}
				return nil
			}
		}, "not complete"},
		{"id held before", func(t *testing.T, fp *testutil.FakePinata, d *restore.Pinata, c cid.Cid) {
			fill(fp, 1, 10)
			fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
				if kind == "upload" {
					return answer("0000aaaa-00000000", other, false)
				}
				return nil
			}
		}, "held a file with that id"},
		{"CID held before", func(t *testing.T, fp *testutil.FakePinata, d *restore.Pinata, c cid.Cid) {
			fp.Add([]byte("other bytes"), testutil.KuboCIDv1)
			fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
				if kind == "upload" {
					return answer("01a25d11-ffff-7000-8000-000000000999", other, false)
				}
				return nil
			}
		}, "held that CID"},
		{"answer not a CID", func(t *testing.T, fp *testutil.FakePinata, d *restore.Pinata, c cid.Cid) {
			fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
				if kind == "upload" {
					return answer("01a25d11-ffff-7000-8000-000000000999", "not a cid", false)
				}
				return nil
			}
		}, "could not be read"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fp := testutil.NewFakePinata(t, pnJWT)
			d, f, c := pnWrong(t, fp)
			tc.setup(t, fp, d, c)
			before := nFiles(fp)
			err := d.Put(context.Background(), c, f.car(f.cids[0]))
			if !errors.Is(err, restore.ErrWrongCID) || d.Fatal(err) {
				t.Fatalf("Put: %v", err)
			}
			if !strings.Contains(err.Error(), tc.why) || !strings.Contains(err.Error(), "removing by hand in Pinata's console") ||
				!strings.Contains(err.Error(), c.String()) {
				t.Fatalf("Put: %v", err)
			}
			if fp.CallCount("delete") != 0 || nFiles(fp) < before {
				t.Fatalf("%d deletes", fp.CallCount("delete"))
			}
		})
	}
}

func TestPinataWrongCIDNeverDeletesThisRunsGoodUploads(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(51, 1000, testutil.KuboDefault, "pinned"), pnFile(52, 1000, testutil.KuboDefault, "pinned"))
	d := pnDest(fp, pnJWT)
	ctx := context.Background()
	c0, _ := cid.Decode(f.cids[0])
	c1, _ := cid.Decode(f.cids[1])
	if err := d.Put(ctx, c0, f.car(f.cids[0])); err != nil {
		t.Fatal(err)
	}
	fp.Mu.Lock()
	good := fp.Files[0]
	fp.Mu.Unlock()
	other := testutil.ImportFile(t, testutil.NewMemDAG(), []byte("other bytes"), testutil.KuboCIDv1).String()
	for _, a := range []struct{ id, cid, why string }{
		{good.ID, other, "one of this run's uploads"},
		{"01a25d11-ffff-7000-8000-000000000999", good.CID, "one this run uploaded and keeps"},
	} {
		fp.Mu.Lock()
		fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
			if kind == "upload" {
				return &testutil.FakeAnswer{Status: 200, Body: fmt.Sprintf(`{"data":{"id":%q,"cid":%q}}`, a.id, a.cid)}
			}
			return nil
		}
		fp.Mu.Unlock()
		// Each answer stands for a run of its own: a wrong CID stops the
		// profile for the rest of a run.
		restore.ResumeProfiles(d)
		// c1 has the right CID, but the answer names another.
		err := d.Put(ctx, c1, f.car(f.cids[1]))
		if !errors.Is(err, restore.ErrWrongCID) || !strings.Contains(err.Error(), a.why) {
			t.Fatalf("Put: %v", err)
		}
	}
	if fp.CallCount("delete") != 0 || fp.Holds(good.CID) != 1 {
		t.Fatal("a good upload was touched")
	}
}

func TestPinataWrongCIDDeleteNotConfirmed(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	d, f, c := pnWrong(t, fp)
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		if kind == "delete" {
			return &testutil.FakeAnswer{Status: 200, Body: `{"data":null}`}
		}
		return nil
	}
	err := d.Put(context.Background(), c, f.car(f.cids[0]))
	if !errors.Is(err, restore.ErrWrongCID) || !strings.Contains(err.Error(), "not confirmed") ||
		!strings.Contains(err.Error(), "removing by hand") {
		t.Fatalf("Put: %v", err)
	}
}

func TestPinataCheckNeedsTheListAndTheBytes(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t,
		pnFile(60, 1000, testutil.KuboDefault, "pinned"),
		pnFile(61, 300_000, testutil.KuboDefault, "pinned"),
		pnFile(62, 1000, testutil.KuboCIDv1, "pinned"),
		pnFile(63, 1000, testutil.KuboDefault, "pinned"),
		pnFile(64, 1000, testutil.KuboDefault, "pinned"),
	)
	fp.Mu.Lock()
	fp.Unlisted[f.cids[0]] = true
	fp.Serve[f.cids[1]] = testutil.RandomBytes(99, 300_000)
	fp.NotServed[f.cids[2]] = 10
	// The gateway's view trails the upload, then catches up.
	fp.NotServed[f.cids[3]] = 2
	fp.Mu.Unlock()
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Failed != 3 || res.Pinned != 2 {
		t.Fatalf("result %+v", res)
	}
	for i, want := range []string{"does not show it", "not this file", "ERR_ID:00006"} {
		r := f.restore(f.cids[i], manifest.KindPinata)
		if r.Status != manifest.RestoreFailed || !strings.Contains(r.Error, want) {
			t.Errorf("%d: %+v", i, r)
		}
	}
}

func TestPinataGatewayWithAccessControlsFailsEachFileUntilTheBreaker(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fp.GatewayLocked = true
	f := pnFolder(t, pnFile(65, 1000, testutil.KuboDefault, "pinned"), pnFile(66, 1000, testutil.KuboDefault, "pinned"),
		pnFile(67, 1000, testutil.KuboDefault, "pinned"), pnFile(68, 1000, testutil.KuboDefault, "pinned"))
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	var last *restore.StopAfterError
	if !errors.As(res.Stopped, &last) || res.Failed != 3 || res.Remaining != 1 || !strings.Contains(last.Note, "access controls") {
		t.Fatalf("result %+v", res)
	}
	for _, c := range f.cids[:3] {
		r := f.restore(c, manifest.KindPinata)
		if r == nil || r.Status != manifest.RestoreFailed || !strings.Contains(r.Error, "It was uploaded, but it could not be checked") {
			t.Fatalf("recorded %+v", r)
		}
	}
	if r := f.restore(f.cids[3], manifest.KindPinata); r != nil {
		t.Fatalf("recorded %+v", r)
	}
}

func TestPinataFatalAnswersStopWithoutRecording(t *testing.T) {
	status := func(kind string, code int, body string, hdr map[string]string) func(*testutil.FakePinata) {
		return func(fp *testutil.FakePinata) {
			fp.Hook = func(k string, r *http.Request) *testutil.FakeAnswer {
				if k == kind {
					return &testutil.FakeAnswer{Status: code, Body: body, Header: hdr}
				}
				return nil
			}
		}
	}
	cases := []struct {
		name  string
		jwt   string
		setup func(*testutil.FakePinata)
	}{
		{"key refused", "a.b.c", func(*testutil.FakePinata) {}},
		{"scope missing", pnJWT, status("list", 403, `{"error":{"reason":"NO_SCOPES_FOUND","details":"This key does not have the required scopes associated with it"}}`, nil)},
		{"upload refuses the key", pnJWT, status("upload", 401, `{"error":"not authenticated"}`, nil)},
		{"upload scope missing", pnJWT, status("upload", 403, `{"error":{"reason":"NO_SCOPES_FOUND","details":"This key does not have the required scopes associated with it"}}`, nil)},
		{"upload redirect", pnJWT, status("upload", 307, ``, map[string]string{"Location": "https://example.com/"})},
		{"gateway limited", pnJWT, status("gateway", 429, `Too Many Requests`, nil)},
		{"limited", pnJWT, func(fp *testutil.FakePinata) { fp.Throttle = 1000 }},
		{"limited with retry-after", pnJWT, status("upload", 429, `{"error":"slow down"}`, map[string]string{"Retry-After": "1"})},
		{"unavailable", pnJWT, status("list", 503, `{"error":"unavailable"}`, nil)},
		{"list fails", pnJWT, status("list", 500, `{"error":"internal"}`, nil)},
		{"redirect", pnJWT, status("list", 302, ``, map[string]string{"Location": "https://example.com/"})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fp := testutil.NewFakePinata(t, pnJWT)
			tc.setup(fp)
			f := pnFolder(t, pnFile(70, 1000, testutil.KuboDefault, "pinned"), pnFile(71, 1000, testutil.KuboDefault, "pinned"))
			res, _ := pnRun(t, f, pnDest(fp, tc.jwt), 1)
			if res.Stopped == nil || res.Failed != 0 || res.Pinned != 0 {
				t.Fatalf("result %+v", res)
			}
			for _, c := range f.cids {
				if r := f.restore(c, manifest.KindPinata); r != nil {
					t.Fatalf("recorded %+v", r)
				}
			}
			noPnSecret(t, "the reason the run stopped", res.Stopped.Error())
		})
	}
}

func TestPinataUnreachableStopsTheRun(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	d := pnDest(fp, pnJWT)
	fp.Srv.Close()
	f := pnFolder(t, pnFile(72, 1000, testutil.KuboDefault, "pinned"))
	res, _ := pnRun(t, f, d, 1)
	if res.Stopped == nil || !errors.Is(res.Stopped, pinata.ErrUnreachable) || res.Failed != 0 {
		t.Fatalf("result %+v", res)
	}
}

func TestPinataSlowDownIsRetried(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fp.Throttle = 2
	f := pnFolder(t, pnFile(73, 1000, testutil.KuboDefault, "pinned"))
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Pinned != 1 {
		t.Fatalf("result %+v", res)
	}
}

func TestPinataAnswerThatIsNotUnderstoodFailsOneCID(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		if kind == "upload" {
			return &testutil.FakeAnswer{Status: 400, Body: `{"error":{"reason":"INVALID","details":"something new ` + pnJWT + ` owner@example.com"}}`}
		}
		return nil
	}
	f := pnFolder(t, pnFile(74, 1000, testutil.KuboDefault, "pinned"))
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Stopped != nil || res.Failed != 1 {
		t.Fatalf("result %+v", res)
	}
	r := f.restore(f.cids[0], manifest.KindPinata)
	if !strings.Contains(r.Error, "something new") || !strings.Contains(r.Error, "HTTP 400") {
		t.Fatalf("record %+v", r)
	}
	b, _ := os.ReadFile(filepath.Join(f.m.Dir(), manifest.FileName))
	noPnSecret(t, "the manifest", string(b))
}

func TestPinataJWTIsNeverSaved(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	f := pnFolder(t, pnFile(75, 1000, testutil.KuboDefault, "pinned"), pnFile(76, 1000, testutil.KuboDefault, "pinned"))
	fp.Mu.Lock()
	fp.Unlisted[f.cids[1]] = true
	fp.Mu.Unlock()
	res, _ := pnRun(t, f, pnDest(fp, pnJWT), 1)
	if res.Pinned != 1 || res.Failed != 1 {
		t.Fatalf("result %+v", res)
	}
	b, _ := os.ReadFile(filepath.Join(f.m.Dir(), manifest.FileName))
	noPnSecret(t, "the manifest", string(b))
	if bytes.Contains(b, []byte("Bearer")) {
		t.Fatal("an Authorization header is in the manifest")
	}
}

func TestPinataProbe(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	d := pnDest(fp, pnJWT)
	if err := d.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	bad := pnDest(fp, "a.b.c")
	err := bad.Probe(context.Background())
	if err == nil || !pinata.Refused(err) || !bad.Fatal(err) {
		t.Fatalf("Probe with a made-up key: %v", err)
	}
}

func TestPinataWalkFollowsEveryPage(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fill(fp, 25, 7)
	d := pnDest(fp, pnJWT)
	a, err := d.Walk(context.Background())
	if err != nil || !a.Complete || a.Files != 25 || a.Bytes != 175 {
		t.Fatalf("walk %+v %v", a, err)
	}
	// Three pages of files, then the empty page that ends the list.
	if n := fp.CallCount("list"); n != 4 {
		t.Fatalf("%d pages asked for", n)
	}
	// The walk is made once.
	d.Walk(context.Background())
	if n := fp.CallCount("list"); n != 4 {
		t.Fatalf("%d pages asked for after a second walk", n)
	}
}

func TestPinataWalkFollowsAnEmptyPageWithAToken(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		if kind == "list" && r.URL.Query().Get("pageToken") == "" {
			return &testutil.FakeAnswer{Status: 200, Body: `{"data":{"files":[],"next_page_token":"MDAwMHw="}}`}
		}
		return nil
	}
	a, err := pnDest(fp, pnJWT).Walk(context.Background())
	if err != nil || !a.Complete || fp.CallCount("list") != 2 {
		t.Fatalf("walk %+v %v, %d pages", a, err, fp.CallCount("list"))
	}
}

func TestPinataWalkStopsOnARepeatedToken(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	fp.Hook = func(kind string, r *http.Request) *testutil.FakeAnswer {
		if kind == "list" {
			return &testutil.FakeAnswer{Status: 200, Body: `{"data":{"files":[],"next_page_token":"same"}}`}
		}
		return nil
	}
	a, err := pnDest(fp, pnJWT).Walk(context.Background())
	if err != nil || a.Complete || !strings.Contains(a.Why, "already used") {
		t.Fatalf("walk %+v %v", a, err)
	}
	// On a free plan an incomplete walk sends nothing and stops the run.
	f := pnFolder(t, pnFile(77, 1000, testutil.KuboDefault, "pinned"))
	d := pnDest(fp, pnJWT)
	d.Free = true
	res, _ := pnRun(t, f, d, 1)
	if res.Stopped == nil || !restore.AccountUnknown(res.Stopped) || fp.CallCount("upload") != 0 {
		t.Fatalf("result %+v", res)
	}
}

func TestPinataPacesEveryHostTogether(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	c := pinata.New(fp.URL(), fp.URL(), pnJWT, 50*time.Millisecond)
	d := restore.NewPinata(c, fp.URL())
	f := pnFolder(t, pnFile(78, 1000, testutil.KuboDefault, "pinned"), pnFile(79, 1000, testutil.KuboDefault, "pinned"))
	res, _ := pnRun(t, f, d, 2)
	if res.Pinned != 2 {
		t.Fatalf("result %+v", res)
	}
	fp.Mu.Lock()
	defer fp.Mu.Unlock()
	for i := 1; i < len(fp.Calls); i++ {
		if gap := fp.Calls[i].At.Sub(fp.Calls[i-1].At); gap < 40*time.Millisecond {
			t.Fatalf("calls %d and %d (%s, %s) %s apart", i-1, i, fp.Calls[i-1].Kind, fp.Calls[i].Kind, gap)
		}
	}
}

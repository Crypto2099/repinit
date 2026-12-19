package wallet

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/backup"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/koios"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/testutil"
)

func TestRouteSortsAddresses(t *testing.T) {
	stakes, payments, sent, notes, err := Route(ScanOptions{Addresses: []string{base1, enter}})
	if err != nil {
		t.Fatal(err)
	}
	if len(stakes) != 1 || stakes[0] != stake1 || len(payments) != 1 || payments[0] != enter {
		t.Errorf("stakes %v, payments %v", stakes, payments)
	}
	if len(sent) != 2 || sent[0] != stake1 || sent[1] != enter || len(notes) != 2 {
		t.Errorf("sent %v, notes %v", sent, notes)
	}
	if _, _, _, _, err := Route(ScanOptions{Addresses: []string{"nonsense"}}); err == nil {
		t.Error("an entry that is no address was accepted")
	}
}

// A session's scan keeps scan.jsonl and scan.txt, and no address is in
// scan.txt: the addresses are shown by the caller, not by the scan.
func TestSessionScanKeepsFilesWithoutAddresses(t *testing.T) {
	f := testutil.NewWallet(t)
	srv := httptest.NewServer(f)
	defer srv.Close()
	dir := t.TempDir()
	var out bytes.Buffer
	s, err := OpenSession(Options{Dir: dir}, &out, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c := koios.New("")
	c.BaseURL = srv.URL
	res, err := s.Scan(context.Background(), c, ScanOptions{Addresses: []string{base1}, History: 50})
	if err != nil {
		t.Fatal(err)
	}
	if res.Assets == 0 {
		t.Error("no assets counted")
	}
	for _, name := range []string{scanCopyName, scanTextName} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || len(b) == 0 {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(string(b), base1) || strings.Contains(string(b), stake1) {
			t.Errorf("%s holds an address", name)
		}
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, "*.new")); len(matches) != 0 {
		t.Errorf("left behind: %v", matches)
	}
	c2, err := s.ReadScan()
	if err != nil || c2.Assets != res.Assets {
		t.Errorf("ReadScan: %+v, %v", c2, err)
	}
}

// A caller that holds the folder's lock passes it in; the session neither
// takes a second lock nor releases the caller's.
func TestSessionUnderAHeldLock(t *testing.T) {
	dir := t.TempDir()
	lock, err := fsutil.TryLock(filepath.Join(dir, lockName))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	if _, err := OpenSession(Options{Dir: dir}, io.Discard, nil); err == nil {
		t.Fatal("a second lock was taken on a held folder")
	}
	s, err := OpenSession(Options{Dir: dir}, io.Discard, lock)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if l, err := fsutil.TryLock(filepath.Join(dir, lockName)); err == nil {
		l.Unlock()
		t.Error("Close released a lock the caller holds")
	}
}

func TestSessionScanRefusesWhatItCannotScan(t *testing.T) {
	f := testutil.NewWallet(t)
	srv := httptest.NewServer(f)
	defer srv.Close()
	dir := t.TempDir()
	s, err := OpenSession(Options{Dir: dir}, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c := koios.New("")
	c.BaseURL = srv.URL
	if _, err := s.Scan(context.Background(), c, ScanOptions{Addresses: []string{base1}, History: 50}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, scanCopyName)
	before, _ := os.ReadFile(path)
	f.Mu.Lock()
	sent := len(f.Paths)
	f.Mu.Unlock()
	for name, so := range map[string]ScanOptions{
		"nothing":     {},
		"both":        {Policy: strings.Repeat("a1", 28), Addresses: []string{base1}},
		"short ID":    {Policy: "abcd"},
		"not hex":     {Policy: strings.Repeat("zz", 28)},
		"bad address": {Addresses: []string{"nonsense"}},
	} {
		if _, err := s.Scan(context.Background(), c, so); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) || len(before) == 0 {
		t.Error("a refused scan changed scan.jsonl")
	}
	// A refusal sends nothing: the check is made before any request.
	f.Mu.Lock()
	if len(f.Paths) != sent {
		t.Errorf("refused scans sent %d requests", len(f.Paths)-sent)
	}
	f.Mu.Unlock()
	// A policy ID in capitals is the same ID, in lower case.
	o, err := (ScanOptions{Policy: " " + strings.ToUpper(strings.Repeat("a1", 28)) + " "}).options()
	if err != nil || o.policy != strings.Repeat("a1", 28) {
		t.Errorf("capitals: %q %v", o.policy, err)
	}
}

// A scan that completes replaces the plan, the checks and everything built
// on them, and the folder's stored checks come back with ReadScan.
func TestSessionRescanReplacesThePlan(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	x := testutil.ImportFile(t, dag, pngBytes(21, 400), testutil.KuboDefault)
	gw, rt, _ := testutil.NewFakeIPFS(t, dag, nil)
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p0", AssetName: "01",
		References: []refRecord{ipfsRef("image", x, "", "image/png")}}})
	dir := t.TempDir()
	o := Options{Dir: dir, In: in, Gateways: []string{gw}, Router: rt, CheckWorkers: 2, Concurrency: 2, IdleFound: time.Second, IdleNobody: time.Second}
	s, err := OpenSession(o, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	n, err := s.ReadScan()
	if err != nil || n.Targets != 1 {
		t.Fatalf("%+v %v", n, err)
	}
	if got := s.Summarize(0); got.NotChecked != 1 {
		t.Errorf("before any check: %+v", got)
	}
	if err := s.Check(context.Background(), CheckOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := s.Summarize(0); got.Found != 1 {
		t.Errorf("after the check: %+v", got)
	}
	// A new session in the same folder sees the stored answers at once.
	s.Close()
	o.In = ""
	s2, err := OpenSession(o, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if _, err := s2.ReadScan(); err != nil {
		t.Fatal(err)
	}
	if got := s2.Summarize(0); got.Found != 1 || got.NotChecked != 0 {
		t.Errorf("stored checks not read: %+v", got)
	}

	f := testutil.NewWallet(t)
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := koios.New("")
	c.BaseURL = srv.URL
	if _, err := s2.Scan(context.Background(), c, ScanOptions{Addresses: []string{base1}, History: 50}); err != nil {
		t.Fatal(err)
	}
	if err := s2.Check(context.Background(), CheckOptions{}); err == nil {
		t.Error("the check ran on the plan of the scan that was replaced")
	}
	if _, err := s2.Select(context.Background(), Choices{}); err == nil {
		t.Error("a selection was made on the checks of the scan that was replaced")
	}
	n, err = s2.ReadScan()
	if err != nil || n.Assets != 11 {
		t.Errorf("ReadScan after the new scan: %+v %v", n, err)
	}
}

// The user's answers come after the folder is open: the choices go to Select
// and the node to Check, and Backup says how it ended.
func TestSessionTakesAnswersStepByStep(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	small := testutil.ImportFile(t, dag, pngBytes(31, 400), testutil.KuboDefault)
	mid := testutil.ImportFile(t, dag, pngBytes(32, 3000), testutil.KuboDefault)
	gw, rt, _ := testutil.NewFakeIPFS(t, dag, nil)
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p0", AssetName: "01",
		References: []refRecord{ipfsRef("image", small, "", "image/png"), ipfsRef("extra.other", mid, "", "image/png")}}})
	dir := t.TempDir()
	s, err := OpenSession(Options{Dir: dir, In: in, Gateways: []string{gw}, Router: rt, CheckWorkers: 2, Concurrency: 2,
		IdleFound: time.Second, IdleNobody: time.Second}, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.ReadScan(); err != nil {
		t.Fatal(err)
	}
	if err := s.Check(context.Background(), CheckOptions{}); err != nil {
		t.Fatal(err)
	}
	sum := s.Summarize(1000)
	if sum.Found != 2 || sum.Listed != 1 {
		t.Errorf("summary %+v", sum)
	}
	// The other reference is chosen, with a limit of its own that it is
	// over, while the image's limit is generous.
	sel, err := s.Select(context.Background(), Choices{Cap: 1 << 20, OtherCap: 1000, Other: func(string) bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	if sel.Distinct != 1 || sel.Counts[selTooLarge] != 1 {
		t.Errorf("selection %+v", sel)
	}
	// With no limit on it, both are selected.
	if sel, err = s.Select(context.Background(), Choices{Other: func(string) bool { return true }}); err != nil || sel.Distinct != 2 {
		t.Fatalf("selection %+v %v", sel, err)
	}
	if need, free, err := s.Space(); err != nil || need <= 0 || free <= 0 {
		t.Errorf("space %d %d %v", need, free, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := s.Backup(ctx, BackupOptions{})
	if err != nil || res.Stopped == nil {
		t.Errorf("a stopped backup: %+v %v", res, err)
	}
	res, err = s.Backup(context.Background(), BackupOptions{})
	if err != nil || res.BackedUp != 2 {
		t.Errorf("the backup: %+v %v", res, err)
	}
}

// A declared size past 2^63 is the largest size in a summary, never negative.
func TestSummarizeStopsAtTheLargestSize(t *testing.T) {
	root, _ := cid.Decode(testutil.CidV0)
	tgt := &btarget{Key: canonical(root), Root: root, asked: true, base: true}
	s := &Session{p: &bplan{targets: []*btarget{tgt}}, checks: map[string]*checkRec{
		tgt.Key: {Key: tgt.Key, Found: true, End: root.String(), Kind: "file", DAGBytes: math.MaxUint64}}}
	got := s.Summarize(100)
	if got.FoundBytes != math.MaxInt64 || got.OverLimitBytes != math.MaxInt64 || got.OverLimit != 1 {
		t.Errorf("%+v", got)
	}
}

// sessionFixture is a folder with one scan whose one file is served by a fake
// gateway; the file has several blocks, so the check does not keep it whole.
func sessionFixture(t *testing.T, content []byte, inDAG bool) (o Options, dag *testutil.MemDAG, c cid.Cid) {
	t.Helper()
	noPace(t)
	dag = testutil.NewMemDAG()
	scratch := testutil.NewMemDAG()
	if inDAG {
		c = testutil.ImportFile(t, dag, content, testutil.KuboDefault)
	} else {
		c = testutil.ImportFile(t, scratch, content, testutil.KuboDefault)
	}
	gw, rt, _ := testutil.NewFakeIPFS(t, dag, nil)
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p0", AssetName: "01",
		References: []refRecord{ipfsRef("image", c, "", "image/png")}}})
	return Options{Dir: t.TempDir(), In: in, Gateways: []string{gw}, Router: rt, CheckWorkers: 2, Concurrency: 2,
		IdleFound: time.Second, IdleNobody: time.Second}, dag, c
}

// A session that reads the stored checks and skips Check still has the
// gateways, so nothing is recorded as failed for want of a source.
func TestBackupWithoutCheckStillHasSources(t *testing.T) {
	o, _, _ := sessionFixture(t, pngBytes(41, 600_000), true)
	s, err := OpenSession(o, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadScan(); err != nil {
		t.Fatal(err)
	}
	if err := s.Check(context.Background(), CheckOptions{}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	o.In = ""
	s2, err := OpenSession(o, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if _, err := s2.ReadScan(); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Select(context.Background(), Choices{}); err != nil {
		t.Fatal(err)
	}
	res, err := s2.Backup(context.Background(), BackupOptions{})
	if err != nil || res.BackedUp != 1 || res.Failed != 0 {
		t.Errorf("%+v %v", res, err)
	}
}

// Targets not found are asked about again only with Recheck.
func TestRecheckAsksAgainOnlyOnRequest(t *testing.T) {
	o, dag, c := sessionFixture(t, pngBytes(42, 400), false)
	s, err := OpenSession(o, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.ReadScan(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.Check(ctx, CheckOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := s.Summarize(0); got.NotFound != 1 {
		t.Fatalf("%+v", got)
	}
	// The content turns up on the network.
	testutil.ImportFile(t, dag, pngBytes(42, 400), testutil.KuboDefault)
	_ = c
	if err := s.Check(ctx, CheckOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := s.Summarize(0); got.NotFound != 1 {
		t.Errorf("asked again without Recheck: %+v", got)
	}
	if err := s.Check(ctx, CheckOptions{Recheck: true}); err != nil {
		t.Fatal(err)
	}
	if got := s.Summarize(0); got.Found != 1 {
		t.Errorf("not asked again with Recheck: %+v", got)
	}
}

func TestBackupRefusesAFullDiskUnlessToldToGoOn(t *testing.T) {
	o, _, _ := sessionFixture(t, pngBytes(43, 400), true)
	s, err := OpenSession(o, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if _, err := s.ReadScan(); err != nil {
		t.Fatal(err)
	}
	if err := s.Check(ctx, CheckOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Select(ctx, Choices{}); err != nil {
		t.Fatal(err)
	}
	s.sel.backup[0].Size = 1 << 60 // more than any disk
	if need, free, err := s.Space(); err != nil || need <= free {
		t.Fatalf("space %d %d %v", need, free, err)
	}
	if _, err := s.Backup(ctx, BackupOptions{}); err == nil || !strings.Contains(err.Error(), "disk has") {
		t.Errorf("no refusal: %v", err)
	}
	res, err := s.Backup(ctx, BackupOptions{IgnoreSpace: true})
	if err != nil || res.BackedUp != 1 {
		t.Errorf("%+v %v", res, err)
	}
}

// The backup stage's summary lines are for the command; a caller with an
// event handler gets events only.
func TestBackupSummaryIsQuietWithAnEventHandler(t *testing.T) {
	for _, handler := range []bool{false, true} {
		o, _, _ := sessionFixture(t, pngBytes(44, 400), true)
		var out bytes.Buffer
		events := 0
		if handler {
			o.OnEvent = func(backup.Event) { events++ }
		}
		s, err := OpenSession(o, &out, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		s.ReadScan()
		if err := s.Check(ctx, CheckOptions{}); err != nil {
			t.Fatal(err)
		}
		s.Select(ctx, Choices{})
		if _, err := s.Backup(ctx, BackupOptions{}); err != nil {
			t.Fatal(err)
		}
		s.Close()
		if has := strings.Contains(out.String(), "Backup: "); has == handler {
			t.Errorf("handler %v: summary printed %v", handler, has)
		}
		if handler && events == 0 {
			t.Error("no events reached the handler")
		}
	}
}

// A new ReadScan forgets the selection and what was built on it; a new
// Select forgets the results of the earlier one.
func TestReadScanAndSelectClearState(t *testing.T) {
	o, _, _ := sessionFixture(t, pngBytes(45, 400), true)
	s, err := OpenSession(o, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	s.ReadScan()
	if err := s.Check(ctx, CheckOptions{}); err != nil {
		t.Fatal(err)
	}
	s.Select(ctx, Choices{})
	s.rows, s.bres = []indexRow{{}}, &backup.Result{}
	s.Select(ctx, Choices{})
	if s.rows != nil || s.bres != nil {
		t.Error("Select kept the results of an earlier selection")
	}
	s.rows, s.bres = []indexRow{{}}, &backup.Result{}
	s.ReadScan()
	if s.sel != nil || s.rows != nil || s.bres != nil {
		t.Error("ReadScan kept what was built on the earlier read")
	}
}

// Summary counts tokens by what their metadata points at, from the scan the
// session read, whether the scan was made now or earlier.
func TestSummaryCountsTheScan(t *testing.T) {
	f := testutil.NewWallet(t)
	srv := httptest.NewServer(f)
	defer srv.Close()
	s, err := OpenSession(Options{Dir: t.TempDir()}, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.Summary(); got != (TokenSummary{}) {
		t.Errorf("before a scan was read: %+v", got)
	}
	c := koios.New("")
	c.BaseURL = srv.URL
	if _, err := s.Scan(context.Background(), c, ScanOptions{Addresses: []string{base1}, History: 50}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadScan(); err != nil {
		t.Fatal(err)
	}
	want := TokenSummary{Tokens: 11, Policies: 3, WithIPFS: 8, Files: 2, OnChain: 1, Web: 0, Arweave: 1, RegistryOnly: 1, NoMetadata: 2, Guesses: 1}
	if got := s.Summary(); got != want {
		t.Errorf("summary %+v, want %+v", got, want)
	}
}

// A caller's manifest is the session's, so what one writes the other sees.
func TestSessionUsesTheCallersManifest(t *testing.T) {
	dir := t.TempDir()
	m, err := manifest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := OpenSession(Options{Dir: dir, Manifest: m}, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.manifest()
	if err != nil || got != m {
		t.Fatalf("the session opened its own copy: %v", err)
	}
	m.Update(func(m *manifest.Manifest) error {
		m.Source = &manifest.Source{Kind: manifest.SourceWallet, Address: stake1}
		return nil
	})
	got.Update(func(m *manifest.Manifest) error { m.Add(&manifest.Pin{CID: "Qm1", State: "wallet"}); return nil })
	disk, _ := manifest.Open(dir)
	if disk.Source == nil || len(disk.Pins) != 1 {
		t.Errorf("one write overwrote the other: %+v, %d pins", disk.Source, len(disk.Pins))
	}
}

func TestParseInputDropsInvisibleCharacters(t *testing.T) {
	in, err := ParseInput(stake1[:10] + "\u200b" + stake1[10:] + "\ufeff")
	if err != nil || in.Address != stake1 {
		t.Errorf("%+v, %v", in, err)
	}
}

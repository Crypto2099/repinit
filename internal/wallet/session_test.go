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

	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/koios"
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
	// A policy ID in capitals is the same ID.
	if _, err := (ScanOptions{Policy: strings.ToUpper(strings.Repeat("a1", 28))}).options(); err != nil {
		t.Errorf("capitals: %v", err)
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

package wallet

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/testutil"
)

// A session run to its end with the wizard's advice: the report opens with
// what the reader can do, in plain words, the technical sections follow,
// and the outcome counts what the run did.
func TestPlainReportAndOutcome(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	img := testutil.ImportFile(t, dag, pngBytes(80, 3000), testutil.KuboDefault)
	page := testutil.ImportFile(t, dag, []byte("<html><script>1</script></html>"), testutil.KuboDefault)
	zip := testutil.ImportFile(t, dag, append([]byte("PK\x03\x04"), testutil.RandomBytes(81, 900)...), testutil.KuboDefault)
	gone := testutil.ImportFile(t, testutil.NewMemDAG(), pngBytes(82, 500), testutil.KuboDefault)
	gw, rt, _ := testutil.NewFakeIPFS(t, dag, nil)
	in := writeScan(t, []record{
		{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", Name: "One", References: []refRecord{
			ipfsRef("image", img, "", "image/png"), ipfsRef("files[0].src", page, "", "text/html"), ipfsRef("download", zip, "", "application/zip")}},
		{Fingerprint: fp(2), FingerprintMatches: true, PolicyID: "p", AssetName: "02", Name: "Two", References: []refRecord{ipfsRef("image", gone, "", "image/png")}},
		{Fingerprint: fp(3), FingerprintMatches: true, PolicyID: "p", AssetName: "03", Name: "Three"},
	})
	s, err := OpenSession(Options{Dir: t.TempDir(), In: in, Gateways: []string{gw}, Router: rt, CheckWorkers: 2, Concurrency: 2,
		IdleFound: time.Second, IdleNobody: time.Second}, io.Discard, nil)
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
	sum := s.Summarize(800)
	if sum.OtherFound != 1 || sum.OtherOver != 1 || sum.OtherOverBytes < 900 || sum.OverLimit != 1 {
		t.Errorf("summary %+v", sum)
	}
	big := s.Largest(5, 800)
	if len(big) != 1 || big[0].Name != "One" || big[0].Bytes < 3000 {
		t.Errorf("largest %+v", big)
	}
	if got := s.Largest(5, 0); got != nil {
		t.Errorf("no limit lists %+v", got)
	}
	if _, err := s.Select(ctx, Choices{Cap: 0, OtherCap: 0, Other: func(string) bool { return false }}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Backup(ctx, BackupOptions{IgnoreSpace: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.NameFiles(ctx); err != nil {
		t.Fatal(err)
	}
	rep, err := s.Report(PlainAdvice())
	if err != nil {
		t.Fatal(err)
	}
	o := s.Outcome()
	if o.Tokens != 3 || o.Every != 1 || o.None != 1 || o.NoFile != 1 || o.Some != 0 || o.Saved != 2 || o.NotFound != 1 || o.Listed != 1 || o.Script != 1 {
		t.Errorf("outcome %+v", o)
	}
	head, details, ok := strings.Cut(rep, "DETAILS")
	if !ok || !strings.Contains(head, "WHAT YOU CAN DO") || !strings.Contains(details, "ASSETS") {
		t.Fatalf("report:\n%s", rep)
	}
	for _, want := range []string{
		"Not found anywhere on the IPFS network: 1 file.",
		"Ask the people behind the project",
		"Named by something other than a token's image, files or logo",
		"others.csv",
		"can run script when you open them in a browser",
		"IP address",
		"Keep the backup folder",
	} {
		if !strings.Contains(head, want) {
			t.Errorf("advice lacks %q:\n%s", want, head)
		}
	}
	if strings.Contains(head, "-other") || strings.Contains(head, "-max-size") {
		t.Errorf("a flag in the plain advice:\n%s", head)
	}
	if b, _ := os.ReadFile(filepath.Join(s.o.Dir, reportName)); string(b) != rep {
		t.Error("report.txt is not the report returned")
	}
	// The command's own advice has no such section.
	cmd, _ := s.Report(Advice{})
	if strings.Contains(cmd, "WHAT YOU CAN DO") {
		t.Errorf("the command's report has the plain section:\n%s", cmd)
	}
}

// Content over the size a drive's format can hold is left out with that
// reason, below the cap and over it, and counted apart.
func TestContentTooLargeForTheDriveIsLeftOutWithItsReason(t *testing.T) {
	root, _ := cid.Decode(testutil.CidV0)
	small, _ := cid.Decode(testutil.CidV1)
	big := &btarget{Key: canonical(root), Root: root, asked: true, base: true}
	little := &btarget{Key: canonical(small), Root: small, asked: true, base: true}
	checks := map[string]*checkRec{
		big.Key:    {Key: big.Key, Found: true, End: root.String(), Kind: "file", DAGBytes: 5 << 30},
		little.Key: {Key: little.Key, Found: true, End: small.String(), Kind: "file", DAGBytes: 1 << 20},
	}
	p := &bplan{targets: []*btarget{big, little}}
	for _, cap := range []int64{0, 100_000_000} {
		s := selectTargetsMax(p, checks, cap, cap, 4<<30)
		want := selTooBig
		if cap > 0 {
			want = selTooLarge
		}
		if s.state[big.Key] != want || s.state[little.Key] != selBackup {
			t.Errorf("cap %d: %v", cap, s.state)
		}
	}
	sess := &Session{p: p, checks: checks}
	if c := sess.SummarizeFor(0, 4<<30); c.OverDrive != 1 || c.OverDriveBytes != 5<<30 || c.OverLimit != 0 {
		t.Errorf("summary %+v", c)
	}
	if c := sess.SummarizeFor(100_000_000, 4<<30); c.OverDrive != 0 || c.OverLimit != 1 {
		t.Errorf("summary with a cap %+v", c)
	}
	// The row says why, and the outcome counts it as the drive's doing.
	n := &namer{p: &bplan{records: []record{{Fingerprint: fp(1)}}, refs: []bref{{asset: 0, role: roleImage, class: "ipfs", key: big.Key, written: root.String()}}},
		checks: checks, sel: selectTargetsMax(p, checks, 0, 0, 4<<30), dir: t.TempDir()}
	var row indexRow
	n.one(context.Background(), n.p.refs[0], &row, "", savedImage{})
	if !strings.Contains(row.Status, "too large for the format of this drive") {
		t.Errorf("row status %q", row.Status)
	}
	o := runOutcome(n.p, []indexRow{row})
	if o.LeftOut != 1 || o.DriveFull != 1 {
		t.Errorf("outcome %+v", o)
	}
}

// On a drive with a file size limit no download may run past it, whatever
// the cap and whatever the root block said: a root block that understates
// its size is a failure of that one file, not of the whole drive.
func TestDownloadLimitNeverPassesWhatTheDriveCanHold(t *testing.T) {
	root, _ := cid.Decode(testutil.CidV0)
	tg := &btarget{Key: canonical(root), Root: root, asked: true, base: true}
	checks := map[string]*checkRec{tg.Key: {Key: tg.Key, Found: true, End: root.String(), Kind: "file", DAGBytes: 1 << 20}}
	p := &bplan{targets: []*btarget{tg}}
	for _, tc := range []struct{ cap, want int64 }{{0, 4 << 30}, {100_000_000, 100_000_000}, {8 << 30, 4 << 30}} {
		s := selectTargetsMax(p, checks, tc.cap, tc.cap, 4<<30)
		if got := s.limitOf[tg.Key]; got != tc.want {
			t.Errorf("cap %d: limit %d, want %d", tc.cap, got, tc.want)
		}
	}
	if got := selectTargetsMax(p, checks, 0, 0, 0).limitOf[tg.Key]; got != 0 {
		t.Errorf("no drive limit: %d", got)
	}
}

// A reference to the content already saved as the token's image is saved
// for that token: it does not make the token a partly saved one.
func TestSameContentAsTheImageCountsAsSavedForItsToken(t *testing.T) {
	p := &bplan{
		records: []record{{Fingerprint: fp(1)}, {Fingerprint: fp(2)}},
		refs: []bref{
			{asset: 0, role: roleImage, class: "ipfs", key: "a"},
			{asset: 0, role: roleLogo, class: "ipfs", key: "a"},
			{asset: 1, role: roleImage, class: "ipfs", key: "b"},
			{asset: 1, role: roleLogo, class: "ipfs", key: "b"},
		},
	}
	rows := []indexRow{{Status: stSaved}, {Status: stSameAsImage}, {Status: "not found"}, {Status: "not found"}}
	o := runOutcome(p, rows)
	if o.Every != 1 || o.Some != 0 || o.None != 1 || o.Same != 1 {
		t.Errorf("outcome %+v", o)
	}
}

// Content an earlier run stopped on because it was larger than its first
// block said is left out under the same limit, says so truthfully, is not
// counted as a transfer to try again, and is taken again once the limit is
// lifted.
func TestContentLargerThanItsFirstBlockSaysIsToldSo(t *testing.T) {
	root, _ := cid.Decode(testutil.CidV0)
	tg := &btarget{Key: canonical(root), Root: root, asked: true, base: true}
	checks := map[string]*checkRec{tg.Key: {Key: tg.Key, Found: true, End: root.String(), Kind: "file", DAGBytes: 1 << 20}}
	p := &bplan{targets: []*btarget{tg}, records: []record{{Fingerprint: fp(1)}},
		refs: []bref{{asset: 0, role: roleImage, class: "ipfs", key: tg.Key, written: root.String()}}}
	m, err := manifest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.Add(&manifest.Pin{CID: root.String(), Backup: &manifest.Backup{Status: manifest.BackupFailed,
		Attempts: []manifest.Attempt{{Source: "gateway", Error: "more data than this CID should need (over 1048576 bytes)"}}}})
	s := &Session{p: p, checks: checks, m: m}
	sum := s.SummarizeFor(100_000_000, 0)
	if sum.OverLimit != 1 || sum.OverLimitBytes <= 100_000_000 {
		t.Errorf("summary %+v", sum)
	}
	sel := selectTargetsMax(p, checks, 100_000_000, 100_000_000, 0)
	s.leaveOutBigger(sel, 100_000_000, 100_000_000, 0)
	if sel.state[tg.Key] != selTooLarge || len(sel.backup) != 0 || len(sel.limitOf) != 0 {
		t.Errorf("under the limit: %+v", sel)
	}
	n := &namer{p: p, checks: checks, sel: sel, m: m, dir: t.TempDir()}
	var row indexRow
	n.one(context.Background(), p.refs[0], &row, "", savedImage{})
	if !strings.HasPrefix(row.Status, stBigger) {
		t.Errorf("row status %q", row.Status)
	}
	o := runOutcome(p, []indexRow{row})
	if o.Bigger != 1 || o.NotYet+o.Failed+o.NotAnswered != 0 {
		t.Errorf("outcome %+v", o)
	}
	sel = selectTargetsMax(p, checks, 0, 0, 0)
	s.leaveOutBigger(sel, 0, 0, 0)
	if sel.state[tg.Key] != selBackup || len(sel.backup) != 1 {
		t.Errorf("without a limit: %+v", sel)
	}
}

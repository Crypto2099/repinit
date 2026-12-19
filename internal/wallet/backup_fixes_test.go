package wallet

import (
	"bytes"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs"
	"github.com/ipfs/go-cid"
	format "github.com/ipfs/go-ipld-format"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/testutil"
)

func runBk(t *testing.T, dir string, args ...string) (string, int) {
	t.Helper()
	var out, errb bytes.Buffer
	code := realMain(append([]string{"backup", "-dir", dir}, args...), strings.NewReader(""), &out, &errb)
	return out.String() + errb.String(), code
}

func noPace(t *testing.T) {
	zero := time.Duration(0)
	testPace = &zero
	t.Cleanup(func() { testPace = nil })
}

func pngBytes(seed int64, size int) []byte {
	return withHeader([]byte("\x89PNG\r\n\x1a\n"), seed, size)
}

// Two references of one asset that would share a name, with different
// content, get two files; a third asset whose image is the second content
// gets that content, not the first's.
func TestNamesNeverShareContent(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	pngX, pngY := pngBytes(11, 500), pngBytes(12, 500)
	x := testutil.ImportFile(t, dag, pngX, testutil.KuboDefault)
	y := testutil.ImportFile(t, dag, pngY, testutil.KuboDefault)
	recs := []record{
		{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p0", AssetName: "01", References: []refRecord{
			ipfsRef("image", x, "", "image/png"),
			ipfsRef("asset.ipfs", y, "", "image/png"),
		}},
		{Fingerprint: fp(2), FingerprintMatches: true, PolicyID: "p1", AssetName: "02", References: []refRecord{
			ipfsRef("image", y, "", "image/png"),
		}},
	}
	gw, rt, _ := testutil.NewFakeIPFS(t, dag, nil)
	dir := filepath.Join(t.TempDir(), "work")
	out, code := runBk(t, dir, "-in", writeScan(t, recs), "-gateways", gw, "-router", rt)
	if code != 0 {
		t.Fatal(out)
	}
	media := filepath.Join(dir, mediaDirName)
	for name, want := range map[string][]byte{
		fp(1) + "_image.png":   pngX,
		fp(1) + "_image_2.png": pngY,
		fp(2) + "_image.png":   pngY,
	} {
		got, err := os.ReadFile(filepath.Join(media, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: wrong content (err %v)", name, err)
		}
	}
	rows := readCSV(t, filepath.Join(dir, indexName))
	if r := findRow(t, rows, fp(1), "asset.ipfs"); r["file"] != mediaDirName+"/"+fp(1)+"_image_2.png" || !strings.Contains(r["note"], "saved as") {
		t.Errorf("second name not recorded: %v", r)
	}
}

// A named file an earlier run wrote with other content is replaced, and
// one with the right content is kept as it is.
func TestEarlierFilesAreKeptOnlyWhenTheyMatch(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	pngX, pngY := pngBytes(13, 500), pngBytes(14, 500)
	x := testutil.ImportFile(t, dag, pngX, testutil.KuboDefault)
	y := testutil.ImportFile(t, dag, pngY, testutil.KuboDefault)
	gw, rt, _ := testutil.NewFakeIPFS(t, dag, nil)
	dir := filepath.Join(t.TempDir(), "work")
	scan := func(c, d cid.Cid) string {
		return writeScan(t, []record{
			{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", References: []refRecord{ipfsRef("image", c, "", "image/png")}},
			{Fingerprint: fp(2), FingerprintMatches: true, PolicyID: "p", AssetName: "02", References: []refRecord{ipfsRef("image", d, "", "image/png")}},
		})
	}
	if out, code := runBk(t, dir, "-in", scan(x, x), "-gateways", gw, "-router", rt); code != 0 {
		t.Fatal(out)
	}
	keep := filepath.Join(dir, mediaDirName, fp(1)+"_image.png")
	before, _ := os.Stat(keep)
	// The second asset's image changed (its metadata was updated).
	if out, code := runBk(t, dir, "-in", scan(x, y), "-gateways", gw, "-router", rt); code != 0 {
		t.Fatal(out)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, mediaDirName, fp(2)+"_image.png")); !bytes.Equal(got, pngY) {
		t.Error("a file left from the earlier run was kept with the old content")
	}
	if got, _ := os.ReadFile(keep); !bytes.Equal(got, pngX) {
		t.Error("the first asset's file lost its content")
	}
	if after, _ := os.Stat(keep); !os.SameFile(before, after) {
		t.Error("a file with the right content was written again")
	}
}

// One gateway refuses for coming too soon while the other has nothing:
// the target is not answered, and the next run asks again.
func TestARefusalIsNotRecordedAsNotFound(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	c := testutil.ImportFile(t, dag, pngBytes(21, 500), testutil.KuboDefault)
	nf := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { http.Error(rw, "nope", 404) }))
	t.Cleanup(nf.Close)
	var refuse atomic.Bool
	refuse.Store(true)
	lim := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if refuse.Load() {
			rw.Header().Set("Retry-After", "3600")
			rw.WriteHeader(http.StatusTooManyRequests)
			return
		}
		data, err := dag.Get(cid.MustParse(strings.TrimPrefix(r.URL.Path, "/ipfs/")))
		if err != nil {
			http.Error(rw, "nf", 404)
			return
		}
		rw.Header().Set("Content-Type", "application/vnd.ipld.raw")
		rw.Write(data)
	}))
	t.Cleanup(lim.Close)
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", References: []refRecord{ipfsRef("image", c, "", "image/png")}}})
	dir := filepath.Join(t.TempDir(), "work")
	args := []string{"-gateways", lim.URL + "," + nf.URL, "-router", "none", "-check-only"}
	if out, code := runBk(t, dir, append([]string{"-in", in}, args...)...); code != 0 {
		t.Fatal(out)
	}
	recs, _ := readChecks(filepath.Join(dir, checkName))
	if r := recs[canonical(c)]; r == nil || r.Found || !r.Limited {
		t.Fatalf("record %+v, want not answered", r)
	}
	refuse.Store(false)
	if out, code := runBk(t, dir, args...); code != 0 {
		t.Fatal(out)
	}
	recs, _ = readChecks(filepath.Join(dir, checkName))
	if r := recs[canonical(c)]; r == nil || !r.Found {
		t.Fatalf("the next run did not ask again: %+v", r)
	}
}

// Records written before refusals counted as not answered are read as not
// answered when any source refused the missing block.
func TestOldRecordsWithARefusalAreAskedAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), checkName)
	line := `{"key":"k","root":"r","found":false,"missing":"b","attempts":[{"gateway":"a","block":"b","error":"404"},{"gateway":"c","block":"b","error":"429","limited":true}],"ms":1}` + "\n"
	// A line cut off by a hard stop, then the next run's record.
	cut := `{"key":"k2","root":"r","fou`
	if err := os.WriteFile(path, []byte(line+cut), 0o600); err != nil {
		t.Fatal(err)
	}
	recs, err := readChecks(path)
	if err != nil || recs["k"] == nil || !recs["k"].Limited {
		t.Fatalf("%+v %v", recs["k"], err)
	}
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err := endLine(path, f); err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"key":"k3","root":"r","found":true,"ms":1}` + "\n")
	f.Close()
	if recs, _ = readChecks(path); recs["k3"] == nil {
		t.Fatal("the record after a cut-off line was lost")
	}
}

// A block that cannot be kept on disk stops the check; nothing is recorded
// about the target, so the next run asks again.
func TestADiskErrorStopsTheCheck(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	c := testutil.ImportFile(t, dag, pngBytes(31, 500), testutil.KuboDefault)
	gw, rt, _ := testutil.NewFakeIPFS(t, dag, nil)
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", References: []refRecord{ipfsRef("image", c, "", "image/png")}}})
	dir := filepath.Join(t.TempDir(), "work")
	os.MkdirAll(filepath.Join(dir, blocksDirName), 0o755)
	// A directory where the block's file belongs: the write cannot put the
	// block there on any system, whatever it does with permissions.
	if err := os.Mkdir(blockPath(filepath.Join(dir, blocksDirName), c), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := runBk(t, dir, "-in", in, "-gateways", gw, "-router", rt, "-check-only")
	if code == 0 || !strings.Contains(out, "could not keep block") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	recs, _ := readChecks(filepath.Join(dir, checkName))
	if r := recs[canonical(c)]; r != nil {
		t.Fatalf("a disk error was recorded as a finding: %+v", r)
	}
}

// A -check-only run lists what it would back up as not backed up yet, not
// as failed.
func TestCheckOnlyDoesNotSayBackupFailed(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	c := testutil.ImportFile(t, dag, pngBytes(41, 500), testutil.KuboDefault)
	gw, rt, _ := testutil.NewFakeIPFS(t, dag, nil)
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", References: []refRecord{ipfsRef("image", c, "", "image/png")}}})
	dir := filepath.Join(t.TempDir(), "work")
	if out, code := runBk(t, dir, "-in", in, "-gateways", gw, "-router", rt, "-check-only"); code != 0 {
		t.Fatal(out)
	}
	rep, _ := os.ReadFile(filepath.Join(dir, reportName))
	if bytes.Contains(rep, []byte("BACKUP FAILED")) || !bytes.Contains(rep, []byte("NOT BACKED UP YET (1)")) {
		t.Errorf("report:\n%s", rep)
	}
}

// A files entry with the image's content says so only when the image was
// saved; otherwise it is a failed backup in its own right.
func TestSameAsImageOnlyWhenTheImageWasSaved(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	x := testutil.ImportFile(t, dag, pngBytes(51, 700_000), testutil.KuboDefault)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("format") == "raw" {
			data, err := dag.Get(cid.MustParse(strings.TrimPrefix(r.URL.Path, "/ipfs/")))
			if err != nil {
				http.Error(rw, "nf", 404)
				return
			}
			rw.Header().Set("Content-Type", "application/vnd.ipld.raw")
			rw.Write(data)
			return
		}
		http.Error(rw, "timed out searching", 404) // every CAR request fails
	}))
	t.Cleanup(srv.Close)
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", References: []refRecord{
		ipfsRef("files[0].src", x, "", "image/png"),
		ipfsRef("image", x, "", "image/png"),
	}}})
	dir := filepath.Join(t.TempDir(), "work")
	if out, code := runBk(t, dir, "-in", in, "-gateways", srv.URL, "-router", "none"); code != 0 {
		t.Fatal(out)
	}
	rows := readCSV(t, filepath.Join(dir, indexName))
	if r := findRow(t, rows, fp(1), "files[0].src"); r["status"] != stBackupFail {
		t.Errorf("files[0]: %q", r["status"])
	}
	rep, _ := os.ReadFile(filepath.Join(dir, reportName))
	if !bytes.Contains(rep, []byte("BACKUP FAILED (2)")) {
		t.Errorf("report:\n%s", rep)
	}
}

// A data: URI shaped like a zip whose header runs past its end does not
// stop the run.
func TestAMalformedZipDataURIIsNamed(t *testing.T) {
	noPace(t)
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", References: []refRecord{
		{Field: "image", Class: "data", Value: "data:application/zip;base64,UEsDBAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAIAP//bWltZXR5cGU="},
	}}})
	dir := filepath.Join(t.TempDir(), "work")
	if out, code := runBk(t, dir, "-in", in, "-gateways", "http://127.0.0.1:1", "-router", "none"); code != 0 {
		t.Fatal(out)
	}
	if _, err := os.Stat(filepath.Join(dir, mediaDirName, fp(1)+"_image.zip")); err != nil {
		t.Fatal(err)
	}
}

// A root block whose links declare sizes past 2^64 is over any cap, and
// with no cap its size is the largest int64, never negative.
func TestDeclaredSizesThatOverflowAreOverTheCap(t *testing.T) {
	fsn := unixfs.NewFSNode(unixfs.TFile)
	fsn.AddBlockSize(10)
	data, _ := fsn.GetBytes()
	pn := merkledag.NodeWithData(data)
	leaf := merkledag.NewRawNode([]byte("0123456789"))
	for range 5 {
		if err := pn.AddRawLink("", &format.Link{Cid: leaf.Cid(), Size: 1 << 62}); err != nil {
			t.Fatal(err)
		}
	}
	root := pn.Cid()
	kind, _, dagBytes, _ := carfile.Describe(root, pn.RawData())
	tgt := &btarget{Key: canonical(root), Root: root, asked: true}
	p := &bplan{targets: []*btarget{tgt}}
	checks := map[string]*checkRec{tgt.Key: {Key: tgt.Key, Found: true, End: root.String(), Kind: kind, DAGBytes: dagBytes}}
	if s := selectTargets(p, checks, 100_000_000, 100_000_000); s.state[tgt.Key] != selTooLarge {
		t.Errorf("with a cap: %q", s.state[tgt.Key])
	}
	s := selectTargets(p, checks, 0, 0)
	if len(s.backup) != 1 || s.backup[0].Size != math.MaxInt64 {
		t.Errorf("without a cap: %+v", s.backup)
	}
}

// With -kubo the check asks the node for blocks too, after the gateways.
func TestTheCheckAsksTheNode(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	c := testutil.ImportFile(t, dag, pngBytes(61, 500), testutil.KuboDefault)
	node := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v0/block/get" {
			http.Error(rw, "not here", 404)
			return
		}
		data, err := dag.Get(cid.MustParse(r.URL.Query().Get("arg")))
		if err != nil {
			http.Error(rw, "nf", 500)
			return
		}
		rw.Write(data)
	}))
	t.Cleanup(node.Close)
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", References: []refRecord{ipfsRef("image", c, "", "image/png")}}})
	dir := filepath.Join(t.TempDir(), "work")
	if out, code := runBk(t, dir, "-in", in, "-gateways", "", "-kubo", node.URL, "-router", "none", "-check-only"); code != 0 {
		t.Fatal(out)
	}
	recs, _ := readChecks(filepath.Join(dir, checkName))
	if r := recs[canonical(c)]; r == nil || !r.Found || r.Gateway != "your IPFS node" {
		t.Fatalf("record %+v", r)
	}
}

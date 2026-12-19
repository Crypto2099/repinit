package wallet

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/testutil"
)

// A row that points at the image's file has no type of its own, so it is
// not counted as a file of unknown type; a file with no signature is.
func TestSameAsImageIsNotCountedAsUnknownType(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	img := testutil.ImportFile(t, dag, pngBytes(70, 500), testutil.KuboDefault)
	gw, rt, _ := testutil.NewFakeIPFS(t, dag, nil)
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", References: []refRecord{
		ipfsRef("image", img, "", "image/png"),
		ipfsRef("files[0].src", img, "", "image/png"),
	}}})
	dir := filepath.Join(t.TempDir(), "work")
	if out, code := runBk(t, dir, "-in", in, "-gateways", gw, "-router", rt); code != 0 {
		t.Fatal(out)
	}
	rows := readCSV(t, filepath.Join(dir, indexName))
	if r := findRow(t, rows, fp(1), "files[0].src"); r["status"] != stSameAsImage {
		t.Fatalf("row %v", r)
	}
	rep, _ := os.ReadFile(filepath.Join(dir, reportName))
	if bytes.Contains(rep, []byte(".bin")) {
		t.Errorf("a .bin count with no .bin file:\n%s", rep)
	}

	dag2 := testutil.NewMemDAG()
	bare := testutil.ImportFile(t, dag2, testutil.RandomBytes(71, 500), testutil.KuboDefault)
	gw2, rt2, _ := testutil.NewFakeIPFS(t, dag2, nil)
	in2 := writeScan(t, []record{{Fingerprint: fp(2), FingerprintMatches: true, PolicyID: "p", AssetName: "02", References: []refRecord{ipfsRef("image", bare, "", "")}}})
	dir2 := filepath.Join(t.TempDir(), "work")
	if out, code := runBk(t, dir2, "-in", in2, "-gateways", gw2, "-router", rt2); code != 0 {
		t.Fatal(out)
	}
	rep2, _ := os.ReadFile(filepath.Join(dir2, reportName))
	if !bytes.Contains(rep2, []byte("type not known (.bin)")) {
		t.Errorf("the file with no signature is not counted:\n%s", rep2)
	}
}

func TestFailureClass(t *testing.T) {
	local := (localSource{}).Name()
	at := func(src, e string) manifest.Attempt { return manifest.Attempt{Source: src, Error: e} }
	adv := Advice{OverSize: "too big"}
	for _, tc := range []struct {
		name string
		at   []manifest.Attempt
		want string
	}{
		{"a cut-off then a refusal", []manifest.Attempt{
			at(local, "the check did not keep every block"),
			at("gateway a", "the gateway cut the transfer off after 3 blocks: unexpected EOF"),
			at("gateway b", "the gateway is limiting how many requests it accepts (HTTP 429)")}, "the gateway cut the transfer off partway"},
		{"every source refused", []manifest.Attempt{
			at("gateway a", "the gateway is limiting how many requests it accepts (HTTP 429)"),
			at("gateway b", "the gateway is limiting how many requests it accepts (HTTP 429)")}, "the gateway refused for coming too soon"},
		{"a stall, then not found", []manifest.Attempt{
			at("gateway a", "the gateway could not find it (HTTP 404)"),
			at("gateway b", "transfer stalled for 1m0s")}, "the transfer stalled or got no answer"},
		{"a refusal then not found", []manifest.Attempt{
			at("gateway a", "the gateway is limiting how many requests it accepts (HTTP 429)"),
			at("gateway b", "the gateway could not find it (HTTP 404)")}, "the gateway could not find it this time"},
		{"a cut-off, then a not-found", []manifest.Attempt{
			at("gateway a", "the gateway cut the transfer off after 3 blocks: unexpected EOF"),
			at("gateway b", "the gateway could not find it (HTTP 404)")}, "the gateway cut the transfer off partway"},
		{"a not-found, then a cut-off", []manifest.Attempt{
			at("gateway a", "the gateway could not find it (HTTP 404)"),
			at("gateway b", "the gateway cut the transfer off after 3 blocks: unexpected EOF")}, "the gateway cut the transfer off partway"},
		{"the check's blocks and every gateway refusing", []manifest.Attempt{
			at(local, "the check did not keep every block"),
			at("gateway a", "the gateway is limiting how many requests it accepts (HTTP 429)"),
			at("gateway b", "the gateway is limiting how many requests it accepts (HTTP 429)")}, "the gateway refused for coming too soon"},
		{"a clean end before the DAG was complete", []manifest.Attempt{
			at("gateway a", "the source's answer held no more of this file; 3 blocks of this file are kept, and block QmX did not come in 2 requests")}, "the gateway cut the transfer off partway"},
		{"a server error with blocks kept", []manifest.Attempt{
			at("gateway a", "the gateway had an internal error (HTTP 502); 1 block of this file is kept, and block QmX did not come in 1 request")}, "the gateway had a server error or could not be reached"},
		{"a gateway timeout is not found", []manifest.Attempt{
			at("gateway a", "the gateway could not find it on the IPFS network in time (HTTP 504)")}, "the gateway could not find it this time"},
		{"the check's blocks only", []manifest.Attempt{at(local, "the check did not keep every block")}, "other: "},
	} {
		got := failureClass(tc.at, adv)
		if !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	// The error the gateway package returns for a broken stream is the
	// class's own words.
	e := fmt.Errorf("%w after 3 blocks: %w", gateway.ErrCutOff, io.ErrUnexpectedEOF)
	if c, _ := attemptClass(e.Error(), adv); c != "the gateway cut the transfer off partway" {
		t.Errorf("%q", c)
	}
}

// carGateway serves raw blocks, and answers CAR requests with car.
func carGateway(t *testing.T, dag *testutil.MemDAG, car func(rw http.ResponseWriter, r *http.Request, id cid.Cid)) string {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		id := cid.MustParse(strings.TrimPrefix(r.URL.Path, "/ipfs/"))
		if r.URL.Query().Get("format") == "raw" {
			data, err := dag.Get(id)
			if err != nil {
				http.Error(rw, "nf", 404)
				return
			}
			rw.Write(data)
			return
		}
		car(rw, r, id)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func cutCAR(t *testing.T, dag *testutil.MemDAG) func(http.ResponseWriter, *http.Request, cid.Cid) {
	return func(rw http.ResponseWriter, r *http.Request, id cid.Cid) {
		car := testutil.CAR(t, dag, id)
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		rw.Header().Set("Content-Length", fmt.Sprint(len(car)))
		rw.Write(car[:len(car)/3])
		if h, ok := rw.(http.Hijacker); ok {
			conn, _, _ := h.Hijack()
			conn.Close()
		}
	}
}

// The report and index.csv give a failed backup the same, most telling,
// reason: the gateway that cut the transfer off, not the one that refused.
func TestIndexAndReportNameTheSameReason(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	c := testutil.ImportFile(t, dag, testutil.RandomBytes(90, 20*(256<<10)), testutil.KuboDefault)
	a := carGateway(t, dag, cutCAR(t, dag))
	b := carGateway(t, dag, func(rw http.ResponseWriter, r *http.Request, id cid.Cid) { http.Error(rw, "slow down", 429) })
	dir := filepath.Join(t.TempDir(), "work")
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", References: []refRecord{ipfsRef("image", c, "", "")}}})
	runBk(t, dir, "-in", in, "-gateways", a+","+b, "-router", "none", "-max-size", "1GB")
	rep, _ := os.ReadFile(filepath.Join(dir, reportName))
	if !bytes.Contains(rep, []byte("the gateway cut the transfer off partway")) {
		t.Errorf("report:\n%s", rep)
	}
	row := findRow(t, readCSV(t, filepath.Join(dir, indexName)), fp(1), "image")
	if row["status"] != stBackupFail || !strings.Contains(row["note"], "cut the transfer off") {
		t.Errorf("row %v", row)
	}
}

// What the resuming stage writes for a stream that ends cleanly before the
// DAG is complete, and for a server error, lands in the report's own
// classes, not in "other" with a block count.
func TestReportClassesForWhatTheStageWrites(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	c := testutil.ImportFile(t, dag, testutil.RandomBytes(91, 20*(256<<10)), testutil.KuboDefault)
	var links []cid.Cid
	{
		root, _ := dag.Get(c)
		ls, _ := carfile.Links(c, root)
		links = ls
	}
	for _, tc := range []struct {
		name string
		car  func(http.ResponseWriter, *http.Request, cid.Cid)
		want string
	}{
		{"clean end", func(rw http.ResponseWriter, r *http.Request, id cid.Cid) {
			rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
			if id.Equals(c) {
				rw.Write(testutil.CARWith(t, dag, []cid.Cid{id}, c, links[0], links[1]))
				return
			}
			rw.Write(testutil.CARWith(t, dag, []cid.Cid{id}))
		}, "the gateway cut the transfer off partway"},
		{"server error", func(rw http.ResponseWriter, r *http.Request, id cid.Cid) { http.Error(rw, "boom", 502) },
			"the gateway had a server error or could not be reached"},
	} {
		gw := carGateway(t, dag, tc.car)
		dir := filepath.Join(t.TempDir(), "work")
		in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", References: []refRecord{ipfsRef("image", c, "", "")}}})
		runBk(t, dir, "-in", in, "-gateways", gw, "-router", "none", "-max-size", "1GB")
		rep, _ := os.ReadFile(filepath.Join(dir, reportName))
		if !bytes.Contains(rep, []byte(tc.want)) || bytes.Contains(rep, []byte("other:")) {
			t.Errorf("%s: report:\n%s", tc.name, rep)
		}
	}
}

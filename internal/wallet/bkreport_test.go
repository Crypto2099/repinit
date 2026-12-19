package wallet

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

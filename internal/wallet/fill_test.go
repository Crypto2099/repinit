package wallet

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/testutil"
)

func mustGet(t *testing.T, dag *testutil.MemDAG, c cid.Cid) []byte {
	b, err := dag.Get(c)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// What the check kept is copied into a store without a request, and an
// error says when the DAG is not all there.
func TestLocalSourceFill(t *testing.T) {
	dag := testutil.NewMemDAG()
	c := testutil.ImportFile(t, dag, testutil.RandomBytes(1, 1_000_000), testutil.KuboDefault)
	blocks := t.TempDir()
	if err := writeBlock(blocks, c, mustGet(t, dag, c)); err != nil {
		t.Fatal(err)
	}
	l := localSource{dir: blocks}
	st, err := carfile.NewSpool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := l.Fill(context.Background(), c, st); !errors.Is(err, errNotAllKept) || st.Len() != 1 {
		t.Fatalf("the root alone: %v, %d blocks", err, st.Len())
	}
	// Every block kept: nothing missing.
	links, _ := carfile.Links(c, mustGet(t, dag, c))
	for _, lk := range links {
		if err := writeBlock(blocks, lk, mustGet(t, dag, lk)); err != nil {
			t.Fatal(err)
		}
	}
	st2, _ := carfile.NewSpool(t.TempDir())
	defer st2.Close()
	if err := l.Fill(context.Background(), c, st2); err != nil || st2.Len() != len(links)+1 {
		t.Fatalf("whole: %v, %d blocks", err, st2.Len())
	}
	// A block that does not verify is not copied.
	if err := os.WriteFile(blockPath(blocks, links[0]), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	st3, _ := carfile.NewSpool(t.TempDir())
	defer st3.Close()
	if err := l.Fill(context.Background(), c, st3); !errors.Is(err, errNotAllKept) || st3.Len() != len(links) {
		t.Fatalf("corrupt: %v, %d blocks", err, st3.Len())
	}
}

// The check keeps only the root block of a 20-leaf file; the backup then
// makes one CAR request for it, not one per leaf.
func TestAKeptRootCostsOneCARRequest(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	c := testutil.ImportFile(t, dag, testutil.RandomBytes(7, 20*(256<<10)), testutil.KuboDefault)
	if links, _ := carfile.Links(c, mustGet(t, dag, c)); len(links) != 20 {
		t.Fatalf("%d leaves", len(links))
	}
	gw, rt, f := testutil.NewFakeIPFS(t, dag, nil)
	dir := filepath.Join(t.TempDir(), "work")
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", References: []refRecord{ipfsRef("image", c, "", "")}}})
	if out, code := runBk(t, dir, "-in", in, "-gateways", gw, "-router", rt, "-max-size", "1GB"); code != 0 {
		t.Fatal(out)
	}
	if _, car := f.Count(); car != 1 {
		t.Errorf("%d CAR requests, want 1", car)
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(manifest.CARPath(c.String())))); err != nil {
		t.Error(err)
	}
}

// With the stage resuming, a gateway that cuts its first answer short is
// asked again for what is left, and the file is finished and verified.
func TestACutGatewayFinishesTheFile(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	c := testutil.ImportFile(t, dag, testutil.RandomBytes(8, 20*(256<<10)), testutil.KuboDefault)
	var cars atomic.Int64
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
		n := cars.Add(1)
		car := testutil.CAR(t, dag, id)
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		if n == 1 {
			// Cut off after about a third of the answer.
			rw.Header().Set("Content-Length", fmt.Sprint(len(car)))
			rw.Write(car[:len(car)/3])
			if h, ok := rw.(http.Hijacker); ok {
				conn, _, _ := h.Hijack()
				conn.Close()
			}
			return
		}
		rw.Write(car)
	}))
	t.Cleanup(srv.Close)
	dir := filepath.Join(t.TempDir(), "work")
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", References: []refRecord{ipfsRef("image", c, "", "")}}})
	if out, code := runBk(t, dir, "-in", in, "-gateways", srv.URL, "-router", "none", "-max-size", "1GB"); code != 0 {
		t.Fatal(out)
	}
	if n := cars.Load(); n < 2 {
		t.Errorf("%d CAR requests", n)
	}
	if _, err := carfile.VerifyFile(filepath.Join(dir, filepath.FromSlash(manifest.CARPath(c.String()))), c); err != nil {
		t.Error(err)
	}
}

// Blocks the check kept count when a gateway's answer is cut short: with
// the root and ten leaves already held, the resumed requests start at the
// eleventh leaf, not at the third.
func TestKeptBlocksShortenTheRequestsAfterACut(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	c := testutil.ImportFile(t, dag, testutil.RandomBytes(9, 20*(256<<10)), testutil.KuboDefault)
	links, _ := carfile.Links(c, mustGet(t, dag, c))
	dir := filepath.Join(t.TempDir(), "work")
	kept := filepath.Join(dir, blocksDirName)
	if err := os.MkdirAll(kept, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, b := range append([]cid.Cid{c}, links[:10]...) {
		if err := writeBlock(kept, b, mustGet(t, dag, b)); err != nil {
			t.Fatal(err)
		}
	}
	var cars atomic.Int64
	gw := carGateway(t, dag, func(rw http.ResponseWriter, r *http.Request, id cid.Cid) {
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		if cars.Add(1) == 1 {
			rw.Write(testutil.CARWith(t, dag, []cid.Cid{id}, c, links[0], links[1]))
			return
		}
		rw.Write(testutil.CAR(t, dag, id))
	})
	in := writeScan(t, []record{{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p", AssetName: "01", References: []refRecord{ipfsRef("image", c, "", "")}}})
	if out, code := runBk(t, dir, "-in", in, "-gateways", gw, "-router", "none", "-max-size", "1GB"); code != 0 {
		t.Fatal(out)
	}
	if n := cars.Load(); n > 11 {
		t.Errorf("%d CAR requests, want at most 11", n)
	}
	if _, err := carfile.VerifyFile(filepath.Join(dir, filepath.FromSlash(manifest.CARPath(c.String()))), c); err != nil {
		t.Error(err)
	}
}

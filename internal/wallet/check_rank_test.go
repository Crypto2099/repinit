package wallet

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/testutil"
)

// blockGateway serves raw blocks of dag with the status given while it is
// not 200, and counts every request.
type blockGateway struct {
	URL    string
	status atomic.Int64
	n      atomic.Int64
}

func newBlockGateway(t *testing.T, dag *testutil.MemDAG, status int) *blockGateway {
	g := &blockGateway{}
	g.status.Store(int64(status))
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		g.n.Add(1)
		if st := int(g.status.Load()); st != 200 {
			if st == 429 {
				rw.Header().Set("Retry-After", "3600")
			}
			http.Error(rw, "no", st)
			return
		}
		data, err := dag.Get(cid.MustParse(strings.TrimPrefix(r.URL.Path, "/ipfs/")))
		if err != nil {
			http.Error(rw, "not found", 404)
			return
		}
		rw.Header().Set("Content-Type", "application/vnd.ipld.raw")
		rw.Write(data)
	}))
	t.Cleanup(srv.Close)
	g.URL = srv.URL
	return g
}

// routerFor answers that Pinata announces the CIDs in announced, and
// nobody announces any other.
func routerFor(t *testing.T, announced map[string]bool) string {
	rt := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		c, _ := cid.Decode(strings.TrimPrefix(r.URL.Path, "/routing/v1/providers/"))
		if c.Defined() && announced[cid.NewCidV1(c.Type(), c.Hash()).String()] {
			rw.Write([]byte(`{"Providers":[{"Schema":"peer","ID":"12D3KooWp","Addrs":["/dnsaddr/bitswap.pinata.cloud"]}]}`))
			return
		}
		http.Error(rw, "", 404)
	}))
	t.Cleanup(rt.Close)
	return rt.URL
}

// targetsOf makes a scan with one asset per CID, in order.
func targetsOf(t *testing.T, cs []cid.Cid) string {
	var recs []record
	for i, c := range cs {
		recs = append(recs, record{Fingerprint: fp(i + 1), FingerprintMatches: true, PolicyID: "p", AssetName: fmt.Sprintf("%02x", i), References: []refRecord{ipfsRef("image", c, "", "image/png")}})
	}
	return writeScan(t, recs)
}

// someCIDs makes n files, in dag when have is set and in a DAG nobody
// serves otherwise.
func someCIDs(t *testing.T, dag *testutil.MemDAG, seed int64, n int, have bool) []cid.Cid {
	var out []cid.Cid
	other := testutil.NewMemDAG()
	for i := range n {
		d := dag
		if !have {
			d = other
		}
		out = append(out, testutil.ImportFile(t, d, pngBytes(seed+int64(i), 300+i), testutil.KuboDefault))
	}
	return out
}

func checkRecs(t *testing.T, dir string) map[string]*checkRec {
	recs, err := readChecks(filepath.Join(dir, checkName))
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

// The second gateway refuses everything. Once the first has given a block,
// it is asked about nothing nobody announces, and no target ends not
// answered.
func TestAGatewayThatHasGivenNothingIsNotAskedAboutWhatNobodyAnnounces(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	announced := someCIDs(t, dag, 100, 10, true)
	nobody := someCIDs(t, dag, 200, 30, false)
	ann := map[string]bool{}
	for _, c := range announced {
		ann[cid.NewCidV1(c.Type(), c.Hash()).String()] = true
	}
	g1 := newBlockGateway(t, dag, 200)
	g2 := newBlockGateway(t, dag, 429)
	in := targetsOf(t, append(append([]cid.Cid{}, announced...), nobody...))
	dir := filepath.Join(t.TempDir(), "work")
	if out, code := runBk(t, dir, "-in", in, "-gateways", g1.URL+","+g2.URL, "-router", routerFor(t, ann), "-check-workers", "1", "-check-only"); code != 0 {
		t.Fatal(out)
	}
	if n := g2.n.Load(); n != 0 {
		t.Errorf("the second gateway was asked %d times", n)
	}
	recs := checkRecs(t, dir)
	for _, c := range nobody {
		if r := recs[canonical(c)]; r == nil || r.Found || r.Limited {
			t.Fatalf("%s: %+v", c, r)
		}
	}
	for _, c := range announced {
		if r := recs[canonical(c)]; r == nil || !r.Found || r.Gateway != g1.URL {
			t.Fatalf("%s: %+v", c, r)
		}
	}
}

// The history of an earlier run ranks the gateways: a re-run of leftovers
// asks the gateway that found things first and alone, though the other is
// first in the list and would refuse.
func TestAnEarlierRunsHistoryRanksTheGateways(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	found := someCIDs(t, dag, 300, 5, true)
	dir := filepath.Join(t.TempDir(), "work")
	g1 := newBlockGateway(t, dag, 200)
	if out, code := runBk(t, dir, "-in", targetsOf(t, found), "-gateways", g1.URL, "-router", "none", "-check-only"); code != 0 {
		t.Fatal(out)
	}
	g2 := newBlockGateway(t, dag, 429)
	left := someCIDs(t, dag, 400, 10, false)
	if out, code := runBk(t, dir, "-in", targetsOf(t, left), "-gateways", g2.URL+","+g1.URL, "-router", routerFor(t, nil), "-check-workers", "1", "-check-only"); code != 0 {
		t.Fatal(out)
	}
	if n := g2.n.Load(); n != 0 {
		t.Errorf("the refusing gateway was asked %d times", n)
	}
	recs := checkRecs(t, dir)
	for _, c := range left {
		if r := recs[canonical(c)]; r == nil || r.Found || r.Limited {
			t.Fatalf("%s: %+v", c, r)
		}
	}
}

// The first gateway is down and the second serves: the first is asked
// about one target and no more, and what nobody announces goes to the
// second once it has given a block.
func TestADeadFirstGatewayIsLeftAlone(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	have := someCIDs(t, dag, 500, 1, true)
	nobody := someCIDs(t, dag, 600, 10, false)
	g1 := newBlockGateway(t, dag, 503)
	g2 := newBlockGateway(t, dag, 200)
	ann := map[string]bool{cid.NewCidV1(have[0].Type(), have[0].Hash()).String(): true}
	dir := filepath.Join(t.TempDir(), "work")
	in := targetsOf(t, append(append([]cid.Cid{}, have...), nobody...))
	if out, code := runBk(t, dir, "-in", in, "-gateways", g1.URL+","+g2.URL, "-router", routerFor(t, ann), "-check-workers", "1", "-check-only"); code != 0 {
		t.Fatal(out)
	}
	if n := g1.n.Load(); n != 1 {
		t.Errorf("the dead gateway was asked %d times, want 1", n)
	}
	recs := checkRecs(t, dir)
	if r := recs[canonical(have[0])]; r == nil || !r.Found || r.Gateway != g2.URL {
		t.Fatalf("%+v", r)
	}
	for _, c := range nobody {
		if r := recs[canonical(c)]; r == nil || r.Found || r.Limited {
			t.Fatalf("%s: %+v", c, r)
		}
	}
}

// A gateway that ranks first on an earlier run's history and then fails in
// this run is not asked alone again: the second gateway gets what is left.
func TestAGatewayThatFailsInThisRunIsDemoted(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	earlier := someCIDs(t, dag, 700, 3, true)
	dir := filepath.Join(t.TempDir(), "work")
	g1 := newBlockGateway(t, dag, 200)
	if out, code := runBk(t, dir, "-in", targetsOf(t, earlier), "-gateways", g1.URL, "-router", "none", "-check-only"); code != 0 {
		t.Fatal(out)
	}
	g1.status.Store(503)
	g1.n.Store(0)
	g2 := newBlockGateway(t, dag, 200)
	more := someCIDs(t, dag, 800, 6, true)
	if out, code := runBk(t, dir, "-in", targetsOf(t, more), "-gateways", g1.URL+","+g2.URL, "-router", routerFor(t, nil), "-check-workers", "1", "-check-only"); code != 0 {
		t.Fatal(out)
	}
	if n := g1.n.Load(); n != 1 {
		t.Errorf("the failing gateway was asked %d times, want 1", n)
	}
	recs := checkRecs(t, dir)
	if r := recs[canonical(more[0])]; r == nil || r.Found || !r.Limited {
		t.Errorf("the target the failing gateway was asked about alone: %+v", r)
	}
	for _, c := range more[1:] {
		if r := recs[canonical(c)]; r == nil || !r.Found || r.Gateway != g2.URL {
			t.Errorf("%s: %+v", c, r)
		}
	}
}

// A connection error or a server error is not an answer about the block:
// the target is not answered, and the next run asks again. A 504 and a 404
// are answers.
func TestUnavailableIsNotAnswered(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	c := someCIDs(t, dag, 900, 1, false)[0]
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for name, gw := range map[string]string{
		"server error":     newBlockGateway(t, dag, 500).URL,
		"bad gateway":      newBlockGateway(t, dag, 502).URL,
		"no connection":    closed.URL,
		"gateway timeout":  newBlockGateway(t, dag, 504).URL,
		"not found answer": newBlockGateway(t, dag, 404).URL,
	} {
		dir := filepath.Join(t.TempDir(), "work")
		if out, code := runBk(t, dir, "-in", targetsOf(t, []cid.Cid{c}), "-gateways", gw, "-router", "none", "-check-only"); code != 0 {
			t.Fatal(name, out)
		}
		r := checkRecs(t, dir)[canonical(c)]
		wantLimited := name != "gateway timeout" && name != "not found answer"
		if r == nil || r.Found || r.Limited != wantLimited {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

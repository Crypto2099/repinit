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
	// failFirst answers the first requests with 502, then serves.
	failFirst int64
}

func newBlockGateway(t *testing.T, dag *testutil.MemDAG, status int) *blockGateway {
	g := &blockGateway{}
	g.status.Store(int64(status))
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if g.n.Add(1) <= g.failFirst {
			http.Error(rw, "no", 502)
			return
		}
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

// annSet is the router's answer for the CIDs given.
func annSet(cs ...cid.Cid) map[string]bool {
	m := map[string]bool{}
	for _, c := range cs {
		m[cid.NewCidV1(c.Type(), c.Hash()).String()] = true
	}
	return m
}

func all(cs ...[]cid.Cid) []cid.Cid {
	var out []cid.Cid
	for _, c := range cs {
		out = append(out, c...)
	}
	return out
}

func runCheck(t *testing.T, dir string, targets []cid.Cid, gws []string, ann map[string]bool) {
	t.Helper()
	if out, code := runBk(t, dir, "-in", targetsOf(t, targets), "-gateways", strings.Join(gws, ","), "-router", routerFor(t, ann), "-check-workers", "1", "-check-only"); code != 0 {
		t.Fatal(out)
	}
}

func wantNotFound(t *testing.T, recs map[string]*checkRec, cs []cid.Cid) {
	t.Helper()
	for _, c := range cs {
		if r := recs[canonical(c)]; r == nil || r.Found || r.Limited {
			t.Errorf("%s: %+v", c, r)
		}
	}
}

func wantFoundBy(t *testing.T, recs map[string]*checkRec, cs []cid.Cid, gw string) {
	t.Helper()
	for _, c := range cs {
		if r := recs[canonical(c)]; r == nil || !r.Found || (gw != "" && r.Gateway != gw) {
			t.Errorf("%s: %+v", c, r)
		}
	}
}

// A gateway whose every miss was also missed by the other, ten times, with
// nobody out-finding it, is asked alone about what nobody announces; before
// that the other is asked too.
func TestAGatewayThatFindsNothingTheOtherMissesIsGivenUp(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	announced := someCIDs(t, dag, 100, 3, true)
	nobody := someCIDs(t, dag, 200, 30, false)
	g1 := newBlockGateway(t, dag, 200)
	g2 := newBlockGateway(t, dag, 404)
	dir := filepath.Join(t.TempDir(), "work")
	runCheck(t, dir, all(announced, nobody), []string{g1.URL, g2.URL}, annSet(announced...))
	if n := g2.n.Load(); n != minBothMissed {
		t.Errorf("the second gateway was asked %d times, want %d", n, minBothMissed)
	}
	recs := checkRecs(t, dir)
	wantNotFound(t, recs, nobody)
	wantFoundBy(t, recs, announced, g1.URL)
}

// The same, from an earlier run's records: the gateway that refuses is
// first in the list and is not asked.
func TestAnEarlierRunsHistoryGivesAGatewayUp(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	found := someCIDs(t, dag, 300, 3, true)
	earlier := someCIDs(t, dag, 350, 12, false)
	dir := filepath.Join(t.TempDir(), "work")
	g1 := newBlockGateway(t, dag, 200)
	g2 := newBlockGateway(t, dag, 404)
	runCheck(t, dir, all(found, earlier), []string{g1.URL, g2.URL}, nil)
	g2.status.Store(429)
	g2.n.Store(0)
	left := someCIDs(t, dag, 400, 10, false)
	runCheck(t, dir, left, []string{g2.URL, g1.URL}, nil)
	if n := g2.n.Load(); n != 0 {
		t.Errorf("the refusing gateway was asked %d times", n)
	}
	wantNotFound(t, checkRecs(t, dir), left)
}

// In a fresh folder the first target that only the second gateway finds
// must not make it the only gateway asked: what only the first has is
// found.
func TestOneEarlyMissDoesNotMakeTheOtherGatewayTheOnlyOne(t *testing.T) {
	noPace(t)
	dagA, dagB := testutil.NewMemDAG(), testutil.NewMemDAG()
	onlyB := someCIDs(t, dagB, 500, 1, true)
	onlyA := someCIDs(t, dagA, 600, 5, true)
	g1 := newBlockGateway(t, dagA, 200)
	g2 := newBlockGateway(t, dagB, 200)
	dir := filepath.Join(t.TempDir(), "work")
	runCheck(t, dir, all(onlyB, onlyA), []string{g1.URL, g2.URL}, annSet(onlyB...))
	recs := checkRecs(t, dir)
	wantFoundBy(t, recs, onlyB, g2.URL)
	wantFoundBy(t, recs, onlyA, g1.URL)
}

// One failure of the leader must not leave the files only it holds as not
// found: it stays in the list, last, and is asked once the others miss.
func TestOneFailureOfTheLeaderLeavesItsFilesFound(t *testing.T) {
	noPace(t)
	dagA, dagB := testutil.NewMemDAG(), testutil.NewMemDAG()
	earlier := someCIDs(t, dagA, 700, 3, true)
	dir := filepath.Join(t.TempDir(), "work")
	g1 := newBlockGateway(t, dagA, 200)
	runCheck(t, dir, earlier, []string{g1.URL}, nil)
	g1.n.Store(0)
	g1.failFirst = 1
	onlyB := someCIDs(t, dagB, 710, 2, true)
	onlyA := someCIDs(t, dagA, 720, 5, true)
	g2 := newBlockGateway(t, dagB, 200)
	runCheck(t, dir, all(onlyB, onlyA), []string{g1.URL, g2.URL}, annSet(onlyB...))
	recs := checkRecs(t, dir)
	wantFoundBy(t, recs, onlyB, g2.URL)
	wantFoundBy(t, recs, onlyA, g1.URL)
}

// A gateway that is down is asked after the others for every target, so a
// target the others miss is not answered, never not found, and a target
// they have is found without asking it.
func TestADeadGatewayMakesWhatTheOthersMissNotAnswered(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	have := someCIDs(t, dag, 500, 1, true)
	nobody := someCIDs(t, dag, 600, 10, false)
	g1 := newBlockGateway(t, dag, 503)
	g2 := newBlockGateway(t, dag, 200)
	dir := filepath.Join(t.TempDir(), "work")
	runCheck(t, dir, all(have, nobody), []string{g1.URL, g2.URL}, annSet(have...))
	if n := g1.n.Load(); n != 11 {
		t.Errorf("the dead gateway was asked %d times, want 11", n)
	}
	recs := checkRecs(t, dir)
	wantFoundBy(t, recs, have, g2.URL)
	for _, c := range nobody {
		if r := recs[canonical(c)]; r == nil || r.Found || !r.Limited {
			t.Errorf("%s: %+v", c, r)
		}
	}
}

// A gateway that refuses past its patience is demoted like one that is
// down: asked after the others, so a target they have never reaches it.
func TestAGatewayThatRefusesIsDemoted(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	earlier := someCIDs(t, dag, 700, 3, true)
	dir := filepath.Join(t.TempDir(), "work")
	g1 := newBlockGateway(t, dag, 200)
	runCheck(t, dir, earlier, []string{g1.URL}, nil)
	g1.status.Store(429)
	g1.n.Store(0)
	g2 := newBlockGateway(t, dag, 200)
	more := someCIDs(t, dag, 800, 6, true)
	runCheck(t, dir, more, []string{g1.URL, g2.URL}, nil)
	if n := g1.n.Load(); n != 1 {
		t.Errorf("the refusing gateway was asked %d times, want 1", n)
	}
	wantFoundBy(t, checkRecs(t, dir), more, g2.URL)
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

// leaderHistory runs a check in which both gateways were asked about
// twelve targets nobody has, and the first found three the second missed: it
// then leads. The second serves dagB.
func leaderHistory(t *testing.T) (dagA, dagB *testutil.MemDAG, dir string, g1, g2 *blockGateway) {
	dagA, dagB = testutil.NewMemDAG(), testutil.NewMemDAG()
	dir = filepath.Join(t.TempDir(), "work")
	g1 = newBlockGateway(t, dagA, 200)
	g2 = newBlockGateway(t, dagB, 200)
	runCheck(t, dir, all(someCIDs(t, dagA, 1000, 3, true), someCIDs(t, testutil.NewMemDAG(), 1100, 12, false)), []string{g2.URL, g1.URL}, nil)
	g1.n.Store(0)
	g2.n.Store(0)
	return
}

// A leader that fails once is asked alone again after it next gives a
// block, and not before: the second gateway is asked about the target it
// fails on and the one only it has, and about none of the ten nobody has.
func TestALeaderThatRecoversLeadsAgain(t *testing.T) {
	noPace(t)
	dagA, dagB, dir, g1, g2 := leaderHistory(t)
	g1.failFirst = 1
	first := someCIDs(t, dagB, 1200, 1, true)
	onlyLeader := someCIDs(t, dagA, 1300, 1, true)
	nobody := someCIDs(t, testutil.NewMemDAG(), 1400, 10, false)
	runCheck(t, dir, all(first, onlyLeader, nobody), []string{g1.URL, g2.URL}, annSet(first...))
	recs := checkRecs(t, dir)
	wantFoundBy(t, recs, first, g2.URL)
	wantFoundBy(t, recs, onlyLeader, g1.URL)
	wantNotFound(t, recs, nobody)
	if n := g2.n.Load(); n != 2 {
		t.Errorf("the second gateway was asked %d times, want 2", n)
	}
}

// A leader that refuses is not asked alone about what nobody announces:
// the other gateway is asked, and has the files.
func TestALeaderThatRefusesIsNotAskedAlone(t *testing.T) {
	noPace(t)
	_, dagB, dir, g1, g2 := leaderHistory(t)
	g1.status.Store(429)
	first := someCIDs(t, dagB, 1500, 1, true)
	held := someCIDs(t, dagB, 1600, 5, true)
	runCheck(t, dir, all(first, held), []string{g1.URL, g2.URL}, annSet(first...))
	wantFoundBy(t, checkRecs(t, dir), all(first, held), g2.URL)
}

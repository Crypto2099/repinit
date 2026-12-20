package wallet

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/testutil"
)

// newSilentGateway serves the raw blocks of dag and, when probeOK is set,
// identity CIDs, which a gateway answers without searching and which the
// client's probe asks for. It holds every other request without answering,
// as a gateway searching the network for a block nobody has does for longer
// than the check waits.
func newSilentGateway(t *testing.T, dag *testutil.MemDAG, probeOK bool) string {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		c, err := cid.Decode(strings.TrimPrefix(r.URL.Path, "/ipfs/"))
		if err == nil {
			data, gerr := dag.Get(c)
			if probeOK && c.Prefix().MhType == mh.IDENTITY {
				d, derr := mh.Decode(c.Hash())
				if derr == nil {
					data, gerr = d.Digest, nil
				}
			}
			if gerr == nil {
				rw.Header().Set("Content-Type", "application/vnd.ipld.raw")
				rw.Write(data)
				return
			}
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// The first gateway finds every file that exists and is silent on the
// others; the second is asked only for those and is silent on every one.
// When the second answers the client's probe meanwhile, it is working, and
// the files nobody has are not found. When it serves nothing at all, they are
// not answered, and the next run asks again.
func TestASecondGatewayAskedOnlyForMissingFilesIsNotTakenForDead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		probeOK bool
	}{
		{"working", true},
		{"answers nothing", false},
	} {
		noPace(t)
		dag := testutil.NewMemDAG()
		have := someCIDs(t, dag, 1300, 3, true)
		nobody := someCIDs(t, dag, 1400, 3, false)
		g1 := newSilentGateway(t, dag, true)
		g2 := newSilentGateway(t, testutil.NewMemDAG(), tc.probeOK)
		o := Options{Dir: t.TempDir(), In: targetsOf(t, all(have, nobody)), Gateways: []string{g1, g2}, Router: routerFor(t, nil),
			CheckWorkers: 2, Concurrency: 2, IdleFound: 600 * time.Millisecond, IdleNobody: 600 * time.Millisecond}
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
		sum := s.Summarize(0)
		s.Close()
		wantNotFound, wantNotAnswered := len(nobody), 0
		if !tc.probeOK {
			wantNotFound, wantNotAnswered = 0, len(nobody)
		}
		if sum.Found != len(have) || sum.NotFound != wantNotFound || sum.NotAnswered != wantNotAnswered {
			t.Errorf("%s: %+v", tc.name, sum)
		}
	}
}

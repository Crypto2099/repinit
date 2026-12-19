package wizard

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/report"
	"github.com/crypto2099/repinit/internal/testutil"
)

// A gateway that cuts off every transfer of a whole file after three blocks
// but serves any smaller part of it whole still gives the Blockfrost flow its
// file, because the backup keeps the blocks that came and asks for the rest.
func TestBlockfrostFlowSavesAFileAGatewayKeepsCuttingOff(t *testing.T) {
	d := testutil.NewMemDAG()
	var pins []map[string]any
	roots := map[string]bool{}
	for i, size := range []int{1_500_000, 1_200_000} {
		c := testutil.ImportFile(t, d, testutil.RandomBytes(int64(70+i), size), testutil.KuboDefault)
		roots[c.String()] = true
		pins = append(pins, map[string]any{"ipfs_hash": c.String(), "size": strconv.Itoa(size), "state": "pinned", "time_created": 1, "time_pinned": 2, "filecoin": false})
	}
	// Blockfrost has none of the bytes, so the gateway is the only source.
	bf := fakeBlockfrost(t, pins, map[string][]byte{})
	var mu sync.Mutex
	var asked []string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := cid.Decode(strings.TrimPrefix(r.URL.Path, "/ipfs/"))
		if err != nil {
			http.Error(w, "bad", 400)
			return
		}
		mu.Lock()
		asked = append(asked, c.String())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		if !roots[c.String()] {
			w.Write(testutil.CAR(t, d, c))
			return
		}
		var first []cid.Cid
		carfile.Walk(c, d, func(b cid.Cid, _ []byte) error {
			if len(first) < 3 {
				first = append(first, b)
			}
			return nil
		})
		w.Header().Set("Content-Length", "99999999")
		w.Write(testutil.CARWith(t, d, []cid.Cid{c}, first...))
	}))
	t.Cleanup(gw.Close)

	dir := t.TempDir()
	out := runNew(t, Options{Dir: dir, Kubo: "none", Filebase: "none", Pinata: "none", BlockfrostURL: bf.URL,
		Gateways: []string{gw.URL}, FastGateways: true, Concurrency: 1}, secretID+"\n")
	if !strings.Contains(out, "Backed up and checked: 2 of 2") {
		t.Errorf("summary missing:\n%s", out)
	}
	rep, _ := os.ReadFile(filepath.Join(dir, report.FileName))
	if strings.Contains(string(rep), "AT RISK") {
		t.Errorf("a file the gateway served in parts was reported at risk:\n%s", rep)
	}
	m, _ := manifest.Open(dir)
	if c := report.Tally(m); c.BackedUp != 2 {
		t.Errorf("tally %+v", c)
	}
	for c := range roots {
		if _, err := os.Stat(filepath.Join(dir, "cars", c+".car")); err != nil {
			t.Errorf("no CAR for %s: %v", c, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) <= 2 {
		t.Errorf("the gateway was asked %d times, which is not a resumed transfer", len(asked))
	}
}

package testutil

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"
)

// FakeIPFS serves a MemDAG as a trustless gateway (raw blocks and CARs) and
// a delegated router. Lock Mu to read Raw and Car, the requests counted per
// CID, while it serves.
type FakeIPFS struct {
	t   testing.TB
	dag *MemDAG

	Mu  sync.Mutex
	Raw map[string]int // raw block requests by CID
	Car map[string]int // CAR requests by CID
}

// Count returns the raw block and CAR requests the gateway has answered.
func (f *FakeIPFS) Count() (raw, car int) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for _, n := range f.Raw {
		raw += n
	}
	for _, n := range f.Car {
		car += n
	}
	return raw, car
}

// NewFakeIPFS starts the gateway and the router and returns their URLs. The
// router says Pinata announces the CIDs in pinata, keyed by their CIDv1
// text, and finds nothing for any other.
func NewFakeIPFS(t testing.TB, dag *MemDAG, pinata map[string]bool) (gw, router string, f *FakeIPFS) {
	f = &FakeIPFS{t: t, dag: dag, Raw: map[string]int{}, Car: map[string]int{}}
	g := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		c, err := cid.Decode(strings.TrimPrefix(r.URL.Path, "/ipfs/"))
		if err != nil {
			t.Errorf("gateway asked for %q", r.URL.Path)
			http.Error(rw, "bad", 400)
			return
		}
		data, err := dag.Get(c)
		switch r.URL.Query().Get("format") {
		case "raw":
			f.Mu.Lock()
			f.Raw[c.String()]++
			f.Mu.Unlock()
			if err != nil {
				http.Error(rw, "not found", 404)
				return
			}
			rw.Header().Set("Content-Type", "application/vnd.ipld.raw")
			rw.Write(data)
		case "car":
			f.Mu.Lock()
			f.Car[c.String()]++
			f.Mu.Unlock()
			if err != nil {
				http.Error(rw, "not found", 404)
				return
			}
			rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
			rw.Write(CAR(t, dag, c))
		default:
			t.Errorf("gateway request %q", r.URL.String())
		}
	}))
	t.Cleanup(g.Close)
	rt := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		c, _ := cid.Decode(strings.TrimPrefix(r.URL.Path, "/routing/v1/providers/"))
		if c.Defined() && pinata[cid.NewCidV1(c.Type(), c.Hash()).String()] {
			rw.Write([]byte(`{"Providers":[{"Schema":"peer","ID":"12D3KooWp","Addrs":["/dnsaddr/bitswap.pinata.cloud"]}]}`))
			return
		}
		http.Error(rw, "", 404)
	}))
	t.Cleanup(rt.Close)
	return g.URL, rt.URL, f
}

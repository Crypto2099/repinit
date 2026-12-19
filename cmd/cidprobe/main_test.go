package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/testutil"
)

func TestDescribe(t *testing.T) {
	d := testutil.NewMemDAG()
	small := testutil.ImportFile(t, d, []byte("hello"), testutil.KuboDefault)
	bigData := testutil.RandomBytes(1, 600<<10)
	big := testutil.ImportFile(t, d, bigData, testutil.KuboDefault)
	raw := testutil.ImportFile(t, d, []byte("raw leaf"), testutil.KuboCIDv1)
	dir := testutil.ImportDir(t, d, map[string][]byte{"a.png": []byte("a"), "b.png": []byte("bb")})

	cases := []struct {
		name  string
		c     cid.Cid
		kind  string
		size  uint64
		links int
	}{
		{"single block", small, "file", 5, 0},
		{"three chunks", big, "file", uint64(len(bigData)), 3},
		{"raw leaf", raw, "file", 8, 0},
		{"directory", dir, "directory", 0, 2},
	}
	for _, tc := range cases {
		data, err := d.Get(tc.c)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		kind, size, dagBytes, links := carfile.Describe(tc.c, data)
		if kind != tc.kind || size != tc.size || links != tc.links {
			t.Errorf("%s: got %q, %d bytes, %d links; want %q, %d, %d", tc.name, kind, size, links, tc.kind, tc.size, tc.links)
		}
		if dagBytes < size || dagBytes < uint64(len(data)) {
			t.Errorf("%s: DAG size %d is smaller than its content", tc.name, dagBytes)
		}
	}
}

func TestReadCIDs(t *testing.T) {
	const v0 = "QmPyH1Uvy4d7dLQVT79fSsKHR8ws73cmGSseauM7HUY2uc"
	got, err := readTargets(strings.NewReader("# a comment\n\n"+v0+"\n  "+v0+"  \nipfs://"+v0+"/\n"), false)
	if err != nil || len(got) != 1 || got[0].Root.String() != v0 || len(got[0].Segments) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
	_, err = readTargets(strings.NewReader(v0+"\nabandon ability able\n"), false)
	if err == nil || strings.Contains(err.Error(), "abandon") {
		t.Fatalf("a line that is not a CID must stop the run without being echoed, got %v", err)
	}
}

func TestProbe(t *testing.T) {
	d := testutil.NewMemDAG()
	held := testutil.ImportFile(t, d, []byte("held"), testutil.KuboDefault)
	gone := testutil.ImportFile(t, testutil.NewMemDAG(), []byte("gone"), testutil.KuboDefault)

	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/routing/v1/providers/") {
		case held.String():
			json.NewEncoder(w).Encode(map[string]any{"Providers": []map[string]any{
				{"Schema": "peer", "ID": "service", "Protocols": []string{"transport-bitswap"},
					"Addrs": []string{"/dns4/bitswap.example.net/tcp/4001", "/ip4/192.0.2.1/tcp/443/tls/http"}},
				{"Schema": "peer", "ID": "home", "Addrs": []string{"/ip4/192.0.2.2/tcp/4001/p2p/relay/p2p-circuit"}},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer router.Close()

	serve := func(honest bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := cid.Decode(strings.TrimPrefix(r.URL.Path, "/ipfs/"))
			if err != nil || r.URL.Query().Get("format") != "raw" {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			if !honest {
				// A 200 with other bytes, as a gateway that does not have
				// the content may send.
				w.Write([]byte("not the block"))
				return
			}
			data, err := d.Get(c)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			w.Write(data)
		}))
	}
	liar, good := serve(false), serve(true)
	defer liar.Close()
	defer good.Close()

	p := &prober{
		http:           &http.Client{},
		router:         router.URL,
		gateways:       []string{liar.URL, good.URL},
		routingTimeout: 5 * time.Second,
		blockTimeout:   5 * time.Second,
		limits: map[string]*limiter{
			hostOf(router.URL): newLimiter(1000),
			hostOf(liar.URL):   newLimiter(1000),
			hostOf(good.URL):   newLimiter(1000),
		},
	}

	rec := p.probe(context.Background(), held)
	if len(rec.Routing.Providers) != 2 || rec.Routing.Error != "" {
		t.Fatalf("providers: %+v", rec.Routing)
	}
	svc, home := rec.Routing.Providers[0], rec.Routing.Providers[1]
	if svc.Direct != 2 || svc.Relay != 0 || svc.HTTP != 1 || len(svc.Hosts) != 1 || svc.Hosts[0] != "bitswap.example.net" {
		t.Errorf("service provider: %+v", svc)
	}
	if home.Direct != 0 || home.Relay != 1 {
		t.Errorf("relayed provider: %+v", home)
	}
	if !rec.Block.OK || rec.Block.Gateway != good.URL || rec.Block.Kind != "file" || rec.Block.Size != 4 {
		t.Errorf("block: %+v", rec.Block)
	}
	if len(rec.Block.Attempts) != 2 || rec.Block.Attempts[0].Error == "" {
		t.Errorf("the answer that does not hash to the CID must be recorded as a failed attempt: %+v", rec.Block.Attempts)
	}

	rec = p.probe(context.Background(), gone)
	if len(rec.Routing.Providers) != 0 || rec.Routing.Error != "" || rec.Routing.Status != http.StatusNotFound {
		t.Errorf("a 404 from the router means nobody, not an error: %+v", rec.Routing)
	}
	if rec.Block.OK || len(rec.Block.Attempts) != 2 {
		t.Errorf("block for content nobody has: %+v", rec.Block)
	}
}

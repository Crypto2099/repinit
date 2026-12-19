package routing_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/routing"
)

var testCID = cid.MustParse("QmXoypizjW3WknFiJnKLwHCnL72vedxjQkDDP1mXWo6uco")

func serve(t *testing.T, status int, body string) *routing.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/routing/v1/providers/"+testCID.String() {
			t.Errorf("path %q", r.URL.Path)
		}
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("Accept %q", r.Header.Get("Accept"))
		}
		rw.WriteHeader(status)
		rw.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c := routing.New(srv.URL)
	c.Pace = 0
	return c
}

func TestProvidersAreClassedByService(t *testing.T) {
	c := serve(t, 200, `{"Providers":[
		{"Schema":"peer","ID":"12D3KooWpinata","Addrs":["/dnsaddr/bitswap.pinata.cloud","/ip4/1.2.3.4/tcp/4001"],"Protocols":["transport-bitswap"]},
		{"Schema":"peer","ID":"12D3KooWfb","Addrs":["/dns4/trustless.filebase.io/tcp/443/https"],"Protocols":["transport-ipfs-gateway-http"]},
		{"Schema":"peer","ID":"12D3KooWhome","Addrs":["/ip4/5.6.7.8/tcp/4001"]},
		{"Schema":"peer","ID":"12D3KooWrelay","Addrs":["/ip4/9.9.9.9/tcp/4001/p2p/12D3KooWx/p2p-circuit"]},
		{"Schema":"peer","ID":"12D3KooWfake","Addrs":["/dns4/pinata.cloud.evil.example/tcp/4001"]}
	]}`)
	res := c.Providers(context.Background(), testCID)
	if res.Error != "" || len(res.Providers) != 5 {
		t.Fatalf("res = %+v", res)
	}
	s := routing.Summarize(res)
	if strings.Join(s.Services, ",") != "Filebase,Pinata" || s.Others != 3 || s.Relayed != 1 {
		t.Fatalf("summary = %+v, want Filebase and Pinata, 3 others, 1 relayed", s)
	}
	if !s.Announced() {
		t.Fatal("not announced")
	}
	if res.Providers[1].HTTP != 1 {
		t.Fatalf("http addrs = %d", res.Providers[1].HTTP)
	}
}

func TestNotFoundIsNobody(t *testing.T) {
	res := serve(t, 404, "not found").Providers(context.Background(), testCID)
	if res.Error != "" || len(res.Providers) != 0 || routing.Summarize(res).Announced() {
		t.Fatalf("res = %+v, want no providers and no error", res)
	}
}

func TestEmptyListIsNobody(t *testing.T) {
	res := serve(t, 200, `{"Providers":null}`).Providers(context.Background(), testCID)
	if res.Error != "" || routing.Summarize(res).Announced() {
		t.Fatalf("res = %+v", res)
	}
}

func TestErrorsAreReportedCleaned(t *testing.T) {
	res := serve(t, 502, "bad\x1b[31m gateway").Providers(context.Background(), testCID)
	if res.Error == "" || strings.ContainsRune(res.Error, 0x1b) {
		t.Fatalf("error %q, want a cleaned error", res.Error)
	}
	res = serve(t, 200, "<html>").Providers(context.Background(), testCID)
	if !strings.Contains(res.Error, "not the expected JSON") {
		t.Fatalf("error %q", res.Error)
	}
}

func TestLookupsArePaced(t *testing.T) {
	c := serve(t, 404, "")
	c.Pace = 200 * time.Millisecond
	started := time.Now()
	for range 3 {
		c.Providers(context.Background(), testCID)
	}
	if took := time.Since(started); took < 350*time.Millisecond {
		t.Fatalf("three lookups took %s, want at least two paces", took)
	}
}

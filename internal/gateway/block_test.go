package gateway_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/testutil"
)

// rawServer answers ?format=raw requests from d. answer, if set, may write
// its own answer for request n and return true.
func rawServer(t *testing.T, d *testutil.MemDAG, answer func(n int, rw http.ResponseWriter, c cid.Cid) bool) (*httptest.Server, *atomic.Int32) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1))
		if r.URL.Query().Get("format") != "raw" || !strings.Contains(r.Header.Get("Accept"), "application/vnd.ipld.raw") {
			t.Errorf("request %q with Accept %q is not a raw block request", r.URL.String(), r.Header.Get("Accept"))
		}
		c := cid.MustParse(strings.TrimPrefix(r.URL.Path, "/ipfs/"))
		if answer != nil && answer(n, rw, c) {
			return
		}
		data, err := d.Get(c)
		if err != nil {
			http.Error(rw, "not found", http.StatusNotFound)
			return
		}
		rw.Header().Set("Content-Type", "application/vnd.ipld.raw")
		rw.Write(data)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func rawClient(base string) *gateway.Client {
	g := gateway.New(base)
	g.Idle = 5 * time.Second
	g.Pace = 0
	g.Backoff = 0
	g.Patience = 2 * time.Second
	return g
}

func TestBlockReturnsTheVerifiedBlock(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(1, 600_000), testutil.KuboDefault)
	srv, _ := rawServer(t, d, nil)

	data, err := rawClient(srv.URL).Block(context.Background(), root, 0)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := d.Get(root)
	if !bytes.Equal(data, want) {
		t.Fatal("Block returned other bytes than the root block")
	}
}

func TestBlockRefusesBytesThatAreNotTheBlock(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(2, 600_000), testutil.KuboDefault)
	srv, _ := rawServer(t, d, func(_ int, rw http.ResponseWriter, _ cid.Cid) bool {
		// A gateway that ignores format=raw sends the file's bytes.
		rw.Header().Set("Content-Type", "image/png")
		rw.Write(testutil.RandomBytes(2, 600_000)[:1000])
		return true
	})
	_, err := rawClient(srv.URL).Block(context.Background(), root, 0)
	if err == nil || !strings.Contains(err.Error(), "not the block") {
		t.Fatalf("err = %v, want a refusal of bytes that do not hash to the CID", err)
	}
}

func TestBlockRefusesAnOversizeAnswer(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(3, 1000), testutil.KuboDefault)
	srv, _ := rawServer(t, d, func(_ int, rw http.ResponseWriter, _ cid.Cid) bool {
		rw.Header().Set("Content-Type", "application/vnd.ipld.raw")
		rw.Write(make([]byte, carfile.MaxBlockSize+10))
		return true
	})
	_, err := rawClient(srv.URL).Block(context.Background(), root, 0)
	if err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("err = %v, want a refusal of an answer over the block size limit", err)
	}
}

func TestBlockNotFoundIsAnOrdinaryFailure(t *testing.T) {
	d := testutil.NewMemDAG()
	other := testutil.ImportFile(t, testutil.NewMemDAG(), testutil.RandomBytes(4, 1000), testutil.KuboDefault)
	srv, _ := rawServer(t, d, nil)
	_, err := rawClient(srv.URL).Block(context.Background(), other, 0)
	if err == nil || errors.Is(err, gateway.ErrLimited) || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("err = %v, want a plain HTTP 404 failure", err)
	}
}

func TestBlockIdleOverridesTheClientsIdle(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(5, 1000), testutil.KuboDefault)
	release := make(chan struct{})
	srv, _ := rawServer(t, d, func(_ int, _ http.ResponseWriter, _ cid.Cid) bool {
		<-release
		return true
	})
	// Registered after the server's own cleanup, so it runs first and the
	// held handler ends before the server waits for it.
	t.Cleanup(func() { close(release) })
	started := time.Now()
	_, err := rawClient(srv.URL).Block(context.Background(), root, 200*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "no answer within 200ms") {
		t.Fatalf("err = %v, want no answer within the idle given", err)
	}
	if took := time.Since(started); took > 3*time.Second {
		t.Fatalf("took %s; the client's own idle of 5s was used", took)
	}
}

func TestBlockRefusalIsLimitedAndPatientAsksAgain(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(6, 1000), testutil.KuboDefault)
	refuseFirst := func(n int, rw http.ResponseWriter, _ cid.Cid) bool {
		if n == 1 {
			rw.WriteHeader(http.StatusTooManyRequests)
			return true
		}
		return false
	}

	srv, _ := rawServer(t, d, refuseFirst)
	if _, err := rawClient(srv.URL).Block(context.Background(), root, 0); !errors.Is(err, gateway.ErrLimited) {
		t.Fatalf("default mode: err = %v, want one that matches ErrLimited", err)
	}

	srv2, calls := rawServer(t, d, refuseFirst)
	g := rawClient(srv2.URL)
	g.SetPatient(true)
	if _, err := g.Block(context.Background(), root, 0); err != nil {
		t.Fatalf("patient mode: %v", err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("patient mode made %d requests, want 2", n)
	}
}

func TestBlockAndFetchShareThePace(t *testing.T) {
	f := newFake(t)
	c := f.file(7)
	g := f.client()
	g.Pace = 300 * time.Millisecond
	// The fake answers every request with a CAR, which is not a block, so
	// Block fails; what matters is when the requests arrive.
	_, _ = g.Block(context.Background(), c, 0)
	mustFetch(t, g, c)
	ts := f.times()
	if len(ts) != 2 {
		t.Fatalf("%d requests, want 2", len(ts))
	}
	if gap := ts[1].Sub(ts[0]); gap < 250*time.Millisecond {
		t.Fatalf("requests %s apart, want the pace of 300ms between a Block and a Fetch", gap)
	}
}

package gateway_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/gateway"
)

func someCID(t *testing.T) cid.Cid {
	h, err := mh.Sum([]byte("x"), mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	return cid.NewCidV1(cid.Raw, h)
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// Failures before the request reaches the gateway are the gateway being
// out of reach; an answer or a wait after the request was sent is not.
func TestIsUnavailableByWhereTheRequestEnded(t *testing.T) {
	c := someCID(t)
	stall := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(200)
		rw.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer stall.Close()
	silent := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer silent.Close()
	status := func(code int) string {
		s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { http.Error(rw, "x", code) }))
		t.Cleanup(s.Close)
		return s.URL
	}
	// A TCP listener that accepts and never speaks TLS.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
	}()
	dialer := func(err error) func(context.Context, string, string) (net.Conn, error) {
		return func(context.Context, string, string) (net.Conn, error) { return nil, err }
	}
	hang := func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	// A refused connection, given by the dialer rather than by a closed
	// port: a port closed here can be taken at once by a listener in this
	// or another test process, which then answers in its place.
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	for _, tc := range []struct {
		name string
		base string
		tr   *http.Transport
		idle time.Duration
		want bool
	}{
		{"TLS handshake timeout", "https://" + ln.Addr().String(), &http.Transport{TLSHandshakeTimeout: 100 * time.Millisecond}, time.Minute, true},
		{"DNS timeout", "http://example.invalid", &http.Transport{DialContext: dialer(&net.DNSError{IsTimeout: true, Err: "timeout"})}, time.Minute, true},
		{"dial timeout", "http://127.0.0.1:9", &http.Transport{DialContext: dialer(timeoutErr{})}, time.Minute, true},
		{"idle timer before any connection", "http://127.0.0.1:9", &http.Transport{DialContext: hang}, 100 * time.Millisecond, true},
		{"connection refused", "http://127.0.0.1:9", &http.Transport{DialContext: dialer(refused)}, time.Minute, true},
		{"server error", status(502), nil, time.Minute, true},
		{"gateway timeout", status(504), nil, time.Minute, false},
		{"not found", status(404), nil, time.Minute, false},
		{"gone", status(410), nil, time.Minute, false},
		{"no answer, and nothing else answered", silent.URL, nil, 150 * time.Millisecond, true},
		{"stall after the gateway answered", stall.URL, nil, 150 * time.Millisecond, false},
	} {
		g := gateway.New(tc.base)
		g.Pace, g.Backoff = 0, 0
		if tc.tr != nil {
			g.HTTP = &http.Client{Transport: tc.tr}
		}
		_, err := g.Block(context.Background(), c, tc.idle)
		if err == nil {
			t.Errorf("%s: no error", tc.name)
			continue
		}
		if got := gateway.IsUnavailable(err); got != tc.want {
			t.Errorf("%s: IsUnavailable %v for %v", tc.name, got, err)
		}
	}
}

// A request the gateway holds is a search only if the gateway answered
// another request meanwhile.
func TestSilenceIsASearchOnlyIfTheGatewayAnsweredMeanwhile(t *testing.T) {
	held := someCID(t)
	h2, _ := mh.Sum([]byte("y"), mh.SHA2_256, -1)
	served := cid.NewCidV1(cid.Raw, h2)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, held.String()) {
			<-r.Context().Done()
			return
		}
		http.Error(rw, "nf", 404)
	}))
	defer srv.Close()
	g := gateway.New(srv.URL)
	g.Pace, g.Backoff = 0, 0
	errc := make(chan error, 1)
	go func() {
		_, err := g.Block(context.Background(), held, 400*time.Millisecond)
		errc <- err
	}()
	time.Sleep(100 * time.Millisecond)
	if _, err := g.Block(context.Background(), served, time.Second); err == nil {
		t.Fatal("no 404")
	}
	if err := <-errc; err == nil || gateway.IsUnavailable(err) {
		t.Errorf("a held request while another was answered: %v", err)
	}
}

// brokenConn fails every write with a timeout.
type brokenConn struct{ net.Conn }

func (brokenConn) Write([]byte) (int, error) { return 0, &net.OpError{Op: "write", Err: timeoutErr{}} }

// A request whose write failed never reached the gateway.
func TestAFailedWriteIsNotAWrittenRequest(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	g := gateway.New(srv.URL)
	g.Pace, g.Backoff = 0, 0
	g.HTTP = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, a string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, n, a)
		return brokenConn{c}, err
	}}}
	_, err := g.Block(context.Background(), someCID(t), time.Minute)
	if err == nil || !gateway.IsUnavailable(err) || !strings.Contains(err.Error(), "could not be reached") {
		t.Errorf("not unreachable: %v", err)
	}
}

// isIdentity reports whether a request path asks for an identity CID,
// which is what the client's probe asks for.
func isIdentity(path string) (cid.Cid, bool) {
	c, err := cid.Decode(strings.TrimPrefix(path, "/ipfs/"))
	return c, err == nil && c.Prefix().MhType == mh.IDENTITY
}

// probeServer answers a probe with answer after a pause of delay, counting
// probes, and calls arrived, if set, when any other request comes in, then
// holds it without answering, as a gateway does while it searches the
// network for a block nobody has.
func probeServer(t *testing.T, delay time.Duration, answer func(http.ResponseWriter, cid.Cid), probes *atomic.Int64, arrived func()) *httptest.Server {
	return probeServerSeen(t, delay, answer, probes, arrived, nil)
}

// probeServerSeen is probeServer that also sends each probe's CID to seen,
// if set.
func probeServerSeen(t *testing.T, delay time.Duration, answer func(http.ResponseWriter, cid.Cid), probes *atomic.Int64, arrived func(), seen chan<- cid.Cid) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if c, ok := isIdentity(r.URL.Path); ok {
			probes.Add(1)
			if seen != nil {
				seen <- c
			}
			time.Sleep(delay)
			answer(rw, c)
			return
		}
		if arrived != nil {
			arrived()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv
}

// serveIdentity answers with the bytes an identity CID carries.
func serveIdentity(rw http.ResponseWriter, c cid.Cid) {
	d, err := mh.Decode(c.Hash())
	if err != nil {
		http.Error(rw, "bad", 400)
		return
	}
	rw.Header().Set("Content-Type", "application/vnd.ipld.raw")
	rw.Write(d.Digest)
}

// A gateway asked only for blocks nobody has answers none of them within a
// short idle, though it is working. Its silence is a search when it answers
// the probe, verified, while the request is pending, and unavailability
// otherwise.
func TestSilenceIsASearchWhenTheGatewayAnswersAProbe(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(http.ResponseWriter, cid.Cid)
		want   bool
	}{
		{"answers the probe", serveIdentity, false},
		{"not found", func(rw http.ResponseWriter, _ cid.Cid) { http.Error(rw, "nf", 404) }, true},
		{"refused", func(rw http.ResponseWriter, _ cid.Cid) { http.Error(rw, "slow down", 429) }, true},
		{"server error", func(rw http.ResponseWriter, _ cid.Cid) { http.Error(rw, "down", 502) }, true},
		{"other bytes", func(rw http.ResponseWriter, _ cid.Cid) { rw.Write([]byte("not the block")) }, true},
		{"empty answer", func(rw http.ResponseWriter, _ cid.Cid) { rw.WriteHeader(200) }, true},
	} {
		var probes atomic.Int64
		srv := probeServer(t, 0, tc.answer, &probes, nil)
		g := gateway.New(srv.URL)
		g.Pace, g.Backoff = 0, 0
		_, err := g.Block(context.Background(), someCID(t), 600*time.Millisecond)
		if err == nil {
			t.Errorf("%s: no error", tc.name)
			continue
		}
		if got := gateway.IsUnavailable(err); got != tc.want {
			t.Errorf("%s: IsUnavailable %v for %v", tc.name, got, err)
		}
		if n := probes.Load(); n != 1 {
			t.Errorf("%s: %d probes, want 1", tc.name, n)
		}
	}
}

// A probe answered only after the request ran out of time shows nothing
// about that request: a gateway that takes requests one at a time answers
// the probe once the requests ahead of it are gone, without having searched
// for any of them.
func TestAProbeAnsweredAfterTheRequestEndedDoesNotCount(t *testing.T) {
	var probes atomic.Int64
	srv := probeServer(t, 500*time.Millisecond, serveIdentity, &probes, nil)
	g := gateway.New(srv.URL)
	g.Pace, g.Backoff = 0, 0
	_, err := g.Block(context.Background(), someCID(t), 400*time.Millisecond)
	if err == nil || !gateway.IsUnavailable(err) {
		t.Errorf("a probe answered too late counted: %v", err)
	}
	if n := probes.Load(); n != 1 {
		t.Errorf("%d probes, want 1", n)
	}
}

// Requests that fall silent together send one probe, and its answer counts
// for each of them.
func TestSilentRequestsShareOneProbe(t *testing.T) {
	var probes atomic.Int64
	srv := probeServer(t, 300*time.Millisecond, serveIdentity, &probes, nil)
	g := gateway.New(srv.URL)
	g.Pace, g.Backoff = 0, 0
	errs := make([]error, 5)
	var wg sync.WaitGroup
	for i := range errs {
		h, err := mh.Sum([]byte{byte(i)}, mh.SHA2_256, -1)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = g.Block(context.Background(), cid.NewCidV1(cid.Raw, h), 900*time.Millisecond)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err == nil || gateway.IsUnavailable(err) {
			t.Errorf("request %d: %v", i, err)
		}
	}
	if n := probes.Load(); n != 1 {
		t.Errorf("%d probes, want 1", n)
	}
}

// While the gateway is being left alone after a refusal, no probe is sent,
// and the silence shows nothing about the gateway.
func TestNoProbeWhileTheGatewayIsLeftAlone(t *testing.T) {
	var probes atomic.Int64
	arrived := make(chan struct{}, 1)
	srv := probeServer(t, 0, serveIdentity, &probes, func() { arrived <- struct{}{} })
	g := gateway.New(srv.URL)
	g.Pace, g.Backoff = 0, 0
	errc := make(chan error, 1)
	go func() {
		_, err := g.Block(context.Background(), someCID(t), 900*time.Millisecond)
		errc <- err
	}()
	<-arrived
	g.Refuse(time.Hour)
	if err := <-errc; err == nil || !gateway.IsUnavailable(err) {
		t.Errorf("silence while left alone: %v", err)
	}
	if n := probes.Load(); n != 0 {
		t.Errorf("%d probes while left alone", n)
	}
}

// A server error answered while a request is pending does not show the
// gateway working: an overloaded gateway, or a CDN in front of one that is
// down, answers some requests with 502 and holds others.
func TestAServerErrorMeanwhileIsNotAnAnswer(t *testing.T) {
	held := someCID(t)
	h2, _ := mh.Sum([]byte("z"), mh.SHA2_256, -1)
	other := cid.NewCidV1(cid.Raw, h2)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, held.String()) {
			<-r.Context().Done()
			return
		}
		http.Error(rw, "overloaded", 502)
	}))
	defer srv.Close()
	g := gateway.New(srv.URL)
	g.Pace, g.Backoff = 0, 0
	errc := make(chan error, 1)
	go func() {
		_, err := g.Block(context.Background(), held, 600*time.Millisecond)
		errc <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if _, err := g.Block(context.Background(), other, time.Second); err == nil {
		t.Fatal("no 502")
	}
	if err := <-errc; err == nil || !gateway.IsUnavailable(err) {
		t.Errorf("a held request while another got 502: %v", err)
	}
}

// No probe is sent for a request during which the gateway already answered
// another: that answer shows it working, and the silence counts as a search.
func TestNoProbeWhenTheGatewayAnsweredMeanwhile(t *testing.T) {
	held := someCID(t)
	h2, _ := mh.Sum([]byte("w"), mh.SHA2_256, -1)
	other := cid.NewCidV1(cid.Raw, h2)
	var probes atomic.Int64
	arrived := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if c, ok := isIdentity(r.URL.Path); ok {
			probes.Add(1)
			serveIdentity(rw, c)
			return
		}
		if strings.Contains(r.URL.Path, held.String()) {
			arrived <- struct{}{}
			<-r.Context().Done()
			return
		}
		http.Error(rw, "nf", 404)
	}))
	defer srv.Close()
	g := gateway.New(srv.URL)
	g.Pace, g.Backoff = 0, 0
	errc := make(chan error, 1)
	go func() {
		_, err := g.Block(context.Background(), held, 900*time.Millisecond)
		errc <- err
	}()
	<-arrived
	if _, err := g.Block(context.Background(), other, time.Second); err == nil {
		t.Fatal("no 404")
	}
	if err := <-errc; err == nil || gateway.IsUnavailable(err) {
		t.Errorf("a held request while another was answered: %v", err)
	}
	if n := probes.Load(); n != 0 {
		t.Errorf("%d probes, want 0", n)
	}
}

// Each probe asks for a new CID, so no cache in front of the gateway can
// answer it.
func TestEachProbeAsksForANewCID(t *testing.T) {
	var probes atomic.Int64
	seen := make(chan cid.Cid, 2)
	srv := probeServerSeen(t, 0, serveIdentity, &probes, nil, seen)
	g := gateway.New(srv.URL)
	g.Pace, g.Backoff = 0, 0
	for i := range 2 {
		h, _ := mh.Sum([]byte{'p', byte(i)}, mh.SHA2_256, -1)
		if _, err := g.Block(context.Background(), cid.NewCidV1(cid.Raw, h), 300*time.Millisecond); err == nil || gateway.IsUnavailable(err) {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	a, b := <-seen, <-seen
	if a.Equals(b) {
		t.Errorf("two probes asked for %s", a)
	}
}

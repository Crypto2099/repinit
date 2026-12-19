package gateway_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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

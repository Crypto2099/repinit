package gateway_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/testutil"
)

// cutting serves the CAR of one file and breaks the answer off after the
// first cut bytes, by one of the ways a transfer ends early.
func cutting(t *testing.T, how string) (*gateway.Client, cid.Cid, []byte) {
	t.Helper()
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(3, 20_000), testutil.Params{ChunkSize: 1000, MaxLinks: 174})
	full := testutil.CAR(t, d, root)
	cut := len(full) * 6 / 10
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		switch how {
		case "closed": // fewer bytes than Content-Length, then the connection closes
			rw.Header().Set("Content-Length", "99999999")
			rw.Write(full[:cut])
		case "chunked-end": // a clean end of the chunked body in the middle of a block
			rw.Write(full[:cut])
		case "stall":
			rw.Write(full[:cut])
			rw.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		case "reset":
			rw.Header().Set("Content-Length", "99999999")
			rw.Write(full[:cut])
			rw.(http.Flusher).Flush()
			conn, _, _ := rw.(http.Hijacker).Hijack()
			conn.Close()
		}
	}))
	t.Cleanup(srv.Close)
	g := gateway.New(srv.URL)
	g.Pace, g.Backoff = 0, 0
	g.Idle = 300 * time.Millisecond
	return g, root, full
}

func TestATransferCutOffMidBlockIsErrCutOffAndKeepsWhatCame(t *testing.T) {
	for _, how := range []string{"closed", "chunked-end", "reset"} {
		t.Run(how, func(t *testing.T) {
			g, root, _ := cutting(t, how)
			s, err := carfile.NewSpool(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			err = g.Fetch(context.Background(), root, s)
			if !errors.Is(err, gateway.ErrCutOff) {
				t.Fatalf("err = %v, want ErrCutOff", err)
			}
			if s.Len() == 0 || !strings.Contains(err.Error(), "after ") {
				t.Fatalf("%d blocks kept; err = %v", s.Len(), err)
			}
			if fsutil.IsDiskFull(err) {
				t.Fatal("a cut-off is not a full disk")
			}
		})
	}
}

func TestAStallMidTransferIsNotACutOff(t *testing.T) {
	g, root, _ := cutting(t, "stall")
	s, _ := carfile.NewSpool(t.TempDir())
	defer s.Close()
	err := g.Fetch(context.Background(), root, s)
	if err == nil || errors.Is(err, gateway.ErrCutOff) || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("err = %v, want a stall", err)
	}
}

func TestAnAnswerThatEndsBetweenBlocksIsNotACutOff(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(3, 20_000), testutil.Params{ChunkSize: 1000, MaxLinks: 174})
	data, _ := d.Get(root)
	links, _ := carfile.Links(root, data)
	body := testutil.CARWith(t, d, []cid.Cid{root}, root, links[0], links[1])
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		rw.Write(body)
	}))
	defer srv.Close()
	g := gateway.New(srv.URL)
	g.Pace = 0
	s, _ := carfile.NewSpool(t.TempDir())
	defer s.Close()
	if err := g.Fetch(context.Background(), root, s); err != nil {
		t.Fatalf("a clean end is not an error: %v", err)
	}
	if s.Len() != 3 {
		t.Fatalf("%d blocks", s.Len())
	}
}

func TestAWrongBlockAndAWrongRootAreNotCutOffs(t *testing.T) {
	d := testutil.NewMemDAG()
	a := testutil.ImportFile(t, d, testutil.RandomBytes(1, 3000), testutil.Params{ChunkSize: 1000, MaxLinks: 174})
	b := testutil.ImportFile(t, d, testutil.RandomBytes(2, 3000), testutil.Params{ChunkSize: 1000, MaxLinks: 174})
	good := testutil.CAR(t, d, a)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		if strings.HasSuffix(r.URL.Path, b.String()) {
			rw.Write(good) // root a where b was asked for
			return
		}
		bad := append([]byte(nil), good...)
		bad[len(bad)-3] ^= 0xff // a block that does not hash to its CID
		rw.Write(bad)
	}))
	defer srv.Close()
	g := gateway.New(srv.URL)
	g.Pace = 0
	for c, want := range map[cid.Cid]error{a: carfile.ErrHashMismatch, b: carfile.ErrWrongRoot} {
		s, _ := carfile.NewSpool(t.TempDir())
		err := g.Fetch(context.Background(), c, s)
		s.Close()
		if !errors.Is(err, want) || errors.Is(err, gateway.ErrCutOff) {
			t.Fatalf("err = %v, want %v and no cut-off", err, want)
		}
	}
}

// A write error from the store, which arrives by the same path as a read
// error from the body, is not a cut-off and keeps what it is.
func TestAWriteErrorFromTheStoreIsNotACutOff(t *testing.T) {
	g, root, _ := cutting(t, "closed")
	var f *os.File
	var err error
	if runtime.GOOS == "linux" {
		f, err = os.OpenFile("/dev/full", os.O_WRONLY, 0)
	} else {
		f, err = os.Open(os.DevNull)
	}
	if err != nil {
		t.Skip(err)
	}
	s := carfile.NewSpoolOnFile(f)
	defer s.Close()
	err = g.Fetch(context.Background(), root, s)
	if err == nil || errors.Is(err, gateway.ErrCutOff) {
		t.Fatalf("err = %v, want the write error", err)
	}
	if runtime.GOOS == "linux" && !fsutil.IsDiskFull(err) {
		t.Fatalf("a full disk is not seen: %v", err)
	}
}

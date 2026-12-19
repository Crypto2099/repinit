//go:build live

// Live tests reach real public gateways. Run them with:
//
//	go test -tags live -v ./internal/gateway/
package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
)

// The IPFS gateway checker's test content, which is widely provided.
var liveCID = cid.MustParse("bafybeigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi")

func TestLiveDefaultGateways(t *testing.T) {
	for _, base := range Default {
		t.Run(base, func(t *testing.T) {
			g := New(base)
			g.Idle = 60 * time.Second
			dir := t.TempDir()
			s, err := carfile.NewSpool(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			start := time.Now()
			if err := g.Fetch(context.Background(), liveCID, s); err != nil {
				t.Fatalf("fetch: %v", err)
			}
			st, err := carfile.WriteCAR(filepath.Join(dir, "out.car"), liveCID, s)
			if err != nil {
				t.Fatalf("write: %v", err)
			}
			if _, err := carfile.VerifyFile(filepath.Join(dir, "out.car"), liveCID); err != nil {
				t.Fatalf("verify: %v", err)
			}
			t.Logf("%d blocks, %d bytes in %s", st.Blocks, st.Bytes, time.Since(start).Round(time.Millisecond))
		})
	}
}

// The empty UnixFS directory: one block of four bytes.
var liveSmallCID = cid.MustParse("bafybeiczsscdsbs7ffqz55asqdf3smv6klcw3gofszvwlyarci47bgf354")

// TestLiveLimit asks real gateways for one small DAG more often than they
// allow, to see the client's handling of their refusals. It sends a few
// hundred requests and takes about five minutes, so it runs only when
// REPINIT_LIVE_LIMIT is set:
//
//	REPINIT_LIVE_LIMIT=1 go test -tags live -v -run TestLiveLimit ./internal/gateway/
//
// Measured on 2026-12-09: ipfs.filebase.io answers about 50 requests at once
// and then about 50 a minute; gateway.pinata.cloud, asked every 1.5 seconds,
// answered 29 and then refused for about 20 seconds.
func TestLiveLimit(t *testing.T) {
	if os.Getenv("REPINIT_LIVE_LIMIT") == "" {
		t.Skip("set REPINIT_LIVE_LIMIT=1 to run")
	}
	// Three requests a second, which ipfs.filebase.io refuses after about
	// 70. The client is patient, as in a backup's last pass, when the
	// gateway is the only place left to ask: every request must be answered
	// in the end.
	t.Run("filebase", func(t *testing.T) {
		g := New("https://ipfs.filebase.io")
		g.Pace = 300 * time.Millisecond
		g.SetPatient(true)
		if away := liveRun(t, g, 120, 4); away != 0 {
			t.Errorf("%d requests were turned away", away)
		}
	})
	// The client as a backup uses it, at the default pace, which is more
	// than gateway.pinata.cloud allows. In the first pass a request that
	// the gateway refuses, or that comes while the gateway is being left
	// alone, is turned away at once: in a backup the file is then asked
	// for elsewhere. Those turned away are asked for again with the client
	// patient, as in the last pass, and every one must be answered.
	t.Run("pinata", func(t *testing.T) {
		g := New("https://gateway.pinata.cloud")
		away := liveRun(t, g, 80, 4)
		if away == 0 {
			t.Log("the gateway refused nothing, so the last pass had nothing to do")
			return
		}
		g.SetPatient(true)
		if left := liveRun(t, g, away, 4); left != 0 {
			t.Errorf("%d requests were turned away in the last pass", left)
		}
	})
}

// liveRun fetches the small DAG total times with the given number of
// workers, verifies every answer, and returns how many requests the client
// turned away because the gateway was limiting them. A worker that is turned
// away takes a second before its next request, about what asking another
// source would take in a backup.
func liveRun(t *testing.T, g *Client, total, workers int) int {
	start := time.Now()
	var done, away, waits atomic.Int32
	g.OnLimited = func(d time.Duration) {
		waits.Add(1)
		t.Logf("%6.1fs  refused after %d answers; leaving it alone for %s", time.Since(start).Seconds(), done.Load(), d)
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				dir, err := os.MkdirTemp(t.TempDir(), "f")
				if err != nil {
					t.Error(err)
					return
				}
				s, err := carfile.NewSpool(dir)
				if err != nil {
					t.Error(err)
					return
				}
				err = g.Fetch(context.Background(), liveSmallCID, s)
				if err == nil {
					_, err = carfile.WriteCAR(filepath.Join(dir, "out.car"), liveSmallCID, s)
				}
				if err == nil {
					_, err = carfile.VerifyFile(filepath.Join(dir, "out.car"), liveSmallCID)
				}
				s.Close()
				switch {
				case err == nil:
					done.Add(1)
				case errors.Is(err, ErrLimited):
					away.Add(1)
					t.Logf("%6.1fs  request %d turned away: %v", time.Since(start).Seconds(), i, err)
					time.Sleep(time.Second)
				default:
					t.Errorf("request %d at %.1fs: %v", i, time.Since(start).Seconds(), err)
				}
			}
		}()
	}
	for i := range total {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	t.Logf("%s: %d of %d fetched and verified, %d turned away, %d waits, in %s",
		g.Base, done.Load(), total, away.Load(), waits.Load(), time.Since(start).Round(time.Second))
	return int(away.Load())
}

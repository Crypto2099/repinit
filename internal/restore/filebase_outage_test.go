package restore_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/restore"
)

// An outage that answers 502 says nothing about any CID. It must stop the
// run, not turn pins an earlier run verified into failures, and not record
// each CID of a pinning run as failed.
func TestFilebaseOutageStopsWithoutDowngradingPins(t *testing.T) {
	n := newFakeFilebase(t)
	var down atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			w.Write([]byte("<html>502 Bad Gateway</html>"))
			return
		}
		n.Srv.Config.Handler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	f := newFolder(t, "pinned", "pinned", "pinned")
	d := fbDest(n, fbToken)
	d.K.Base = proxy.URL
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: d, Concurrency: 2})
	if err != nil || res.Pinned != 3 {
		t.Fatalf("setup: %+v %v", res, err)
	}
	down.Store(true)

	res, err = restore.Run(context.Background(), f.m, restore.Config{Dest: d, Concurrency: 2, ConfirmOnly: true})
	if err != nil || !errors.Is(res.Stopped, restore.ErrServiceTrouble) {
		t.Errorf("confirm pass during an outage: stopped=%v err=%v", res.Stopped, err)
	}
	res, err = restore.Run(context.Background(), f.m, restore.Config{Dest: d, Concurrency: 2, Recheck: true, SkipConfirm: true})
	if err != nil || !errors.Is(res.Stopped, restore.ErrServiceTrouble) || res.Failed != 0 {
		t.Errorf("pinning run during an outage: %+v err=%v", res, err)
	}
	for _, c := range f.cids {
		if r := f.restore(c, "filebase"); r.Status != manifest.RestoreOK {
			t.Errorf("%s: a verified pin was rewritten during an outage: %s %q", c, r.Status, r.Error)
		}
	}
}

// A connection dropped partway through an upload is tried again, since
// Filebase accepts the same import twice.
func TestFilebaseDroppedConnectionIsRetried(t *testing.T) {
	n := newFakeFilebase(t)
	var imports atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/dag/import") && imports.Add(1) == 1 {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				conn.Close()
			}
			return
		}
		n.Srv.Config.Handler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	f := newFolder(t, "pinned")
	d := fbDest(n, fbToken)
	d.K.Base = proxy.URL
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: d, Concurrency: 1})
	if err != nil || res.Stopped != nil || res.Pinned != 1 {
		t.Fatalf("%+v err=%v", res, err)
	}
	if imports.Load() != 2 {
		t.Errorf("%d dag/import calls, want 2", imports.Load())
	}
}

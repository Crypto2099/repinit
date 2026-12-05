package restore_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/restore"
	"github.com/crypto2099/repinit/internal/testutil"
)

const fbToken = "RmlsZWJhc2VUb2tlbkZvclRlc3RzT25seQ=="

// newFakeFilebase starts a fake that answers like Filebase's RPC API: only
// the calls it lists, and only with the bucket's token.
func newFakeFilebase(t *testing.T) *testutil.FakeKubo {
	n := testutil.NewFakeKubo(t)
	n.Filebase = true
	n.Password = fbToken
	return n
}

func fbDest(n *testutil.FakeKubo, token string) restore.Filebase {
	d := restore.NewFilebase(n.URL(), token)
	d.K.Idle = 5 * time.Second
	d.Wait = func(int) time.Duration { return time.Millisecond }
	return d
}

func TestFilebasePinsAndReadsBackEveryBlock(t *testing.T) {
	n := newFakeFilebase(t)
	f := newFolder(t, "queued", "pinned", "pinned")
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: fbDest(n, fbToken), Concurrency: 2})
	if err != nil || res.Stopped != nil {
		t.Fatalf("err=%v stopped=%v", err, res.Stopped)
	}
	if res.Pinned != 3 || res.Failed != 0 {
		t.Fatalf("result %+v", res)
	}
	blocks := 0
	for _, c := range f.cids {
		r := f.restore(c, "filebase")
		if r == nil || r.Status != manifest.RestoreOK || r.Blocks == 0 {
			t.Errorf("%s: %+v", c, r)
			continue
		}
		blocks += r.Blocks
	}
	if r := f.restore(f.cids[0], "filebase"); r.Blocks < 2 {
		t.Errorf("multi-block DAG recorded %d blocks", r.Blocks)
	}
	// Every block was read back from Filebase, none skipped.
	if n.BlockGets != blocks {
		t.Errorf("%d block/get calls for %d blocks", n.BlockGets, blocks)
	}
	f.m.View(func(m *manifest.Manifest) {
		d := m.Destination("filebase")
		if d == nil || d.Kind != manifest.KindFilebase || d.Address != n.URL() {
			t.Errorf("destination %+v", d)
		}
	})
	b, _ := os.ReadFile(filepath.Join(f.m.Dir(), manifest.FileName))
	if bytes.Contains(b, []byte(fbToken)) {
		t.Fatal("the Filebase token is in the manifest")
	}
}

func TestFilebaseCountsOnlyAVerifiedReadBack(t *testing.T) {
	n := newFakeFilebase(t)
	f := newFolder(t, "pinned", "pinned", "pinned", "pinned")
	// The first CID is a multi-block DAG: lose one of its leaves.
	n.Mu.Lock()
	n.DropPin[f.cids[1]] = true
	n.Corrupt[f.cids[2]] = true
	n.Mu.Unlock()
	d := fbDest(n, fbToken)
	if _, err := restore.Run(context.Background(), f.m, restore.Config{Dest: d}); err != nil {
		t.Fatal(err)
	}
	// Now remove one leaf of the multi-block DAG, and check it again.
	n.Mu.Lock()
	var leaf string
	for c, data := range n.Blocks {
		if c != f.cids[0] && len(data) > 200_000 {
			leaf = c
		}
	}
	n.NoBlock[leaf] = true
	n.Mu.Unlock()
	if leaf == "" {
		t.Fatal("no leaf block found")
	}
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: d, Recheck: true})
	if err != nil || res.Stopped != nil {
		t.Fatal(err, res.Stopped)
	}
	if res.Pinned != 1 || res.Failed != 3 {
		t.Fatalf("result %+v", res)
	}
	for i, want := range []string{"sent, but not confirmed: Filebase error (HTTP 500): Unable to retrieve content", "sent, but not confirmed: Filebase does not list it as pinned", "does not match"} {
		r := f.restore(f.cids[i], "filebase")
		if r == nil || r.Status != manifest.RestoreFailed || !strings.Contains(r.Error, want) {
			t.Errorf("cid %d: %+v, want error containing %q", i, r, want)
		}
	}
	if r := f.restore(f.cids[3], "filebase"); r == nil || r.Status != manifest.RestoreOK {
		t.Errorf("good cid: %+v", r)
	}
}

func TestFilebaseRefusedTokenStopsTheRun(t *testing.T) {
	n := newFakeFilebase(t)
	f := newFolder(t, "pinned", "pinned")
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: fbDest(n, "wrong-token")})
	if err != nil {
		t.Fatal(err)
	}
	if !restore.TokenRefused(res.Stopped) || res.Failed != 0 || res.Remaining != 2 {
		t.Fatalf("result %+v", res)
	}
	if got := res.Stopped.Error(); got != "Filebase refused the request (HTTP 401): api key does not exist" {
		t.Errorf("message %q", got)
	}
	for _, c := range f.cids {
		if r := f.restore(c, "filebase"); r != nil {
			t.Errorf("%s recorded %+v when the token was refused", c, r)
		}
	}
}

// Filebase answers version to any token, so the token check must use a
// call that needs the token.
func TestFilebaseProbeChecksTheToken(t *testing.T) {
	n := newFakeFilebase(t)
	if err := fbDest(n, fbToken).Probe(context.Background()); err != nil {
		t.Errorf("the right token: %v", err)
	}
	for _, tok := range []string{"wrong-token", ""} {
		if err := fbDest(n, tok).Probe(context.Background()); !restore.TokenRefused(err) {
			t.Errorf("token %q: %v, want refused", tok, err)
		}
	}
	n.Mu.Lock()
	defer n.Mu.Unlock()
	if len(n.Pinned) != 0 || len(n.Imports) != 0 {
		t.Errorf("the check changed the bucket: %d pins, %d imports", len(n.Pinned), len(n.Imports))
	}
}

func TestFilebaseSlowDownIsRetried(t *testing.T) {
	n := newFakeFilebase(t)
	f := newFolder(t, "pinned", "pinned")
	n.Throttle = 3
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: fbDest(n, fbToken)})
	if err != nil || res.Stopped != nil || res.Pinned != 2 {
		t.Fatalf("err=%v result %+v", err, res)
	}
}

// Throttling that outlasts the retries stops the run, and no CID is
// recorded as failed for it.
func TestFilebaseThrottlingThatPersistsStopsTheRun(t *testing.T) {
	n := newFakeFilebase(t)
	f := newFolder(t, "pinned", "pinned")
	n.Throttle = 1000
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: fbDest(n, fbToken)})
	if err != nil || !restore.ServiceBusy(res.Stopped) || res.Failed != 0 || res.Remaining != 2 {
		t.Fatalf("err=%v result %+v", err, res)
	}
	for _, c := range f.cids {
		if r := f.restore(c, "filebase"); r != nil {
			t.Errorf("%s recorded %+v while Filebase was throttling", c, r)
		}
	}
}

// An import answer with no root line is neither a pin nor a failure: the
// pin list and the read-back decide.
func TestFilebaseImportWithoutRootLineIsDecidedByTheCheck(t *testing.T) {
	n := newFakeFilebase(t)
	n.NoRootLine = true
	f := newFolder(t, "pinned", "pinned")
	n.DropPin[f.cids[1]] = true
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: fbDest(n, fbToken)})
	if err != nil || res.Stopped != nil || res.Pinned != 1 || res.Failed != 1 {
		t.Fatalf("err=%v result %+v", err, res)
	}
	if r := f.restore(f.cids[1], "filebase"); r == nil || !strings.Contains(r.Error, "does not list it as pinned") {
		t.Fatalf("record %+v", r)
	}
}

func TestFilebaseLostPinIsPinnedAgain(t *testing.T) {
	n := newFakeFilebase(t)
	f := newFolder(t, "pinned", "pinned")
	d := fbDest(n, fbToken)
	restore.Run(context.Background(), f.m, restore.Config{Dest: d})
	n.Mu.Lock()
	delete(n.Pinned, f.cids[0])
	n.Mu.Unlock()
	res, err := restore.Run(context.Background(), f.m, restore.Config{Dest: d})
	if err != nil || res.StillPinned != 1 || res.Lost != 1 || res.Pinned != 1 {
		t.Fatalf("err=%v result %+v", err, res)
	}
}

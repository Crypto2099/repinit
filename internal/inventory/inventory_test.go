package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crypto2099/repinit/internal/blockfrost"
	"github.com/crypto2099/repinit/internal/manifest"
)

// fake serves listings from a function of (listing number, page).
func fake(t *testing.T, list func(listing, page int) []string) *blockfrost.Client {
	var listing atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == 1 {
			listing.Add(1)
		}
		out := []map[string]any{}
		for _, c := range list(int(listing.Load()), page) {
			out = append(out, map[string]any{"ipfs_hash": c, "size": "10", "state": "pinned"})
		}
		json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	c := blockfrost.New("ipfsTEST")
	c.BaseURL = srv.URL
	c.Backoff = time.Millisecond
	return c
}

func cids(from, to int) []string {
	var out []string
	for i := from; i < to; i++ {
		out = append(out, fmt.Sprintf("cid%03d", i))
	}
	return out
}

func newManifest(t *testing.T) *manifest.Manifest {
	m, err := manifest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRepeatedPinTriggersRelistAndMerge(t *testing.T) {
	// The first listing repeats cid099 on page 2 and so skips cid100; the
	// second listing is clean.
	bf := fake(t, func(listing, page int) []string {
		switch page {
		case 1:
			return cids(0, 100)
		case 2:
			if listing == 1 {
				return append([]string{"cid099"}, cids(101, 200)...)
			}
			return cids(100, 200)
		}
		return nil
	})
	m := newManifest(t)
	sum, err := Run(context.Background(), bf, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Total != 200 || sum.Unstable {
		t.Fatalf("summary %+v", sum)
	}
}

func TestPersistentRepeatsAreFlagged(t *testing.T) {
	bf := fake(t, func(listing, page int) []string {
		switch page {
		case 1:
			return cids(0, 100)
		case 2:
			return append([]string{"cid099"}, cids(101, 200)...)
		}
		return nil
	})
	sum, err := Run(context.Background(), bf, newManifest(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Unstable || sum.Total != 199 {
		t.Fatalf("summary %+v", sum)
	}
}

func TestEmptyListingKeepsEarlierPins(t *testing.T) {
	m := newManifest(t)
	first := true
	bf := fake(t, func(listing, page int) []string {
		if first && page == 1 {
			return cids(0, 3)
		}
		return nil
	})
	if _, err := Run(context.Background(), bf, m, nil); err != nil {
		t.Fatal(err)
	}
	first = false
	sum, err := Run(context.Background(), bf, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.EmptyKept || sum.Gone != 0 || sum.Pinned != 3 {
		t.Fatalf("summary %+v", sum)
	}
}

func TestDroppedPinIsMarkedGone(t *testing.T) {
	m := newManifest(t)
	n := 3
	bf := fake(t, func(listing, page int) []string {
		if page == 1 {
			return cids(0, n)
		}
		return nil
	})
	Run(context.Background(), bf, m, nil)
	n = 2
	sum, _ := Run(context.Background(), bf, m, nil)
	if sum.Gone != 1 || sum.Total != 2 {
		t.Fatalf("summary %+v", sum)
	}
	m.View(func(m *manifest.Manifest) {
		if !m.Get("cid002").Gone || m.Get("cid002").State != "pinned" {
			t.Fatalf("cid002: %+v", m.Get("cid002"))
		}
	})
}

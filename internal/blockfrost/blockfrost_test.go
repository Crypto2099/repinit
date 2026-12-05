package blockfrost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

const testID = "ipfsAbCdEfGhIjKlMnOpQrStUvWxYz012345"

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := New(testID)
	c.BaseURL = srv.URL
	c.Backoff = time.Millisecond
	return c
}

func TestListAllPagesUntilEmpty(t *testing.T) {
	const total = 230
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/ipfs/pin/list" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("project_id") != testID {
			t.Errorf("project_id header missing")
		}
		if r.URL.Query().Get("order") != "asc" || r.URL.Query().Get("count") != "100" {
			t.Errorf("query %v", r.URL.Query())
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		var out []map[string]any
		for i := (page - 1) * 100; i < page*100 && i < total; i++ {
			out = append(out, map[string]any{
				"time_created": 1700000000 + i,
				"time_pinned":  1700000001 + i,
				"ipfs_hash":    fmt.Sprintf("Qm%d", i),
				"size":         strconv.Itoa(1000 + i),
				"state":        "pinned",
				"filecoin":     false,
			})
		}
		if out == nil {
			out = []map[string]any{}
		}
		json.NewEncoder(w).Encode(out)
	})
	pins, err := c.ListAll(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(pins) != total {
		t.Fatalf("got %d pins", len(pins))
	}
	if pins[229].IPFSHash != "Qm229" || pins[229].Size != 1229 || pins[0].TimePinned != 1700000001 {
		t.Fatalf("bad decode: %+v", pins[229])
	}
}

func TestStopErrorsAreNotRetried(t *testing.T) {
	for status, check := range map[int]func(error) bool{
		402: func(err error) bool { var e QuotaError; return errors.As(err, &e) },
		418: func(err error) bool { var e BannedError; return errors.As(err, &e) },
		403: func(err error) bool { var e AuthError; return errors.As(err, &e) },
	} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls atomic.Int32
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(status)
				w.Write([]byte(`{"status_code":0,"error":"x","message":"Invalid project token."}`))
			})
			_, err := c.PinList(context.Background(), 1)
			if !check(err) || !IsStop(err) {
				t.Fatalf("err = %v", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("made %d calls, want 1", calls.Load())
			}
		})
	}
}

func TestRateLimitAndServerErrorsAreRetried(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(429)
		case 2:
			w.WriteHeader(503)
		default:
			w.Write([]byte(`[]`))
		}
	})
	pins, err := c.PinList(context.Background(), 1)
	if err != nil || len(pins) != 0 || calls.Load() != 3 {
		t.Fatalf("pins=%v err=%v calls=%d", pins, err, calls.Load())
	}
}

func TestGatewayStreamsBytes(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ipfs/gateway/QmX" {
			w.WriteHeader(404)
			return
		}
		w.Write([]byte("file bytes"))
	})
	body, _, err := c.Gateway(context.Background(), "QmX")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(body)
	body.Close()
	if string(b) != "file bytes" {
		t.Fatalf("got %q", b)
	}
	if _, _, err := c.Gateway(context.Background(), "QmY"); !NotFound(err) {
		t.Fatalf("err = %v, want 404", err)
	}
}

func TestErrorsDoNotContainProjectID(t *testing.T) {
	// The server drops every connection, so the client sees transport errors.
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	})
	_, err := c.PinList(context.Background(), 1)
	if err == nil {
		t.Fatal("expected an error")
	}
	if contains(err.Error(), testID) {
		t.Fatalf("error leaks the project ID: %v", err)
	}
}

func TestLooksLikeIPFSProjectID(t *testing.T) {
	if !LooksLikeIPFSProjectID(testID) {
		t.Error("rejected a valid ID")
	}
	if LooksLikeIPFSProjectID("mainnetAbCdEfGhIjKlMnOpQrStUvWxYz0123") {
		t.Error("accepted a Cardano project ID")
	}
}

func TestQuotaResetsAtMidnightUTC(t *testing.T) {
	now := time.Date(2026, 12, 4, 23, 30, 0, 0, time.UTC)
	if got := (QuotaError{}).ResetsAt(now); !got.Equal(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("got %v", got)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestRedirectOffSiteIsRefused(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("project_id") != "" {
			leaked.Store(true)
		}
		w.Write([]byte(`[]`))
	}))
	defer other.Close()
	// 127.0.0.1 and localhost are different hosts to the client.
	otherURL := "http://localhost:" + other.URL[len("http://127.0.0.1:"):]
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, otherURL+r.URL.Path, http.StatusFound)
	})
	if _, err := c.PinList(context.Background(), 1); err == nil {
		t.Fatal("followed an off-site redirect")
	}
	if leaked.Load() {
		t.Fatal("the project ID reached another host")
	}
}

func TestLooksLikeProjectID(t *testing.T) {
	for s, want := range map[string]bool{
		"ipfsSECRETsecretSECRETsecret01234567":     true,
		"mainnetSECRETsecretSECRETsecret01234567":  true,
		" preprodAbCdEfGhIjKlMnOpQrStUvWxYz012345": true,
		"ipfsnodehomeserver01":                     false,
		"192.168.1.20:5001":                        false,
		"http://ipfsnode.local:5001":               false,
		"ipfs":                                     false,
	} {
		if got := LooksLikeProjectID(s); got != want {
			t.Errorf("LooksLikeProjectID(%q) = %v", s, got)
		}
	}
}

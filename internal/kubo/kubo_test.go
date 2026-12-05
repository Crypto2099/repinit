package kubo

import (
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestNormalizeAddr(t *testing.T) {
	for in, want := range map[string]string{
		"":                           DefaultAPI,
		"192.168.1.20:5001":          "http://192.168.1.20:5001",
		"192.168.1.20":               "http://192.168.1.20:5001",
		"http://nas.local:5001/":     "http://nas.local:5001",
		"https://ipfs.example:443":   "https://ipfs.example:443",
		"/ip4/192.168.1.20/tcp/5001": "http://192.168.1.20:5001",
		"/dns4/nas.local/tcp/5001":   "http://nas.local:5001",
		"/ip6/::1/tcp/5001":          "http://[::1]:5001",
	} {
		got, err := NormalizeAddr(in)
		if err != nil || got != want {
			t.Errorf("NormalizeAddr(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"/ip4/1.2.3.4", "/unix/tmp/sock/tcp/1"} {
		if _, err := NormalizeAddr(bad); err == nil {
			t.Errorf("NormalizeAddr(%q) accepted", bad)
		}
	}
}

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c.Idle = 2 * time.Second
	return c
}

func TestEveryCallIsPOSTWithAuth(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "Bearer s3cret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"Version":"0.39.0","Commit":"x"}`))
	})
	if _, err := c.Version(context.Background()); err == nil {
		t.Fatal("no error without the password")
	} else {
		var e *Error
		if !errors.As(err, &e) || e.Status != 401 {
			t.Fatalf("err = %v", err)
		}
	}
	c.Auth = "s3cret"
	v, err := c.Version(context.Background())
	if err != nil || v != "0.39.0" {
		t.Fatalf("v=%q err=%v", v, err)
	}
}

func TestPinAddReadsProgressStream(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/v0/pin/add" || q.Get("arg") != "QmX" || q.Get("recursive") != "true" {
			t.Errorf("unexpected request %s", r.URL)
		}
		w.Write([]byte("{\"Progress\":1}\n{\"Progress\":5}\n{\"Pins\":[\"QmX\"]}\n"))
	})
	if err := c.PinAdd(context.Background(), "QmX"); err != nil {
		t.Fatal(err)
	}
}

func TestPinAddReportsStreamError(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "X-Stream-Error")
		w.Write([]byte("{\"Progress\":1}\n"))
		w.Header().Set("X-Stream-Error", "context canceled")
	})
	if err := c.PinAdd(context.Background(), "QmX"); err == nil {
		t.Fatal("stream error not reported")
	}
}

// Kubo repeats the same progress count every 500 ms while it searches, so a
// stalled pin is not a silent one.
func TestPinAddGivesUpWhenStalled(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-tick.C:
				w.Write([]byte("{\"Progress\":3}\n"))
				w.(http.Flusher).Flush()
			}
		}
	})
	c.Idle = 200 * time.Millisecond
	start := time.Now()
	if err := c.PinAdd(context.Background(), "QmX"); err == nil {
		t.Fatal("no error from a stalled pin")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("idle timeout did not fire")
	}
}

func TestPinAddKeepsGoingWhileProgressRises(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		for i := 1; i <= 10; i++ {
			w.Write([]byte(`{"Progress":` + strconv.Itoa(i) + "}\n"))
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
		w.Write([]byte(`{"Pins":["QmX"]}` + "\n"))
	})
	c.Idle = 200 * time.Millisecond // shorter than the whole pin, longer than a step
	if err := c.PinAdd(context.Background(), "QmX"); err != nil {
		t.Fatal(err)
	}
}

func TestAuthHeaderForms(t *testing.T) {
	for in, want := range map[string]string{
		"":                "",
		"tok":             "Bearer tok",
		"bearer:tok":      "Bearer tok",
		"basic:user:pass": "Basic dXNlcjpwYXNz",
	} {
		if got := authHeader(in); got != want {
			t.Errorf("authHeader(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDagImportSendsMultipartAndPinsRoots(t *testing.T) {
	car := filepath.Join(t.TempDir(), "x.car")
	os.WriteFile(car, []byte("car bytes"), 0o644)
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("pin-roots") != "true" {
			t.Errorf("pin-roots not set: %s", r.URL)
		}
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			t.Fatal(err)
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		p, err := mr.NextPart()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(p)
		if string(b) != "car bytes" {
			t.Errorf("uploaded %q", b)
		}
		w.Write([]byte(`{"Root":{"Cid":{"/":"bafyroot"},"PinErrorMsg":""}}` + "\n"))
	})
	roots, err := c.DagImport(context.Background(), car)
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 1 || roots[0].CID != "bafyroot" || roots[0].PinError != "" {
		t.Fatalf("roots %+v", roots)
	}
}

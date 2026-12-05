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
	"strings"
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

func TestIDReturnsPeerID(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v0/id" {
			t.Errorf("unexpected request %s", r.URL)
		}
		w.Write([]byte(`{"ID":"12D3KooWPeer","PublicKey":"x","Addresses":[]}`))
	})
	id, err := c.ID(context.Background())
	if err != nil || id != "12D3KooWPeer" {
		t.Fatalf("id=%q err=%v", id, err)
	}
}

// Kubo answers pin/ls for a CID that is not pinned with HTTP 500, which is
// an answer, not a failure.
func TestPinCheck(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("type") != "recursive" {
			t.Errorf("pin/ls without type=recursive: %s", r.URL)
		}
		switch q.Get("arg") {
		case "QmPinned":
			w.Write([]byte(`{"Keys":{"QmPinned":{"Type":"recursive","Name":""}}}`))
		case "QmNot":
			w.WriteHeader(500)
			w.Write([]byte(`{"Message":"path '/ipfs/QmNot' is not pinned","Code":0,"Type":"error"}`))
		default:
			w.WriteHeader(500)
			w.Write([]byte(`{"Message":"repo is locked","Code":0,"Type":"error"}`))
		}
	})
	for cid, want := range map[string]bool{"QmPinned": true, "QmNot": false} {
		got, err := c.PinCheck(context.Background(), cid)
		if err != nil || got != want {
			t.Errorf("PinCheck(%s) = %v, %v", cid, got, err)
		}
	}
	if _, err := c.PinCheck(context.Background(), "QmOther"); err == nil {
		t.Error("a node error was taken as an answer")
	}
}

func TestDagExportLocalStaysOffline(t *testing.T) {
	var offline []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		offline = append(offline, r.URL.Query().Get("offline"))
		w.Write([]byte("car"))
	})
	for _, local := range []bool{true, false} {
		body, err := c.DagExport(context.Background(), "QmX", local)
		if err != nil {
			t.Fatal(err)
		}
		io.ReadAll(body)
		body.Close()
	}
	if len(offline) != 2 || offline[0] != "true" || offline[1] != "" {
		t.Fatalf("offline params %q", offline)
	}
}

func TestUnreachableNodeIsMarked(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	c, _ := New(srv.URL)
	_, err := c.Version(context.Background())
	if !errors.Is(err, ErrUnreachable) {
		t.Fatalf("err = %v", err)
	}
}

// slowLink is a transport that reads the request body at a fixed slow pace,
// as a slow network would, and gives up when the request is cancelled. It
// answers like dag/import once the whole body is in.
type slowLink struct {
	chunk int
	pause time.Duration
}

func (l slowLink) RoundTrip(r *http.Request) (*http.Response, error) {
	buf := make([]byte, l.chunk)
	for {
		_, err := r.Body.Read(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(l.pause):
		}
	}
	body := `{"Root":{"Cid":{"/":"bafyroot"},"PinErrorMsg":""}}` + "\n"
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// Kubo answers dag/import only after the whole upload is in. An upload that
// takes longer than the idle timeout but keeps moving must not time out.
func TestDagImportSlowUploadIsProgress(t *testing.T) {
	car := filepath.Join(t.TempDir(), "x.car")
	os.WriteFile(car, make([]byte, 512<<10), 0o644)
	c, _ := New("127.0.0.1:1")
	// 32 reads of 16 KiB, 15 ms apart: about 480 ms in all.
	c.HTTP = &http.Client{Transport: slowLink{chunk: 16 << 10, pause: 15 * time.Millisecond}}
	c.Idle = 150 * time.Millisecond
	start := time.Now()
	roots, err := c.DagImport(context.Background(), car)
	if err != nil || len(roots) != 1 {
		t.Fatalf("roots %v err %v after %s", roots, err, time.Since(start))
	}
	if time.Since(start) < 2*c.Idle {
		t.Fatalf("upload took only %s; the test no longer shows anything", time.Since(start))
	}
}

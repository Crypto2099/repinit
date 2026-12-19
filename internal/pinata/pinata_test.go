package pinata

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

var testJWT = func() string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		enc([]byte(`{"userInformation":{"id":"5f0c3d1e-aaaa-bbbb-cccc-1234567890ab","email":"owner@example.com"},"scopedKeySecret":"fedcba9876543210fedcba9876543210"}`)) +
		"." + enc([]byte("a signature that is not a real one"))
}()

func serve(t *testing.T, h http.HandlerFunc) (*Client, *httptest.Server) {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := New(srv.URL, srv.URL, testJWT, 0)
	c.Idle = 5 * time.Second
	return c, srv
}

func TestErrorsNeverCarryTheJWT(t *testing.T) {
	c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"reason":"BAD","details":"you sent `+r.Header.Get("Authorization")+` for owner@example.com fedcba9876543210fedcba9876543210‮"}}`)
	})
	_, _, err := c.ListPage(context.Background(), "", "")
	var e *Error
	if !errors.As(err, &e) || e.Status != 400 || e.Reason != "BAD" {
		t.Fatalf("%v", err)
	}
	for _, s := range append(strings.Split(testJWT, "."), testJWT, "owner@example.com", "fedcba9876543210fedcba9876543210", "‮") {
		if strings.Contains(err.Error(), s) {
			t.Fatalf("the error holds %q: %v", s, err)
		}
	}
	if !strings.Contains(err.Error(), "<redacted>") {
		t.Fatalf("%v", err)
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var sawJWT bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawJWT = r.Header.Get("Authorization") != ""
	}))
	defer other.Close()
	c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v3/files/public", http.StatusFound)
	})
	_, _, err := c.ListPage(context.Background(), "", "")
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusFound || sawJWT {
		t.Fatalf("%v, JWT sent on: %v", err, sawJWT)
	}
}

func TestTheGatewayGetsNoJWT(t *testing.T) {
	c, srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		io.WriteString(w, "bytes")
	})
	body, err := c.Read(context.Background(), srv.URL, "bafkreitest")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if b, _ := io.ReadAll(body); string(b) != "bytes" {
		t.Fatalf("%q", b)
	}
}

func TestGatewayAnswers(t *testing.T) {
	status := http.StatusForbidden
	text := "The owner of this gateway does not have this content pinned to their Pinata account. In order to view this content, please reach out to the owner. - ERR_ID:00006"
	c, srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain;charset=UTF-8")
		w.WriteHeader(status)
		io.WriteString(w, text)
	})
	_, err := c.Read(context.Background(), srv.URL, "bafkreitest")
	if !NotInAccount(err) || GatewayRefused(err) || Refused(err) {
		t.Fatalf("%v", err)
	}
	status, text = http.StatusUnauthorized, "access key needed"
	_, err = c.Read(context.Background(), srv.URL, "bafkreitest")
	if NotInAccount(err) || !GatewayRefused(err) || Refused(err) {
		t.Fatalf("%v", err)
	}
}

func TestErrorKinds(t *testing.T) {
	cases := []struct {
		status          int
		body            string
		refused, scope  bool
		busy            bool
		reason, message string
	}{
		{401, `{"error":"not authenticated"}`, true, false, false, "", "not authenticated"},
		{401, `{"error":{"reason":"INVALID_CREDENTIALS","details":"token signature is invalid: signature is invalid"}}`, true, false, false, "INVALID_CREDENTIALS", "token signature is invalid"},
		{403, `{"error":{"reason":"NO_SCOPES_FOUND","details":"This key does not have the required scopes associated with it"}}`, true, true, false, "NO_SCOPES_FOUND", "required scopes"},
		{429, `{"error":"slow down"}`, false, false, true, "", "slow down"},
		{503, `<html>down</html>`, false, false, true, "", "<html>down</html>"},
		{400, `{"message":"bad"}`, false, false, false, "", "bad"},
	}
	for _, tc := range cases {
		c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		})
		_, err := c.Gateways(context.Background())
		var e *Error
		if !errors.As(err, &e) || Refused(err) != tc.refused || NoScope(err) != tc.scope || Busy(err) != tc.busy ||
			e.Reason != tc.reason || !strings.Contains(e.Message, tc.message) || e.RetryAfter != 7*time.Second {
			t.Errorf("%d %s: %#v", tc.status, tc.body, err)
		}
	}
}

func TestUnreachable(t *testing.T) {
	c, srv := serve(t, func(http.ResponseWriter, *http.Request) {})
	srv.Close()
	if _, _, err := c.ListPage(context.Background(), "", ""); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("%v", err)
	}
}

func TestListPageReadsTheObservedAnswers(t *testing.T) {
	c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v3/files/public" || r.Header.Get("Authorization") != "Bearer "+testJWT {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.URL.Query().Get("pageToken") {
		case "":
			if r.URL.Query().Get("cid") != "QmTest" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			io.WriteString(w, `{"data":{"files":[{"id":"01a25d11-0001-7000-8000-000000000001","name":"QmTest","cid":"QmTest","size":80,"number_of_files":1,"mime_type":"text/plain","group_id":null,"keyvalues":{},"created_at":"2026-12-09T23:08:49.812Z","expires_at":null}],"next_page_token":"MjAyNi0xMi0wOVQyMzowODo0OS44MTIrMDA6MDB8MDFhMjVkMTE="}}`)
		default:
			io.WriteString(w, `{"data":{"files":[],"next_page_token":null}}`)
		}
	})
	files, next, err := c.ListPage(context.Background(), "QmTest", "")
	if err != nil || len(files) != 1 || files[0].Size != 80 || files[0].CID != "QmTest" || next == "" {
		t.Fatalf("%+v %q %v", files, next, err)
	}
	files, next, err = c.ListPage(context.Background(), "QmTest", next)
	if err != nil || len(files) != 0 || next != "" {
		t.Fatalf("%+v %q %v", files, next, err)
	}
}

func TestUploadSendsTheProfileAndReadsTheAnswer(t *testing.T) {
	var got map[string]string
	var length int64
	answer := `{"data":{"id":"01a25d11-0001-7000-8000-000000000001","user_id":"u","cid":"QmTest","cid_version":"v0","network":"public","name":"QmTest","size":80,"number_of_files":1,"mime_type":"text/plain; charset=UTF-8","vectorized":false,"created_at":"x","updated_at":"x"}}`
	c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		length = r.ContentLength
		mr, err := r.MultipartReader()
		if err != nil {
			w.WriteHeader(400)
			return
		}
		got = map[string]string{}
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(p)
			got[p.FormName()] = string(b)
			if p.FormName() == "file" {
				got["type"] = p.Header.Get("Content-Type")
				got["filename"] = p.FileName()
			}
		}
		io.WriteString(w, answer)
	})
	up, err := c.Upload(context.Background(), "QmTest", "v0", "text/plain", strings.NewReader("hello world and more"), 11)
	if err != nil || up.ID == "" || up.CID != "QmTest" || up.Duplicate != nil || up.Size != 80 {
		t.Fatalf("%+v %v", up, err)
	}
	if got["file"] != "hello world" || got["cid_version"] != "v0" || got["network"] != "public" || got["name"] != "QmTest" ||
		got["type"] != "text/plain" || got["filename"] != "QmTest" || length <= 11 {
		t.Fatalf("%v, length %d", got, length)
	}
	answer = strings.Replace(answer, `"updated_at":"x"`, `"updated_at":"x","is_duplicate":true`, 1)
	up, err = c.Upload(context.Background(), "QmTest", "v0", "text/plain", strings.NewReader("hello world"), 11)
	if err != nil || up.Duplicate == nil || !*up.Duplicate {
		t.Fatalf("%+v %v", up, err)
	}
	answer = `{"data":{}}`
	if _, err := c.Upload(context.Background(), "QmTest", "v0", "text/plain", strings.NewReader("hello world"), 11); !errors.Is(err, ErrUploadAnswer) {
		t.Fatalf("%v", err)
	}
}

func TestGateways(t *testing.T) {
	c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":{"count":1,"rows":[{"id":"fb4039ac","created_at":"x","domain":"indigo-gentle-toucan-830","restrict":true,"custom_domains":[]}]}}`)
	})
	gws, err := c.Gateways(context.Background())
	if err != nil || len(gws) != 1 {
		t.Fatalf("%+v %v", gws, err)
	}
	base, err := c.GatewayBaseFor(gws[0].Domain)
	if err != nil || base != "https://indigo-gentle-toucan-830.mypinata.cloud" {
		t.Fatalf("%q %v", base, err)
	}
	if _, err := c.GatewayBaseFor("evil.example/path?x"); err == nil {
		t.Fatal("a domain that is not a host name was accepted")
	}
	if _, err := c.GatewayBaseFor(testJWT); err == nil {
		t.Fatal("a JWT was accepted as a gateway")
	}
	c.GatewayBase = "http://127.0.0.1:1/"
	if base, _ := c.GatewayBaseFor("anything"); base != "http://127.0.0.1:1" {
		t.Fatalf("%q", base)
	}
}

func TestDeleteNeedsAnID(t *testing.T) {
	var paths []string
	c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		io.WriteString(w, `{"data":null}`)
	})
	if err := c.Delete(context.Background(), "../gateways"); err == nil {
		t.Fatal("a path was taken for an id")
	}
	if err := c.Delete(context.Background(), "01a25d11-0001-7000-8000-000000000001"); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0] != "DELETE /v3/files/public/01a25d11-0001-7000-8000-000000000001" {
		t.Fatalf("%v", paths)
	}
}

func TestLooksLikeJWT(t *testing.T) {
	for s, want := range map[string]bool{
		testJWT:                                true,
		"  " + testJWT + "\n":                  true,
		"mainnetAbCdEfGhIjKlMnOpQrStUvWxYz012": false,
		"7c1f0d1c2b3a49e8b7a6":                 false,
		"8d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6": false,
		"a..c":     false,
		"a.b.c.d":  false,
		"a.b c.d":  false,
		"a.b.c":    true,
		"a.b+/.c=": false,
	} {
		if LooksLikeJWT(s) != want {
			t.Errorf("LooksLikeJWT(%q) = %v", s, !want)
		}
	}
}

func TestPaceIsSharedByEveryHost(t *testing.T) {
	var mu sync.Mutex
	var at []time.Time
	h := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		at = append(at, time.Now())
		mu.Unlock()
		io.WriteString(w, `{"data":{"files":[],"next_page_token":null,"rows":[]}}`)
	}
	api := httptest.NewServer(http.HandlerFunc(h))
	defer api.Close()
	gw := httptest.NewServer(http.HandlerFunc(h))
	defer gw.Close()
	c := New(api.URL, api.URL, testJWT, 40*time.Millisecond)
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch i % 3 {
			case 0:
				c.ListPage(context.Background(), "", "")
			case 1:
				c.Gateways(context.Background())
			default:
				if b, err := c.Read(context.Background(), gw.URL, "x"); err == nil {
					b.Close()
				}
			}
		}()
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if len(at) != 6 {
		t.Fatalf("%d requests", len(at))
	}
	first, last := at[0], at[0]
	for _, x := range at {
		first, last = minTime(first, x), maxTime(last, x)
	}
	if last.Sub(first) < 5*30*time.Millisecond {
		t.Fatalf("six requests in %s", last.Sub(first))
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// An answer that echoes the JWT with an invisible character inside it is
// cleaned before secrets are removed, so the character cannot hide the
// JWT from the removal and the cleaning join it again.
func TestErrorsAreCleanedBeforeSecretsAreRemoved(t *testing.T) {
	parts := strings.Split(testJWT, ".")
	mid := len(parts[1]) / 2
	split := parts[0] + "." + parts[1][:mid] + "​" + parts[1][mid:] + "." + parts[2]
	c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"bad token `+split+`"}`)
	})
	_, _, err := c.ListPage(context.Background(), "", "")
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("%v", err)
	}
	for _, s := range append(parts, testJWT, "owner@example.com") {
		if strings.Contains(e.Message, s) || strings.Contains(err.Error(), s) {
			t.Fatalf("the error holds %q: %v", s, err)
		}
	}
}

// Text is cut to length only after secrets are removed, so a JWT near the
// cut is not left half there.
func TestErrorsAreCutAfterSecretsAreRemoved(t *testing.T) {
	// Each length of padding puts the cut at another point in the JWT,
	// some of which leave less of it than the shortest stretch removed
	// on its own.
	for pad := 270; pad < 300; pad++ {
		c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"`+strings.Repeat("x", pad)+` `+testJWT+`"}`)
		})
		_, _, err := c.ListPage(context.Background(), "", "")
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("%v", err)
		}
		for _, part := range strings.Split(testJWT, ".") {
			if strings.Contains(e.Message, part[:6]) {
				t.Fatalf("padding %d: message %q holds the start of %q", pad, e.Message, part)
			}
		}
	}
}

// A JWT echoed in pieces, split by a separator that cleaning keeps, turns
// into a space or leaves alone, loses every piece long enough to matter.
func TestErrorsLoseEveryPieceOfASplitSecret(t *testing.T) {
	parts := strings.Split(testJWT, ".")
	for _, sep := range []string{" ", "\n", "\u2028", "\u200b", "%2E", "\t"} {
		t.Run(sep, func(t *testing.T) {
			mid := len(parts[1]) / 2
			split := parts[0] + "." + parts[1][:mid] + sep + parts[1][mid:] + "." + parts[2]
			c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":"bad token `+split+`"}`)
			})
			_, _, err := c.ListPage(context.Background(), "", "")
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("%v", err)
			}
			for _, text := range []string{e.Message, err.Error()} {
				for i := 0; i+12 <= len(testJWT); i++ {
					if strings.Contains(text, testJWT[i:i+12]) {
						t.Fatalf("%q holds %q of the JWT", text, testJWT[i:i+12])
					}
				}
			}
			if !strings.Contains(e.Message, "bad token") {
				t.Fatalf("message %q lost its own words", e.Message)
			}
		})
	}
	// Cut into pieces of 15 characters, every piece is still removed.
	var pieces []string
	for i := 0; i < len(testJWT); i += 15 {
		pieces = append(pieces, testJWT[i:min(i+15, len(testJWT))])
	}
	c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"bad token `+strings.Join(pieces, " ")+`"}`)
	})
	_, _, err := c.ListPage(context.Background(), "", "")
	for _, p := range pieces {
		if len(p) >= 12 && strings.Contains(err.Error(), p) {
			t.Fatalf("%q holds the piece %q", err, p)
		}
	}
}

// The upload answer's name, creation time and Date header are read as the
// live answers gave them.
func TestUploadReadsNameCreationTimeAndDate(t *testing.T) {
	answer := `{"data":{"id":"01a25d11-123b-7656-97e9-72af37fcb3b8","user_id":"u","cid":"QmZuzqnEtY8tZbqLAvJRP5QdxAkJ9QypmdqshG7YLMz9df","cid_version":"v0","network":"public","name":"QmZuzqnEtY8tZbqLAvJRP5QdxAkJ9QypmdqshG7YLMz9df","size":80,"number_of_files":1,"mime_type":"text/plain; charset=UTF-8","vectorized":false,"streamable":false,"created_at":"2026-12-09T23:08:49.812Z","updated_at":"2026-12-09T23:08:49.812Z"}}`
	c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Date", "Wed, 09 Dec 2026 23:08:50 GMT")
		io.WriteString(w, answer)
	})
	up, err := c.Upload(context.Background(), "QmZuzqnEtY8tZbqLAvJRP5QdxAkJ9QypmdqshG7YLMz9df", "v0", "text/plain", strings.NewReader("x"), 1)
	if err != nil {
		t.Fatal(err)
	}
	if up.Name != "QmZuzqnEtY8tZbqLAvJRP5QdxAkJ9QypmdqshG7YLMz9df" ||
		!up.Created.Equal(time.Date(2026, 12, 9, 23, 8, 49, 812_000_000, time.UTC)) ||
		!up.Date.Equal(time.Date(2026, 12, 9, 23, 8, 50, 0, time.UTC)) {
		t.Fatalf("%+v", up)
	}
}

// The default pace stays under the free plan's 60 requests a minute.
func TestDefaultPaceLeavesAMargin(t *testing.T) {
	if perMinute := time.Minute / DefaultPace; perMinute >= 60 {
		t.Fatalf("%d requests a minute", perMinute)
	}
}

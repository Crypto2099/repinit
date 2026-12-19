//go:build live

package restore_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs"
	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/testutil"
)

// The fake's JWT and gateway key. The JWT's payload holds an email and a
// secret, as a real Pinata JWT does.
const (
	fakeToken      = "eyJhbGciOiJIUzI1NiJ9.eyJ1c2VySW5mb3JtYXRpb24iOnsiZW1haWwiOiJvd25lckBleGFtcGxlLm9yZyJ9LCJzY29wZWRLZXlTZWNyZXQiOiJmYWtlLXNlY3JldC0wMTIzNDU2Nzg5YWJjZGVmIn0.kX9vT2qLm8RzW4nB7cYd1HsJ0fPa6UeG3tQwVxNyZ5o"
	fakeGatewayKey = "fake-gateway-key-0123456789"
)

// runFake runs the live check against f with short timings, and returns
// every line the run logged or reported as an error.
func runFake(t testing.TB, f *fakePinata, dir, fbLog string) string {
	srv := httptest.NewServer(f)
	defer srv.Close()
	var out strings.Builder
	runPinataLive(t, pinataLiveConfig{
		token: fakeToken, dir: dir,
		api: srv.URL, uploads: srv.URL,
		gateway: srv.URL, gatewayKey: fakeGatewayKey,
		filebaseLog: fbLog,
		observe:     func(s string) { out.WriteString(s + "\n") },
		pace:        time.Millisecond, pollEvery: 5 * time.Millisecond, pollFor: 2 * time.Second,
		unknownWait: 2 * time.Second, total: time.Minute,
	})
	return out.String()
}

// TestPinataLiveFake runs the Pinata live check against a fake Pinata, to
// show the run's own logic works before it meets a real account: what it
// uploads, what it keeps, and when it deletes. The fake's answers follow
// the shapes in Pinata's API reference, but it is not evidence of what
// Pinata does.
func TestPinataLiveFake(t *testing.T) {
	heldBefore := func(f *fakePinata, picked []byte) {
		c := testutil.ImportFile(t, f.dag, picked, testutil.KuboCIDv1)
		f.files = append(f.files, fakeFile{id: "01900000-0000-7000-8000-000000000001", cid: c.String(), name: "older"})
	}
	// filterAfterPaging fills the first page of the account with files
	// under another CID and makes the list filter each page after cutting
	// it, so the first page of any filtered list is empty.
	filterAfterPaging := func(f *fakePinata) {
		c := testutil.ImportFile(t, f.dag, []byte("an older file under another CID"), testutil.KuboCIDv1)
		for i := range fakeFilterPageSize {
			f.files = append(f.files, fakeFile{id: fmt.Sprintf("01800000-0000-7000-8000-%012d", i+1), cid: c.String(), name: "filler"})
		}
		f.listMode = "filter-after-paging"
	}
	cases := map[string]struct {
		setup      func(f *fakePinata, picked []byte)
		wantDelete bool
		wantKept   int      // CIDv0 files in the account at the end
		wantWhy    string   // in the line that leaves the upload, when the delete is refused
		wantLog    []string // anywhere in the log
		check      func(t *testing.T, f *fakePinata)
	}{
		// Cursor tokens, the fake's default: each page with files gives a
		// token, and the walk ends at an empty page.
		"the mismatched upload is deleted": {wantDelete: true, wantKept: 4, check: func(t *testing.T, f *fakePinata) {
			if f.pageRequests == 0 {
				t.Fatal("no list followed a next_page_token")
			}
		}},
		"the delete happens with empty page tokens": {wantDelete: true, wantKept: 4, setup: func(f *fakePinata, _ []byte) {
			f.listMode = "empty-tokens"
		}, check: func(t *testing.T, f *fakePinata) {
			if f.pageRequests != 0 {
				t.Fatalf("%d page requests with no token given", f.pageRequests)
			}
		}},
		"the isDuplicate spelling is read": {wantDelete: true, wantKept: 4, setup: func(f *fakePinata, _ []byte) {
			f.dupField = "isDuplicate"
		}},
		"the delete happens when every answer carries is_duplicate": {wantDelete: true, wantKept: 4, setup: func(f *fakePinata, _ []byte) {
			f.dupField = "is_duplicate"
		}},
		"not deleted when the cursor never ends": {wantKept: 4, wantWhy: "kept uploads were found by their own complete list",
			wantLog: []string{"page 5 still gives a next_page_token, and more than 5 pages are not walked"},
			setup:   func(f *fakePinata, _ []byte) { f.listMode = "endless" },
			check: func(t *testing.T, f *fakePinata) {
				if f.maxPage != maxListPages {
					t.Fatalf("a list walked %d pages, want %d", f.maxPage, maxListPages)
				}
			}},
		"not deleted when a page token repeats": {wantKept: 4, wantWhy: "kept uploads were found by their own complete list",
			wantLog: []string{"page 2 gives a next_page_token already used"},
			setup:   func(f *fakePinata, _ []byte) { f.listMode = "repeat-token" }},
		"not deleted when other CIDs appear only on a second page": {wantKept: 4, wantWhy: "kept uploads were found by their own complete list",
			wantLog: []string{"1 listed files carry other CIDs"},
			setup:   func(f *fakePinata, _ []byte) { f.listMode = "other-on-page-2" }},
		"not deleted when the account held the CID before": {wantKept: 4, setup: heldBefore},
		"not deleted when the answer calls it a duplicate": {wantKept: 4, wantWhy: "the answer calls it a duplicate", setup: func(f *fakePinata, _ []byte) {
			f.alwaysDuplicate = true
		}},
		// No answer carries the flag, a duplicate's included, so only the
		// ids and the lists tell a new file from an old one.
		"the delete happens when no answer carries a duplicate flag": {wantDelete: true, wantKept: 4,
			wantLog: []string{"no duplicate flag in the answer; for comparison only: created_at 20", "account totals before pin_count", "after pin_count"},
			setup:   func(f *fakePinata, _ []byte) { f.dupField = "-" }},
		"the list alone stops it when no answer carries a duplicate flag": {wantKept: 5, wantWhy: "the account held this CID before the upload", setup: func(f *fakePinata, picked []byte) {
			heldBefore(f, picked)
			f.newEveryUpload = true
			f.dupField = "-"
		}},
		// Pinata's free plan refused pin by CID this way in the live run of
		// 2026-12-09. The run records it and goes on to the gateway; a stop
		// would fail the subtest through the run's own error.
		"a plan without pin by CID does not stop the run": {wantDelete: true, wantKept: 3,
			wantLog: []string{
				"pin by CID: not offered on this account's plan; the run goes on",
				"pin by CID is not offered on this account's plan: HTTP 403",
				"not checked further: the plan does not offer pin by CID",
				"gateway: reading back through",
				", car, no gateway key: ",
				"no 429 or plan-limit answer seen",
			},
			setup: func(f *fakePinata, _ []byte) { f.pinPlanRefused = true }},
		// Every upload makes a new file and says it is not a duplicate, so
		// only the list before the upload can stop the delete.
		"the list alone stops it when the account held the CID": {wantKept: 5, wantWhy: "the account held this CID before the upload", setup: func(f *fakePinata, picked []byte) {
			heldBefore(f, picked)
			f.newEveryUpload = true
		}},
		// The list cuts the account's files into pages before it filters
		// them, so a page can be empty and still give a token, and the
		// file the account already held sits on a later page.
		"the delete happens when the list filters after paging": {wantDelete: true, wantKept: 4, setup: func(f *fakePinata, _ []byte) {
			filterAfterPaging(f)
		}},
		"the list alone stops it when the list filters after paging": {wantKept: 5, wantWhy: "the account held this CID before the upload", setup: func(f *fakePinata, picked []byte) {
			filterAfterPaging(f)
			heldBefore(f, picked)
			f.newEveryUpload = true
		}},
		"not deleted when the list ignores its filter": {wantKept: 3, wantWhy: "kept uploads were found by their own complete list", setup: func(f *fakePinata, _ []byte) {
			f.ignoreFilter = true
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir, smallest, fbLog := fakeBackupFolder(t)
			f := newFakePinata(t, fakeToken)
			if tc.setup != nil {
				tc.setup(f, smallest)
			}
			log := runFake(t, f, dir, fbLog)

			f.mu.Lock()
			defer f.mu.Unlock()
			if tc.wantDelete != (len(f.deleted) == 1) || len(f.deleted) > 1 {
				t.Fatalf("deleted %v, want a delete: %v", f.deleted, tc.wantDelete)
			}
			for _, id := range f.deleted {
				if !strings.HasPrefix(f.deletedName[id], deleteMeName) || strings.HasPrefix(f.deletedCID[id], "Qm") {
					t.Fatalf("deleted %s, named %q, which carried %q", id, f.deletedName[id], f.deletedCID[id])
				}
			}
			if tc.wantWhy != "" {
				left := ""
				for _, l := range strings.Split(log, "\n") {
					if strings.Contains(l, "LEFT in the account: ") {
						left = l
					}
				}
				if !strings.Contains(left, tc.wantWhy) {
					t.Fatalf("the refused delete %q does not give the reason %q", left, tc.wantWhy)
				}
				if !strings.Contains(log, "For the owner to check in the Pinata console:\n   - file id ") {
					t.Fatal("the refused delete is not in the closing list for the owner")
				}
			}
			for _, w := range tc.wantLog {
				if !strings.Contains(log, w) {
					t.Fatalf("the log does not contain %q", w)
				}
			}
			if tc.check != nil {
				tc.check(t, f)
			}
			kept := 0
			for _, ff := range f.files {
				if strings.HasPrefix(ff.cid, "Qm") {
					kept++
				}
			}
			if kept != tc.wantKept {
				t.Fatalf("the account holds %d CIDv0 files, want %d: %+v", kept, tc.wantKept, f.files)
			}
			if !f.sawGatewayKey {
				t.Fatal("the gateway key was never sent")
			}
			if f.sawJWTAtGateway {
				t.Fatal("the JWT was sent to the gateway")
			}
		})
	}
}

// TestPinataLiveFakeStopsNearTheLimits shows the run uploads nothing when
// the account's totals are close to the free plan's limits.
func TestPinataLiveFakeStopsNearTheLimits(t *testing.T) {
	for name, totals := range map[string][2]int{
		"files": {freeFiles - roomFiles + 1, 0},
		"bytes": {0, freeBytes - roomBytes + 1},
	} {
		t.Run(name, func(t *testing.T) {
			dir, _, fbLog := fakeBackupFolder(t)
			f := newFakePinata(t, fakeToken)
			f.totals = &totals
			// The run reports the stop as a test error, which is what the
			// owner should see; it is recorded and checked here instead.
			rt := &recordT{TB: t}
			log := runFake(rt, f, dir, fbLog)
			if len(rt.errors) != 1 || !strings.Contains(rt.errors[0], "so nothing was uploaded") || !strings.Contains(log, "so nothing was uploaded") {
				t.Fatalf("the run did not stop near the limits: %q", rt.errors)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.uploads != 0 {
				t.Fatalf("%d uploads near the limits", f.uploads)
			}
		})
	}
}

// recordT records the errors a run reports instead of failing the test.
type recordT struct {
	testing.TB
	errors []string
}

func (r *recordT) Error(a ...any) { r.errors = append(r.errors, fmt.Sprint(a...)) }

func (r *recordT) Errorf(format string, a ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, a...))
}

// TestPinataLiveFakeEcho runs the whole live check against a fake that
// echoes the JWT and the gateway key back in answer bodies, in error
// answers and in a redirect, and checks that neither, nor the JWT's
// payload or signature, reaches any output. The run goes in a child
// process, so its output is captured exactly as go test prints it.
func TestPinataLiveFakeEcho(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestPinataLiveFakeEchoChild$", "-test.v", "-test.count=1", "-test.timeout=3m")
	cmd.Env = append(os.Environ(), "REPINIT_PINATA_ECHO_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the child run failed: %v\n%s", err, out)
	}
	if !bytes.Contains(out, []byte("SUMMARY of the unverified items")) || !bytes.Contains(out, []byte("ECHOED ")) {
		t.Fatalf("the child run did not finish:\n%s", out)
	}
	if n := bytes.Count(out, []byte("<redacted>")); n < 5 {
		t.Fatalf("only %d redactions; the fake's echoes did not reach the log", n)
	}
	if bytes.Contains(out, []byte(fakeToken)) {
		t.Fatal("the JWT appears in the output")
	}
	// The JWT's header part is the same for every JWT signed the same way,
	// the made-up one included, so only its other parts are secret.
	parts := strings.Split(fakeToken, ".")
	for name, secret := range map[string]string{
		"the JWT's payload": parts[1], "the JWT's signature": parts[2], "the gateway key": fakeGatewayKey,
	} {
		for i := 0; i+16 <= len(secret); i++ {
			if bytes.Contains(out, []byte(secret[i:i+16])) {
				t.Fatalf("%s appears in the output: %q", name, secret[i:i+16])
			}
		}
	}
}

// TestPinataLiveFakeEchoChild is the child process of TestPinataLiveFakeEcho.
func TestPinataLiveFakeEchoChild(t *testing.T) {
	if os.Getenv("REPINIT_PINATA_ECHO_CHILD") != "1" {
		t.Skip("run by TestPinataLiveFakeEcho")
	}
	dir, _, fbLog := fakeBackupFolder(t)
	f := newFakePinata(t, fakeToken)
	f.echo = true
	runFake(t, f, dir, fbLog)
	f.mu.Lock()
	defer f.mu.Unlock()
	// Counted here, and named without a secret, so the parent can tell
	// the echoes happened.
	t.Logf("ECHOED %d times", f.echoed)
}

// TestPinataLiveHelpers covers the live check's pure pieces.
func TestPinataLiveHelpers(t *testing.T) {
	t.Run("redaction", func(t *testing.T) {
		payload := base64.RawURLEncoding.EncodeToString([]byte(`{"userInformation":{"id":"d4ea5a38-4e0a-4126-8fd4-7534d258a995","email":"a@b.example"},"scopedKeyKey":"6270c5f4ed520756d498","scopedKeySecret":"0123456789abcdef0123456789abcdef","iat":1}`))
		token := "eyJhbGciOiJIUzI1NiJ9." + payload + ".c2lnbmF0dXJlLXBhcnQtb2YtdGhlLXRva2Vu"
		r := &liveRun{secrets: secretsFrom(token, "gw-key-abcdefgh")}
		for _, s := range []string{
			token,
			"c2lnbmF0dXJlLXBhcnQtb2YtdGhlLXRva2Vu",
			payload,
			"0123456789abcdef0123456789abcdef",
			"6270c5f4ed520756d498",
			"a@b.example",
			"d4ea5a38-4e0a-4126-8fd4-7534d258a995",
			"gw-key-abcdefgh",
		} {
			got := r.redact("before " + s + " after")
			if strings.Contains(got, s) || got != "before <redacted> after" {
				t.Errorf("redact left %q in %q", s, got)
			}
		}
		if got := tokenShape(token); strings.Contains(got, "0123") || !strings.Contains(got, "scopedKeySecret") {
			t.Errorf("tokenShape = %q", got)
		}
		// A secret that straddles the points where the log cuts bodies is
		// removed whole before the cut.
		for _, at := range []int{140, 150, 680, 690} {
			body := []byte(strings.Repeat("x", at) + " " + token + " " + payload)
			for _, got := range []string{r.short(answer{status: 500, body: body}), r.showBody(body)} {
				for i := 0; i+12 <= len(payload); i++ {
					if strings.Contains(got, payload[i:i+12]) {
						t.Fatalf("part of the payload survives at %d: %q", at, got)
					}
				}
			}
		}
	})
	t.Run("scrub", func(t *testing.T) {
		body := []byte(`{"data":{"rows":[{"domain":"x","settings":{"restriction_policies":{"accessTokens":[{"id":"1","value":"SECRET-TOKEN"}]}}}]}}`)
		if got := renderBody(body); strings.Contains(got, "SECRET-TOKEN") || !strings.Contains(got, `"domain":"x"`) {
			t.Errorf("renderBody = %s", got)
		}
		plain := []byte(`{"data":{"files":[],"next_page_token":""}}`)
		if got := renderBody(plain); got != string(plain) {
			t.Errorf("renderBody changed a body with nothing to hide: %s", got)
		}
	})
	t.Run("gateway from the environment", func(t *testing.T) {
		const secret = "Zk9vQmFyU2VjcmV0VmFsdWUxMjM0NTY3ODkw"
		for in, want := range map[string]string{
			"":                                    "",
			"name-123.mypinata.cloud":             "https://name-123.mypinata.cloud",
			" Name-123.MyPinata.cloud ":           "https://name-123.mypinata.cloud",
			"https://name-123.mypinata.cloud":     "https://name-123.mypinata.cloud",
			"https://name-123.mypinata.cloud/":    "https://name-123.mypinata.cloud",
			"https://name-123.mypinata.cloud:443": "https://name-123.mypinata.cloud",
			"https://gateway.example.org:443/":    "https://gateway.example.org",
		} {
			got, err := gatewayFromEnv(in, fakeToken, fakeGatewayKey)
			if err != nil || got != want {
				t.Errorf("gatewayFromEnv(%q) = %q, %v, want %q", in, got, err, want)
			}
		}
		for _, in := range []string{
			"http://name-123.mypinata.cloud",
			"ftp://name-123.mypinata.cloud",
			"https://name-123.mypinata.cloud/ipfs/" + secret,
			"https://name-123.mypinata.cloud/ipfs/QmX?pinataGatewayToken=" + secret,
			"https://name-123.mypinata.cloud?pinataGatewayToken=" + secret,
			"name-123.mypinata.cloud?pinataGatewayToken=" + secret,
			"https://user" + secret + "@name-123.mypinata.cloud",
			"https://name-123.mypinata.cloud:8443",
			"name-123.mypinata.cloud:8080",
			"name-123",
			secret,
			"secret_" + secret + ".example",
			fakeToken,
			"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.c2ln",
			fakeGatewayKey + ".mypinata.cloud",
			strings.Repeat("a", 60) + "." + strings.Repeat("b", 60) + ".cloud",
		} {
			got, err := gatewayFromEnv(in, fakeToken, fakeGatewayKey)
			if err == nil {
				t.Errorf("gatewayFromEnv(%q) = %q, want it refused", in, got)
				continue
			}
			for i := 0; i+8 <= len(in); i++ {
				if strings.Contains(err.Error(), in[i:i+8]) {
					t.Errorf("the refusal of %q repeats part of it: %v", in, err)
					break
				}
			}
		}
		if b, ok := gatewayFromAPI("aquamarine-casual-tarantula-177"); !ok || b != "https://aquamarine-casual-tarantula-177.mypinata.cloud" {
			t.Errorf("gatewayFromAPI = %q, %v", b, ok)
		}
		if _, ok := gatewayFromAPI("x/y?z"); ok {
			t.Error("gatewayFromAPI accepted a path")
		}
	})
	t.Run("upload body", func(t *testing.T) {
		data := testutil.RandomBytes(30, 70_000)
		body, n, ctype, err := uploadBody([][2]string{{"network", "public"}, {"cid_version", "v0"}}, "QmName", "image/png", bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		all, _ := io.ReadAll(body)
		if int64(len(all)) != n {
			t.Fatalf("body is %d bytes, declared %d", len(all), n)
		}
		req, _ := http.NewRequest("POST", "/", bytes.NewReader(all))
		req.Header.Set("Content-Type", ctype)
		if err := req.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		if req.FormValue("network") != "public" || req.FormValue("cid_version") != "v0" {
			t.Fatalf("fields: %v", req.MultipartForm.Value)
		}
		fh := req.MultipartForm.File["file"][0]
		if fh.Filename != "QmName" || fh.Header.Get("Content-Type") != "image/png" {
			t.Fatalf("file part: %q %v", fh.Filename, fh.Header)
		}
		ff, _ := fh.Open()
		got, _ := io.ReadAll(ff)
		if !bytes.Equal(got, data) {
			t.Fatal("file bytes differ")
		}
	})
	t.Run("prepare reports a read error", func(t *testing.T) {
		// A file whose second leaf holds one byte more than its root says:
		// the root reads, and the error comes partway through the copy.
		d := testutil.NewMemDAG()
		a := merkledag.NewRawNode(testutil.RandomBytes(34, 600))
		b := merkledag.NewRawNode([]byte("abcd"))
		d.Add(t.Context(), a)
		d.Add(t.Context(), b)
		fsn := unixfs.NewFSNode(unixfs.TFile)
		fsn.AddBlockSize(600)
		fsn.AddBlockSize(3)
		pb, err := fsn.GetBytes()
		if err != nil {
			t.Fatal(err)
		}
		root := merkledag.NodeWithData(pb)
		root.AddRawLink("", &ipld.Link{Cid: a.Cid()})
		root.AddRawLink("", &ipld.Link{Cid: b.Cid()})
		d.Add(t.Context(), root)
		car := filepath.Join(t.TempDir(), "bad.car")
		if _, err := carfile.WriteCAR(car, root.Cid(), d); err != nil {
			t.Fatal(err)
		}
		r := &liveRun{t: t, tmp: t.TempDir()}
		f := &liveFile{cid: root.Cid(), carPath: car, size: 603}
		if r.prepare(t.Context(), f) {
			t.Fatal("prepare accepted a malformed file")
		}
		if !strings.HasPrefix(f.why, "reading the file out of its CAR: ") || !strings.Contains(f.why, carfile.ErrBadFile.Error()) {
			t.Fatalf("why = %q", f.why)
		}
	})
	t.Run("profiles", func(t *testing.T) {
		d := testutil.NewMemDAG()
		v0 := testutil.ImportFile(t, d, testutil.RandomBytes(31, 600_000), testutil.KuboDefault)
		raw := testutil.ImportFile(t, d, testutil.RandomBytes(32, 1000), testutil.KuboCIDv1)
		v1 := testutil.ImportFile(t, d, testutil.RandomBytes(33, 600_000), testutil.KuboCIDv1)
		for _, tc := range []struct {
			c       cid.Cid
			profile string
			size    int64
			want    string
		}{
			{v0, "ipfs add defaults (CIDv0, 256 KiB chunks)", 600_000, "v0"},
			{v0, "CIDv0 with raw leaves", 600_000, ""},
			{v0, "CIDv0, trickle layout", 600_000, ""},
			{raw, "single raw block", 1000, "v1"},
			{raw, "single raw block", 600_000, "unixfs-v1-2025"},
			{v1, "ipfs add --cid-version=1 (raw leaves, 256 KiB chunks)", 600_000, "v1"},
			{v1, "unixfs-v1-2025 (raw leaves, 1 MiB chunks, 1024 links)", 600_000, "unixfs-v1-2025"},
			{v1, "CIDv1 without raw leaves", 600_000, ""},
		} {
			if got := pinataProfile(tc.c, tc.profile, tc.size); got != tc.want {
				t.Errorf("pinataProfile(%s, %q) = %q, want %q", tc.c, tc.profile, got, tc.want)
			}
		}
	})
	t.Run("delete guard", func(t *testing.T) {
		d := testutil.NewMemDAG()
		orig := testutil.ImportFile(t, d, []byte("hello"), testutil.KuboDefault)
		v1 := testutil.ImportFile(t, d, []byte("hello"), testutil.KuboCIDv1)
		no, yes := false, true
		none := func(string) bool { return false }
		good := uploadAnswer{id: "0193a7c2-0000-7000-8000-000000000002", cid: v1.String(), duplicate: &no}
		empty := fileList{read: true}
		proof := listEvidence{unknownEmpty: true, kept: 3, found: 3}
		absent := good
		absent.duplicate = nil
		for _, up := range []uploadAnswer{good, absent} {
			if ok, why := deleteAllowed(empty, proof, up, v1, []cid.Cid{orig}, none); !ok {
				t.Fatalf("refused a safe delete, duplicate flag %s: %s", up.dupText(), why)
			}
		}
		for name, tc := range map[string]struct {
			before fileList
			ev     listEvidence
			up     uploadAnswer
			seen   func(string) bool
			keep   []cid.Cid
		}{
			"held before":                 {before: fileList{read: true, files: []fileItem{{id: "x", cid: v1.String()}}}},
			"held before as another text": {before: fileList{read: true, files: []fileItem{{id: "x", cid: cid.NewCidV1(v1.Type(), v1.Hash()).String()}}}},
			"list not read":               {before: fileList{}},
			"list ignores its filter":     {before: fileList{read: true, other: 2, files: []fileItem{{id: "x", cid: orig.String()}, {id: "y", cid: orig.String()}}}},
			"list has more pages":         {before: fileList{read: true, short: "page 5 still gives a next_page_token"}},
			"unknown CID listed files":    {ev: listEvidence{kept: 3, found: 3}},
			"nothing kept":                {ev: listEvidence{unknownEmpty: true}},
			"a kept upload not found":     {ev: listEvidence{unknownEmpty: true, kept: 3, found: 2}},
			"duplicate":                   {up: uploadAnswer{id: good.id, cid: good.cid, duplicate: &yes}},
			"seen id":                     {seen: func(string) bool { return true }},
			"another CID":                 {up: uploadAnswer{id: good.id, cid: orig.String(), duplicate: &no}},
			"no id":                       {up: uploadAnswer{cid: good.cid, duplicate: &no}},
			"odd id":                      {up: uploadAnswer{id: "../files/x", cid: good.cid, duplicate: &no}},
			"a CID the run keeps":         {keep: []cid.Cid{v1}},
			"answer does not parse":       {up: uploadAnswer{id: good.id, cid: "not a cid", duplicate: &no}},
		} {
			if !tc.before.read && tc.before.files == nil && name != "list not read" {
				tc.before = empty
			}
			if tc.ev == (listEvidence{}) && name != "unknown CID listed files" {
				tc.ev = proof
			}
			if tc.up.id == "" && tc.up.cid == "" {
				tc.up = good
			}
			if tc.seen == nil {
				tc.seen = none
			}
			if ok, _ := deleteAllowed(tc.before, tc.ev, tc.up, v1, append([]cid.Cid{orig}, tc.keep...), tc.seen); ok {
				t.Errorf("%s: delete allowed", name)
			}
		}
	})
	t.Run("limit answers", func(t *testing.T) {
		for body, want := range map[string]bool{
			// Pinata's answers in the live run of 2026-12-09.
			`{"error":{"code":403,"status":"Forbidden","reason":"This feature is not supported by the current plan type","message":"The requested action was forbidden"}}`: false,
			`{"error":{"reason":"NO_SCOPES_FOUND","details":"This key does not have the required scopes associated with it"}}`:                                             false,
			// Made up: a usage limit, also when it names the plan.
			`{"error":{"reason":"PLAN_LIMIT","details":"Pinning this would put you over your plan limit"}}`: true,
			`{"error":"not supported by the current plan type: storage limit exceeded"}`:                    true,
			`{"error":{"reason":"FORBIDDEN","details":"Upgrade your plan to continue"}}`:                    true,
		} {
			a := answer{status: http.StatusForbidden, body: []byte(body), sent: true}
			if got := limitAnswer(a, true) != ""; got != want {
				t.Errorf("%s: stops the run %v, want %v", body, got, want)
			}
		}
		if limitAnswer(answer{status: http.StatusTooManyRequests, sent: true}, false) == "" {
			t.Error("a 429 does not stop the run")
		}
	})
	t.Run("parsers", func(t *testing.T) {
		// The shapes in Pinata's API reference and SDK types.
		files, next, err := parseFileList([]byte(`{"data":{"files":[{"id":"a","cid":"bafy1","cid_version":"v1"}],"next_page_token":"x"}}`))
		if err != nil || len(files) != 1 || files[0].id != "a" || files[0].cidVersion != "v1" || next != "x" {
			t.Errorf("parseFileList = %+v, %q, %v", files, next, err)
		}
		if _, next, err := parseFileList([]byte(`{"files":[],"next_page_token":null}`)); err != nil || next != "" {
			t.Errorf("parseFileList(top level) = %q, %v", next, err)
		}
		for body, want := range map[string]string{
			`{"data":{"id":"i","cid":"Qm1","is_duplicate":true}}`:                     "true",
			`{"data":{"id":"i","cid":"Qm1","is_duplicate":false}}`:                    "false",
			`{"data":{"id":"i","cid":"Qm1","isDuplicate":false}}`:                     "false",
			`{"data":{"id":"i","cid":"Qm1","isDuplicate":true}}`:                      "true",
			`{"data":{"id":"i","cid":"Qm1","is_duplicate":false,"isDuplicate":true}}`: "true",
			`{"data":{"id":"i","cid":"Qm1","is_duplicate":true,"isDuplicate":false}}`: "true",
			`{"data":{"id":"i","cid":"Qm1"}}`:                                         "absent",
			`{"data":{"id":"i","cid":"Qm1","is_duplicate":"false"}}`:                  "absent",
			`{"id":"i","cid":"Qm1","is_duplicate":false}`:                             "false",
		} {
			up, err := parseUpload([]byte(body))
			if err != nil || up.id != "i" || up.dupText() != want {
				t.Errorf("parseUpload(%s) = %+v (%s), %v, want %s", body, up, up.dupText(), err, want)
			}
		}
		for body, want := range map[string]string{
			`{"pin_count":3,"pin_size_total":4500}`:          "3 4500",
			`{"pin_count":"3","pin_size_total":"4500"}`:      "3 4500",
			`{"data":{"pin_count":3,"pin_size_total":4500}}`: "3 4500",
			`{"pin_count":3}`:                         "unread",
			`{"pin_count":3.5,"pin_size_total":4500}`: "unread",
			`{"pin_count":-1,"pin_size_total":4500}`:  "unread",
			`not json`:                                "unread",
		} {
			got, err := parseTotals([]byte(body))
			s := fmt.Sprintf("%d %d", got.files, got.bytes)
			if err != nil || !got.read {
				s = "unread"
			}
			if s != want {
				t.Errorf("parseTotals(%s) = %s, want %s", body, s, want)
			}
		}
		jobs, err := parsePinQueue([]byte(`{"data":{"jobs":[{"id":"j","cid":"Qm1","status":"searching"}]}}`))
		if err != nil || len(jobs) != 1 || jobs[0].status != "searching" {
			t.Errorf("parsePinQueue(data.jobs) = %+v, %v", jobs, err)
		}
		jobs, err = parsePinQueue([]byte(`{"rows":[{"id":"j","ipfs_pin_hash":"Qm1","status":"retrieving"}]}`))
		if err != nil || len(jobs) != 1 || jobs[0].cid != "Qm1" {
			t.Errorf("parsePinQueue(rows) = %+v, %v", jobs, err)
		}
		gws, err := parseGateways([]byte(`{"data":{"count":1,"rows":[{"id":"g","domain":"aquamarine-casual-tarantula-177","restrict":true,"custom_domains":[]}]}}`))
		if err != nil || len(gws) != 1 || gws[0].domain != "aquamarine-casual-tarantula-177" {
			t.Errorf("parseGateways = %+v, %v", gws, err)
		}
	})
}

// fakeBackupFolder writes a backup folder of five CIDv0 files, as the
// backup stage would, and a Filebase log naming two of them. It returns
// the folder, the smallest file's bytes and the log's path.
func fakeBackupFolder(t *testing.T) (string, []byte, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, manifest.CARDir), 0o755); err != nil {
		t.Fatal(err)
	}
	type pin struct {
		CID    string `json:"cid"`
		State  string `json:"state"`
		Backup struct {
			Status string `json:"status"`
			CAR    string `json:"car"`
		} `json:"backup"`
	}
	var pins []pin
	var cids []string
	var smallest []byte
	for i, size := range []int{70, 2900, 40_000, 600_000, 1_500_000} {
		data := testutil.RandomBytes(int64(100+i), size)
		if i == 0 {
			smallest = data
		}
		d := testutil.NewMemDAG()
		c := testutil.ImportFile(t, d, data, testutil.KuboDefault)
		if _, err := carfile.WriteCAR(filepath.Join(dir, filepath.FromSlash(manifest.CARPath(c.String()))), c, d); err != nil {
			t.Fatal(err)
		}
		p := pin{CID: c.String(), State: "pinned"}
		p.Backup.Status, p.Backup.CAR = manifest.BackupOK, manifest.CARPath(c.String())
		pins = append(pins, p)
		cids = append(cids, c.String())
	}
	b, _ := json.Marshal(map[string]any{"version": 2, "pins": pins})
	if err := os.WriteFile(filepath.Join(dir, manifest.FileName), b, 0o644); err != nil {
		t.Fatal(err)
	}
	// The log names the smallest file, which is uploaded, and the second
	// smallest, which should then be the one pinned by CID.
	logPath := filepath.Join(t.TempDir(), "filebase.log")
	log := fmt.Sprintf("    filebase_live_test.go:84: picked %s: 172 bytes on disk, state pinned\n    filebase_live_test.go:84: picked %s: 3000 bytes on disk, state queued\n", cids[0], cids[1])
	if err := os.WriteFile(logPath, []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, smallest, logPath
}

type fakeFile struct {
	id, cid, name string
	size          int
}

type fakeJob struct {
	id, cid, status string
	polls           int
}

// fakePinata answers the Pinata calls the live check makes: the API, the
// upload endpoint and a restricted dedicated gateway, all on one server.
// Content pinned by CID is found if the fake's DAG holds it, which it does
// for everything in the backup folder.
//
// Where Pinata's docs leave a behaviour open, the fake picks one, and the
// live check is written not to depend on that choice. Each such place says
// so in a comment beginning "Not from the docs".
type fakePinata struct {
	t     *testing.T
	tmp   string
	token string
	mu    sync.Mutex
	dag   *testutil.MemDAG
	files []fakeFile
	jobs  []*fakeJob
	next  int

	// Modes.
	alwaysDuplicate bool    // every upload answer says it is a duplicate
	newEveryUpload  bool    // every upload makes a new file and says it is not a duplicate
	dupField        string  // the duplicate flag: "" for is_duplicate true on a duplicate only, as Pinata answered in the live run; a field name to send that field on every answer; "-" never to send it
	pinPlanRefused  bool    // pin by CID is refused as a feature the plan does not offer
	ignoreFilter    bool    // the file list returns every file, whatever CID is asked
	listMode        string  // how the file list pages; see page
	echo            bool    // answers repeat the JWT and the gateway key
	totals          *[2]int // the account totals to report, instead of the files held

	otherCID        string // a CID no file in the account carries
	uploads         int
	echoed          int
	pageRequests    int // file list requests that carried a pageToken
	maxPage         int // the furthest page served in the endless mode
	ghosts          int
	deleted         []string
	deletedCID      map[string]string
	deletedName     map[string]string
	sawGatewayKey   bool
	sawJWTAtGateway bool
	mux             *http.ServeMux
}

func newFakePinata(t *testing.T, token string) *fakePinata {
	f := &fakePinata{t: t, tmp: t.TempDir(), token: token, dag: testutil.NewMemDAG(), deletedCID: map[string]string{}, deletedName: map[string]string{}}
	f.otherCID = testutil.ImportFile(t, testutil.NewMemDAG(), []byte("a file the account does not hold"), testutil.KuboCIDv1).String()
	// Everything a backup folder of this test holds is "on the network",
	// so pin by CID can find it.
	for i, size := range []int{70, 2900, 40_000, 600_000, 1_500_000} {
		testutil.ImportFile(t, f.dag, testutil.RandomBytes(int64(100+i), size), testutil.KuboDefault)
	}
	m := http.NewServeMux()
	m.HandleFunc("GET /data/testAuthentication", f.auth(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{"message": "Congratulations! You are communicating with the Pinata API!"}
		if f.echo {
			body["you_sent"] = f.echoOf(r.Header.Get("Authorization"))
		}
		writeJSON(w, body)
	}))
	// Not from the docs: this shape of the legacy totals. The live check
	// reads pin_count and pin_size_total as numbers or strings, at the top
	// level or under data, and goes on without them if it cannot.
	m.HandleFunc("GET /data/userPinnedDataTotal", f.auth(func(w http.ResponseWriter, r *http.Request) {
		total := 0
		for _, ff := range f.files {
			total += ff.size
		}
		count := len(f.files)
		if f.totals != nil {
			count, total = f.totals[0], f.totals[1]
		}
		writeJSON(w, map[string]any{"pin_count": count, "pin_size_total": total})
	}))
	m.HandleFunc("GET /v3/gateways", f.auth(func(w http.ResponseWriter, r *http.Request) {
		if f.echo {
			// An error answer that repeats the JWT just past where the log
			// would cut a short answer, and its parts after that.
			parts := strings.Split(f.token, ".")
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"message": strings.Repeat("x", 140) + " " + f.echoOf(r.Header.Get("Authorization")) +
				" payload " + parts[1] + " signature " + parts[2]})
			return
		}
		writeJSON(w, map[string]any{"data": map[string]any{"count": 1, "rows": []any{map[string]any{
			"id": "gw-1", "domain": "fake-gateway-name", "restrict": true, "custom_domains": []any{},
		}}}})
	}))
	// Not from the docs: that cid filters by exact text. The live check
	// counts a list that carries other CIDs as unable to tell, and the
	// ignoreFilter mode shows it does. How the list pages is set by
	// listMode; see page.
	m.HandleFunc("GET /v3/files/public", f.auth(func(w http.ResponseWriter, r *http.Request) {
		want, token := r.URL.Query().Get("cid"), r.URL.Query().Get("pageToken")
		if token != "" {
			f.pageRequests++
		}
		var match []fakeFile
		for _, ff := range f.files {
			if want == "" || ff.cid == want || f.ignoreFilter {
				match = append(match, ff)
			}
		}
		page, next := f.page(match, want, token)
		if f.listMode == "filter-after-paging" {
			page, next = f.pageThenFilter(want, token)
		}
		list := []any{}
		for _, ff := range page {
			list = append(list, map[string]any{"id": ff.id, "cid": ff.cid, "name": ff.name, "size": ff.size, "number_of_files": 1})
		}
		writeJSON(w, map[string]any{"data": map[string]any{"files": list, "next_page_token": next}})
	}))
	// Not from the docs: the body of a successful delete. The live check
	// reads whether the file went from the list afterwards, not from this.
	m.HandleFunc("DELETE /v3/files/public/{id}", f.auth(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		for i, ff := range f.files {
			if ff.id == id {
				f.files = append(f.files[:i], f.files[i+1:]...)
				f.deleted = append(f.deleted, id)
				f.deletedCID[id] = ff.cid
				f.deletedName[id] = ff.name
				writeJSON(w, map[string]any{"data": nil})
				return
			}
		}
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
	}))
	m.HandleFunc("POST /v3/files", f.auth(f.upload))
	m.HandleFunc("POST /v3/files/public/pin_by_cid", f.auth(func(w http.ResponseWriter, r *http.Request) {
		if f.pinPlanRefused {
			// Pinata's answer to a free account in the live run of 2026-12-09.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":{"code":403,"status":"Forbidden","request":"ab03104cf20c7aa9597c103c401b1ea4","reason":"This feature is not supported by the current plan type","details":[],"message":"The requested action was forbidden"}}`)
			return
		}
		var req struct{ CID, Name string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		j := &fakeJob{id: f.newID(), cid: req.CID, status: "prechecking"}
		f.jobs = append(f.jobs, j)
		writeJSON(w, map[string]any{"data": map[string]any{"id": j.id, "cid": j.cid, "name": req.Name, "status": j.status}})
	}))
	// Not from the docs: that a request leaves the queue once its content
	// is pinned. The live check also asks the file list every few polls
	// while the request is still in the queue.
	m.HandleFunc("GET /v3/files/public/pin_by_cid", f.auth(func(w http.ResponseWriter, r *http.Request) {
		want := r.URL.Query().Get("cid")
		jobs := []any{}
		var left []*fakeJob
		for _, j := range f.jobs {
			if j.cid != want {
				left = append(left, j)
				continue
			}
			j.polls++
			c, _ := cid.Decode(j.cid)
			_, err := f.dag.Get(c)
			switch {
			case err != nil:
				j.status = "searching"
			case j.polls == 1:
				j.status = "retrieving"
			default:
				f.files = append(f.files, fakeFile{id: f.newID(), cid: j.cid, name: j.cid})
				continue
			}
			left = append(left, j)
			jobs = append(jobs, map[string]any{"id": j.id, "cid": j.cid, "status": j.status})
		}
		f.jobs = left
		writeJSON(w, map[string]any{"data": map[string]any{"jobs": jobs, "next_page_token": ""}})
	}))
	m.HandleFunc("GET /ipfs/{cid}", f.gateway)
	f.mux = m
	return f
}

func (f *fakePinata) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mux.ServeHTTP(w, r)
}

// fakePageSize is how many files one page of the fake's file list holds.
const fakePageSize = 10

// page returns one page of the files that match a file list request, and
// its next_page_token. By default it pages as Pinata's docs show: every
// page that holds files gives the base64 of its last file's id as the
// token, and the next page starts after that file, so the last page is an
// empty one. The other list modes:
//
//   - "empty-tokens": every match on one page, and an empty token;
//   - "endless": after a first page of matches, every page gives one more
//     made-up file with the CID asked for and a new token;
//   - "repeat-token": every page gives the matches and the same token;
//   - "other-on-page-2": after a first page of matches, a second page
//     gives one file under another CID, and a third page is empty.
//
// In every mode a request for a CID nothing matches gets one empty page.
func (f *fakePinata) page(match []fakeFile, want, token string) ([]fakeFile, string) {
	ghost := func(c string) []fakeFile {
		f.ghosts++
		return []fakeFile{{id: fmt.Sprintf("0193a7c2-ffff-7000-8000-%012d", f.ghosts), cid: c, name: "made up"}}
	}
	if token == "" && len(match) == 0 {
		return nil, ""
	}
	switch f.listMode {
	case "empty-tokens":
		return match, ""
	case "endless":
		if token == "" {
			f.maxPage = max(f.maxPage, 1)
			return match, "endless-1"
		}
		n, _ := strconv.Atoi(strings.TrimPrefix(token, "endless-"))
		n++
		f.maxPage = max(f.maxPage, n)
		return ghost(want), fmt.Sprintf("endless-%d", n)
	case "repeat-token":
		return match, "fake-repeating-token"
	case "other-on-page-2":
		switch token {
		case "":
			return match, "fake-page-2"
		case "fake-page-2":
			return ghost(f.otherCID), "fake-page-3"
		}
		return nil, ""
	}
	start := 0
	if token != "" {
		id, _ := base64.StdEncoding.DecodeString(token)
		start = len(match)
		for i, ff := range match {
			if ff.id == string(id) {
				start = i + 1
			}
		}
	}
	page := match[start:min(start+fakePageSize, len(match))]
	if len(page) == 0 {
		return nil, ""
	}
	return page, base64.StdEncoding.EncodeToString([]byte(page[len(page)-1].id))
}

// fakeFilterPageSize is how many of the account's files one page covers in
// the "filter-after-paging" list mode.
const fakeFilterPageSize = 3

// pageThenFilter serves the file list as a server would that cuts all of
// the account's files into pages, oldest first, and only then filters each
// page by CID: a page can come back empty and still give a token, and a
// match can sit on a later page. Not from the docs, which do not say in
// which order Pinata pages and filters; the live check follows a token
// from an empty page for that reason.
func (f *fakePinata) pageThenFilter(want, token string) ([]fakeFile, string) {
	start := 0
	if token != "" {
		start, _ = strconv.Atoi(strings.TrimPrefix(token, "after-"))
	}
	end := min(start+fakeFilterPageSize, len(f.files))
	var page []fakeFile
	for i := start; i < end; i++ {
		if ff := f.files[i]; want == "" || ff.cid == want {
			page = append(page, ff)
		}
	}
	if end >= len(f.files) {
		return page, ""
	}
	return page, fmt.Sprintf("after-%d", end)
}

// echoOf counts an echo and returns s.
func (f *fakePinata) echoOf(s string) string {
	f.echoed++
	return s
}

// auth refuses a request without the account's JWT. Not from the docs:
// the status and body of the refusal. The live check only logs them, and
// never counts a 401 as a plan limit.
func (f *fakePinata) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+f.token {
			details := "fake"
			if f.echo {
				details = "you sent " + r.Header.Get("Authorization")
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			writeJSON(w, map[string]any{"error": map[string]any{"reason": "INVALID_CREDENTIALS", "details": details}})
			return
		}
		h(w, r)
	}
}

func (f *fakePinata) newID() string {
	f.next++
	return fmt.Sprintf("0193a7c2-0000-7000-8000-%012d", f.next)
}

// upload stores an uploaded file. Not from the docs: the 411 for a body
// without a length (the live check always sends one), and that an upload
// of content the account holds answers with the existing file's id (the
// live check reports whichever id comes back and compares it).
func (f *fakePinata) upload(w http.ResponseWriter, r *http.Request) {
	f.uploads++
	if r.ContentLength <= 0 {
		http.Error(w, "a length is required", http.StatusLengthRequired)
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	fields := map[string]string{}
	var data []byte
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		b, _ := io.ReadAll(p)
		if p.FormName() == "file" {
			data = b
		} else {
			fields[p.FormName()] = string(b)
		}
	}
	params := map[string]testutil.Params{
		"":               testutil.KuboCIDv1,
		"v1":             testutil.KuboCIDv1,
		"v0":             testutil.KuboDefault,
		"unixfs-v1-2025": {CIDv1: true, RawLeaves: true, ChunkSize: 1 << 20, MaxLinks: 1024},
	}
	p, ok := params[fields["cid_version"]]
	if !ok || fields["network"] != "public" || data == nil {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
		return
	}
	c := testutil.ImportFile(f.t, f.dag, data, p).String()
	dup := f.alwaysDuplicate
	id := ""
	if !f.newEveryUpload {
		for _, ff := range f.files {
			if ff.cid == c {
				dup, id = true, ff.id
			}
		}
	}
	if id == "" {
		id = f.newID()
		f.files = append(f.files, fakeFile{id: id, cid: c, name: fields["name"], size: len(data)})
	}
	answer := map[string]any{
		"id": id, "name": fields["name"], "cid": c, "size": len(data), "number_of_files": 1,
		"mime_type": "application/octet-stream", "user_id": "fake-user", "group_id": nil,
		"created_at": time.Now().UTC().Format(time.RFC3339Nano),
	}
	// The default is what Pinata answered in the live run of 2026-12-09:
	// no flag for a new file, is_duplicate true and the first upload's id
	// for the same bytes again.
	switch f.dupField {
	case "":
		if dup {
			answer["is_duplicate"] = true
		}
	case "-":
	default:
		answer[f.dupField] = dup
	}
	writeJSON(w, map[string]any{"data": answer})
}

// gateway serves content pinned in the account, as a restricted dedicated
// gateway does: the file's bytes, a CAR, or the root block. Not from the
// docs: that it stays restricted when the key is sent. The docs say a key
// opens the gateway to any CID, so with the key a real gateway may search
// for a CID nobody holds until the live check's timeout, which the check
// reports rather than counts as a failure.
func (f *fakePinata) gateway(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	key := r.Header.Get("x-pinata-gateway-token")
	if key != "" {
		f.sawGatewayKey = true
	}
	if r.Header.Get("Authorization") != "" {
		f.sawJWTAtGateway = true
	}
	held := false
	for _, ff := range f.files {
		if ff.cid == r.PathValue("cid") {
			held = true
		}
	}
	echo := f.echo
	if echo && !held {
		f.echoed += 2
	}
	f.mu.Unlock()
	c, err := cid.Decode(r.PathValue("cid"))
	if err != nil || !held {
		if echo && key != "" {
			// A redirect that carries the key in its query, and a body
			// that repeats it past where the log would cut a short answer.
			w.Header().Set("Location", "https://elsewhere.example/ipfs/"+r.PathValue("cid")+"?pinataGatewayToken="+key)
			http.Error(w, strings.Repeat("x", 150)+" key "+key+" may not read this", http.StatusFound)
			return
		}
		if echo {
			http.Error(w, `{"error":"not pinned in this account, and no key among: `+f.token+`"}`, http.StatusForbidden)
			return
		}
		http.Error(w, `{"error":"not pinned in this account"}`, http.StatusForbidden)
		return
	}
	switch r.URL.Query().Get("format") {
	case "car":
		p := filepath.Join(f.tmp, c.String()+".car")
		if _, err := carfile.WriteCAR(p, c, f.dag); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		b, _ := os.ReadFile(p)
		w.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		w.Write(b)
	case "raw":
		b, _ := f.dag.Get(c)
		w.Header().Set("Content-Type", "application/vnd.ipld.raw")
		w.Write(b)
	default:
		fr, err := carfile.NewFileReader(c, f.dag)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		io.Copy(w, fr)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	}
	json.NewEncoder(w).Encode(v)
}

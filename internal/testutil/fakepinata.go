package testutil

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
)

// FakePinata answers the Pinata calls repinit makes, all on one server:
// the file list, uploads, a delete by id, the gateway list, and a
// restricted dedicated gateway under /ipfs/. Each answer is the one the
// real service gave in the live checks of 2026-12-09, unless its comment
// says "Not observed"; code under test must not rely on the meaning of
// those. Lock Mu to read or change its fields while it serves.
type FakePinata struct {
	T   testing.TB
	Srv *httptest.Server
	// JWT is the key every API and upload call must carry.
	JWT string

	Mu sync.Mutex
	// Files is the account's file list, oldest first.
	Files []PinataFile
	// Domains are the account's dedicated gateways.
	Domains []string
	// PageSize is how many files one page of the file list holds.
	PageSize int

	// UploadAs, if set, imports every upload with this cid_version
	// instead of the one asked for, so the answer carries another CID.
	UploadAs string
	// Unlisted holds CID texts whose uploads the file list never shows.
	Unlisted map[string]bool
	// Serve holds, by CID text, bytes the gateway serves instead of the
	// file's.
	Serve map[string][]byte
	// NotServed holds CID texts the gateway answers ERR_ID:00006 for even
	// though the account holds them, the given number of times.
	NotServed map[string]int
	// GatewayLocked makes the gateway refuse every read with HTTP 401, as
	// a gateway with access controls might. Not observed.
	GatewayLocked bool
	// NoGatewayScope makes the gateway list answer 403 NO_SCOPES_FOUND,
	// as Pinata answered a scoped key without a permission on another
	// call. Not observed on this call.
	NoGatewayScope bool
	// Throttle makes the next calls answer HTTP 429 with no Retry-After.
	// Not observed: no 429 was seen.
	Throttle int
	// Hook, if set, is asked before each call is answered, with the
	// call's kind: "list", "upload", "delete", "gateways" or "gateway". A
	// non-nil answer is sent instead.
	Hook func(kind string, r *http.Request) *FakeAnswer

	// Uploads records every upload, in order.
	Uploads []PinataUpload
	// Deleted records the ids deleted.
	Deleted []string
	// Calls records every call's kind and when it arrived.
	Calls []PinataCall
	// JWTAtGateway is set if any gateway read carried an Authorization
	// header.
	JWTAtGateway bool

	next int
}

// PinataFile is one file in the fake account.
type PinataFile struct {
	ID, CID, Name string
	Size          int64
	Data          []byte
	// Created is when the file was made; zero means long before the test.
	Created time.Time
}

// longAgo is the creation time of a file whose Created is zero.
var longAgo = time.Date(2026, 12, 9, 23, 8, 49, 812_000_000, time.UTC)

// PinataUpload is one upload the fake received.
type PinataUpload struct {
	CIDVersion, Name, CID string
	Duplicate             bool
}

// PinataCall is one call the fake received.
type PinataCall struct {
	Kind string
	At   time.Time
}

// FakeAnswer is an answer a test makes the fake send.
type FakeAnswer struct {
	Status int
	Body   string
	Header map[string]string
}

// NewFakePinata starts a fake Pinata whose account holds nothing and has
// one dedicated gateway, closed when the test ends.
func NewFakePinata(t testing.TB, jwt string) *FakePinata {
	f := &FakePinata{T: t, JWT: jwt, Domains: []string{"fake-gateway-name-123"}, PageSize: 10,
		Unlisted: map[string]bool{}, Serve: map[string][]byte{}, NotServed: map[string]int{}}
	m := http.NewServeMux()
	m.HandleFunc("GET /v3/files/public", f.api("list", f.list))
	m.HandleFunc("POST /v3/files", f.api("upload", f.upload))
	m.HandleFunc("DELETE /v3/files/public/{id}", f.api("delete", f.delete))
	m.HandleFunc("GET /v3/gateways", f.api("gateways", f.gateways))
	m.HandleFunc("GET /ipfs/{cid}", f.gateway)
	f.Srv = httptest.NewServer(m)
	t.Cleanup(f.Srv.Close)
	return f
}

// URL is the fake's address, for the API, the uploads and the gateway.
func (f *FakePinata) URL() string { return f.Srv.URL }

// Add puts a file in the account as an upload with the given import
// parameters would, and returns its CID text.
func (f *FakePinata) Add(data []byte, p Params) string {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	c, size := f.importBytes(data, p)
	f.Files = append(f.Files, PinataFile{ID: f.newID(), CID: c, Name: c, Size: size, Data: data})
	return c
}

// Holds reports how many files in the account carry the CID text c.
func (f *FakePinata) Holds(c string) int {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	n := 0
	for _, ff := range f.Files {
		if ff.CID == c {
			n++
		}
	}
	return n
}

// CallCount returns how many calls of a kind the fake received.
func (f *FakePinata) CallCount(kind string) int {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	n := 0
	for _, c := range f.Calls {
		if c.Kind == kind {
			n++
		}
	}
	return n
}

func (f *FakePinata) newID() string {
	f.next++
	return fmt.Sprintf("01a25d11-%04x-7000-8000-%012d", f.next, f.next)
}

func (f *FakePinata) importBytes(data []byte, p Params) (string, int64) {
	d := NewMemDAG()
	c := ImportFile(f.T, d, data, p)
	st, err := carfile.Walk(c, d, nil)
	if err != nil {
		f.T.Fatal(err)
	}
	return c.String(), st.Bytes
}

// pinataProfiles are the cid_version profiles Pinata documents.
var pinataProfiles = map[string]Params{
	"v0":             KuboDefault,
	"v1":             KuboCIDv1,
	"unixfs-v1-2025": {CIDv1: true, RawLeaves: true, ChunkSize: 1 << 20, MaxLinks: 1024},
}

func fakeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (f *FakePinata) answer(w http.ResponseWriter, a *FakeAnswer) {
	for k, v := range a.Header {
		w.Header().Set(k, v)
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	}
	w.WriteHeader(a.Status)
	io.WriteString(w, a.Body)
}

// api checks the JWT and the test's modes, then answers with h.
func (f *FakePinata) api(kind string, h func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.Mu.Lock()
		defer f.Mu.Unlock()
		f.Calls = append(f.Calls, PinataCall{Kind: kind, At: time.Now()})
		if r.Header.Get("Authorization") != "Bearer "+f.JWT {
			// The file list's answer to a made-up JWT. Not observed for
			// the other calls.
			fakeJSON(w, http.StatusUnauthorized, map[string]any{"error": "not authenticated"})
			return
		}
		if f.Hook != nil {
			if a := f.Hook(kind, r); a != nil {
				f.answer(w, a)
				return
			}
		}
		if f.Throttle > 0 {
			f.Throttle--
			fakeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many requests"})
			return
		}
		h(w, r)
	}
}

// list serves the file list as Pinata did: the filter matches the CID's
// text, every page that holds files gives a cursor token, and the page
// after the last is {"data":{"files":[],"next_page_token":null}}.
func (f *FakePinata) list(w http.ResponseWriter, r *http.Request) {
	want, token := r.URL.Query().Get("cid"), r.URL.Query().Get("pageToken")
	var match []PinataFile
	for _, ff := range f.Files {
		if (want == "" || ff.CID == want) && !f.Unlisted[ff.CID] {
			match = append(match, ff)
		}
	}
	start := 0
	if token != "" {
		raw, _ := base64.StdEncoding.DecodeString(token)
		_, id, _ := strings.Cut(string(raw), "|")
		start = len(match)
		for i, ff := range match {
			if ff.ID == id {
				start = i + 1
			}
		}
	}
	page := match[min(start, len(match)):min(start+f.PageSize, len(match))]
	files := []any{}
	for _, ff := range page {
		files = append(files, map[string]any{
			"id": ff.ID, "name": ff.Name, "cid": ff.CID, "size": ff.Size, "number_of_files": 1,
			"mime_type": "application/octet-stream", "group_id": nil, "keyvalues": map[string]any{},
			"created_at": "2026-12-09T23:08:49.812Z", "expires_at": nil,
		})
	}
	var next any
	if len(page) > 0 {
		next = base64.StdEncoding.EncodeToString([]byte("2026-12-09T23:08:49.812+00:00|" + page[len(page)-1].ID))
	}
	fakeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"files": files, "next_page_token": next}})
}

// upload stores an uploaded file and answers as Pinata did: no
// is_duplicate field for a new file, and is_duplicate true with the
// existing file's id for bytes the account already holds under that CID.
func (f *FakePinata) upload(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength <= 0 {
		// Not observed: repinit always sends a length.
		fakeJSON(w, http.StatusLengthRequired, map[string]any{"error": "a length is required"})
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		fakeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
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
			fakeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		b, _ := io.ReadAll(p)
		if p.FormName() == "file" {
			data = b
		} else {
			fields[p.FormName()] = string(b)
		}
	}
	version := fields["cid_version"]
	if f.UploadAs != "" {
		version = f.UploadAs
	}
	p, ok := pinataProfiles[version]
	if !ok || fields["network"] != "public" || data == nil {
		// Not observed: repinit always sends a known profile, public.
		fakeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	c, size := f.importBytes(data, p)
	var held *PinataFile
	for i := range f.Files {
		if f.Files[i].CID == c {
			held = &f.Files[i]
		}
	}
	dup := held != nil
	if !dup {
		f.Files = append(f.Files, PinataFile{ID: f.newID(), CID: c, Name: fields["name"], Size: size, Data: data, Created: time.Now().UTC()})
		held = &f.Files[len(f.Files)-1]
	}
	id, name, created := held.ID, held.Name, held.Created
	if created.IsZero() {
		created = longAgo
	}
	f.Uploads = append(f.Uploads, PinataUpload{CIDVersion: fields["cid_version"], Name: fields["name"], CID: c, Duplicate: dup})
	stamp := created.Format("2006-01-02T15:04:05.000Z")
	a := map[string]any{
		"id": id, "user_id": "fake-user", "cid": c, "cid_version": version, "network": "public",
		"name": name, "size": size, "number_of_files": 1, "mime_type": "text/plain; charset=UTF-8",
		"vectorized": false, "created_at": stamp, "updated_at": stamp,
	}
	if dup {
		a["is_duplicate"] = true
	}
	w.Header().Set("Location", "https://uploads.pinata.cloud/v3/files/"+id)
	fakeJSON(w, http.StatusOK, map[string]any{"data": a})
}

func (f *FakePinata) delete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	for i, ff := range f.Files {
		if ff.ID == id {
			f.Files = append(f.Files[:i], f.Files[i+1:]...)
			f.Deleted = append(f.Deleted, id)
			fakeJSON(w, http.StatusOK, map[string]any{"data": nil})
			return
		}
	}
	// Not observed: a delete of an id the account does not hold.
	fakeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
}

func (f *FakePinata) gateways(w http.ResponseWriter, r *http.Request) {
	if f.NoGatewayScope {
		fakeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]any{
			"reason": "NO_SCOPES_FOUND", "details": "This key does not have the required scopes associated with it"}})
		return
	}
	rows := []any{}
	for i, d := range f.Domains {
		rows = append(rows, map[string]any{"id": fmt.Sprintf("fb4039ac-0f22-4806-b802-%012d", i),
			"created_at": "2026-12-09T23:06:12.876768Z", "domain": d, "restrict": true, "custom_domains": []any{}})
	}
	fakeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"count": len(rows), "rows": rows}})
}

// NotPinnedText is the dedicated gateway's answer, with HTTP 403, for a CID
// the account does not hold.
const NotPinnedText = "The owner of this gateway does not have this content pinned to their Pinata account. In order to view this content, please reach out to the owner. - ERR_ID:00006"

// gateway serves a file the account holds, as a restricted dedicated
// gateway did: the file's bytes, whatever format is asked for.
func (f *FakePinata) gateway(w http.ResponseWriter, r *http.Request) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.Calls = append(f.Calls, PinataCall{Kind: "gateway", At: time.Now()})
	if r.Header.Get("Authorization") != "" {
		f.JWTAtGateway = true
	}
	if f.Hook != nil {
		if a := f.Hook("gateway", r); a != nil {
			f.answer(w, a)
			return
		}
	}
	if f.GatewayLocked {
		w.Header().Set("Content-Type", "text/plain;charset=UTF-8")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, "This gateway requires an access key.")
		return
	}
	want := r.PathValue("cid")
	var data []byte
	held := false
	for _, ff := range f.Files {
		if ff.CID == want {
			data, held = ff.Data, true
		}
	}
	if n := f.NotServed[want]; n > 0 && held {
		f.NotServed[want] = n - 1
		held = false
	}
	if _, err := cid.Decode(want); err != nil || !held {
		w.Header().Set("Content-Type", "text/plain;charset=UTF-8")
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, NotPinnedText)
		return
	}
	if b, ok := f.Serve[want]; ok {
		data = b
	}
	w.Header().Set("Content-Type", http.DetectContentType(data))
	w.Write(data)
}

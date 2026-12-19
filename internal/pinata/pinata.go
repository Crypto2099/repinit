// Package pinata is a client for the parts of Pinata's API that pinning
// backups there needs: the account's file list, uploads, a delete by id,
// the gateway list, and reading a file back through the account's dedicated
// gateway. The answers it reads are the ones the real service gave in the
// live checks of 2026-12-09.
//
// The JWT is held in memory only. It goes to the API and upload hosts and
// never to a gateway, no redirect is ever followed, and it is removed, with
// its parts and the longer values in its payload, from any text an answer
// brings back before that text reaches an error.
package pinata

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crypto2099/repinit/internal/netutil"
)

// Pinata's API and upload hosts.
const (
	API     = "https://api.pinata.cloud"
	Uploads = "https://uploads.pinata.cloud"
)

// DefaultPace is the least time between the starts of two requests: 48 a
// minute, a margin under the 60 a minute the free plan allows (Pinata's
// limits page, read 2026-12-08).
const DefaultPace = 1250 * time.Millisecond

// ErrUnreachable wraps a failure to get any answer at all. Every further
// call would most likely fail the same way.
var ErrUnreachable = errors.New("cannot connect to Pinata")

// Client talks to one Pinata account. Its methods are safe for concurrent
// use, and every request any of them makes, to any host, waits its turn in
// one shared pace.
type Client struct {
	// API and Uploads are the base URLs of the API and upload hosts.
	API, Uploads string
	// GatewayBase, if set, is where files are read back instead of the
	// account's dedicated gateway, for tests.
	GatewayBase string
	// Idle bounds how long a call may go without progress. Zero means
	// three minutes.
	Idle time.Duration

	jwt     string
	secrets []string
	windows map[string]bool // every redactRun-byte stretch of the secrets
	hc      *http.Client
	pace    *pacer
}

// New returns a client for the account the JWT belongs to. pace is the
// least time between the starts of two requests.
func New(api, uploads, jwt string, pace time.Duration) *Client {
	return &Client{
		API:     strings.TrimRight(api, "/"),
		Uploads: strings.TrimRight(uploads, "/"),
		jwt:     jwt,
		secrets: secretsFrom(jwt),
		windows: windowsOf(secretsFrom(jwt)),
		hc: &http.Client{
			// A redirect is never followed: the JWT, or a gateway's
			// answer, would be taken from wherever it points.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		pace: &pacer{every: pace},
	}
}

// Error is an answer from Pinata that is not a success.
type Error struct {
	Status int
	// Reason is the answer's error reason, such as NO_SCOPES_FOUND, when
	// it gave one.
	Reason string
	// Message is Pinata's answer, cleaned and without secrets.
	Message string
	// Gateway is set for an answer from the dedicated gateway.
	Gateway bool
	// Code is the gateway's ERR_ID, such as 00006, when it gave one.
	Code string
	// RetryAfter is how long the answer asked to wait, if it said.
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	who := "Pinata"
	if e.Gateway {
		who = "Your Pinata gateway"
	}
	msg := ""
	if e.Message != "" {
		msg = ": " + e.Message
	}
	switch {
	case e.Status/100 == 3:
		return fmt.Sprintf("%s answered with a redirect (HTTP %d), which is not followed", who, e.Status)
	case e.Status == http.StatusUnauthorized && !e.Gateway:
		return fmt.Sprintf("Pinata did not accept the key (HTTP 401)%s", msg)
	case (e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden) && e.Gateway:
		return fmt.Sprintf("%s refused the request (HTTP %d)%s", who, e.Status, msg)
	case e.Status == http.StatusForbidden:
		return fmt.Sprintf("Pinata refused the request (HTTP 403)%s", msg)
	}
	return fmt.Sprintf("%s answered HTTP %d%s", who, e.Status, msg)
}

// Refused reports whether the API or the upload host refused the key or
// the request: HTTP 401, or HTTP 403 for a key without the needed
// permission or a plan that does not allow the call.
func Refused(err error) bool {
	var e *Error
	return errors.As(err, &e) && !e.Gateway && (e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden)
}

// NoScope reports whether Pinata said the key lacks the permission a call
// needs, as it answered a scoped key in the live check of 2026-12-09.
func NoScope(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusForbidden && e.Reason == "NO_SCOPES_FOUND"
}

// Busy reports whether Pinata answered that it is limiting requests or is
// unavailable for now.
func Busy(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// NotInAccount reports whether the dedicated gateway said the account does
// not hold the CID. It answered a CID the account did not hold with HTTP
// 403 and a text ending "ERR_ID:00006" in the live check of 2026-12-09.
func NotInAccount(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Gateway && e.Status == http.StatusForbidden && e.Code == "00006"
}

// GatewayRefused reports whether the dedicated gateway refused a read for
// a reason other than the CID not being the account's, which is what a
// gateway with access controls would do.
func GatewayRefused(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Gateway && (e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden) && e.Code != "00006"
}

// File is one entry in the account's file list.
type File struct {
	ID, CID, Name string
	// Size is the size of the file's DAG, which Pinata counts toward the
	// plan, not the file's own length.
	Size int64
}

// ListPage returns one page of the account's public files, only those
// whose CID text is cid if cid is not empty, and the token for the next
// page, which is empty at the end of the list. The filter matches the
// CID's text: a CIDv0 file is not listed under its CIDv1 form.
func (c *Client) ListPage(ctx context.Context, cidText, pageToken string) ([]File, string, error) {
	q := url.Values{}
	if cidText != "" {
		q.Set("cid", cidText)
	}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	u := c.API + "/v3/files/public"
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	b, err := c.json(ctx, call{method: http.MethodGet, url: u, auth: true})
	if err != nil {
		return nil, "", err
	}
	files, next, err := parseFileList(b)
	if err != nil {
		return nil, "", fmt.Errorf("Pinata's file list could not be read: %w", err)
	}
	return files, next, nil
}

// Uploaded is Pinata's answer to an upload. The live answers of
// 2026-12-09 carried id, user_id, cid, cid_version, network, name, size,
// number_of_files, mime_type, vectorized, created_at and updated_at, some
// also streamable, and a duplicate's also is_duplicate.
type Uploaded struct {
	ID, CID string
	// Name is the file's name in the account, "" if the answer gave none.
	Name string
	// Duplicate is Pinata's is_duplicate flag, nil when the answer has
	// none. Pinata left it out of the answer to a new file, and answered
	// the same bytes again with true and the first upload's id.
	Duplicate *bool
	// Size is the DAG's size as Pinata counts it.
	Size int64
	// Created is the answer's created_at, zero if it gave none that could
	// be read. A duplicate's is the existing file's.
	Created time.Time
	// Date is the answer's Date header, Pinata's time of answering, zero
	// if it had none that could be read.
	Date time.Time
}

// ErrUploadAnswer means Pinata answered an upload with a success that
// could not be read, so a file may have been made without its id known.
var ErrUploadAnswer = errors.New("Pinata's answer to the upload could not be read")

// Upload sends size bytes from r as a public file called name, with the
// import profile cidVersion, and the file part typed partType. The body is
// sent with its exact length. r is read only while the request is sent.
func (c *Client) Upload(ctx context.Context, name, cidVersion, partType string, r io.Reader, size int64) (Uploaded, error) {
	fields := [][2]string{{"network", "public"}, {"name", name}, {"cid_version", cidVersion}}
	body, n, ctype, err := uploadBody(fields, name, partType, r, size)
	if err != nil {
		return Uploaded{}, err
	}
	b, h, err := c.read(ctx, call{method: http.MethodPost, url: c.Uploads + "/v3/files", body: body, length: n, ctype: ctype, auth: true})
	if err != nil {
		return Uploaded{}, err
	}
	up, err := parseUpload(b)
	if t, derr := http.ParseTime(h.Get("Date")); derr == nil {
		up.Date = t
	}
	if err != nil {
		return up, fmt.Errorf("%w: %v", ErrUploadAnswer, err)
	}
	return up, nil
}

// Delete deletes the account's public file with the given id. The answer's
// body is not relied on; Pinata answered 200 {"data":null} in the live
// check of 2026-12-09.
func (c *Client) Delete(ctx context.Context, id string) error {
	if !ValidID(id) {
		return fmt.Errorf("%q is not a file id", id)
	}
	_, err := c.json(ctx, call{method: http.MethodDelete, url: c.API + "/v3/files/public/" + url.PathEscape(id), auth: true})
	return err
}

// ValidID reports whether id has the shape of a Pinata file id, so it can
// go into a path without changing what the path names.
func ValidID(id string) bool { return validID.MatchString(id) }

var validID = regexp.MustCompile(`^[0-9A-Za-z-]{8,64}$`)

// Gateway is one of the account's dedicated gateways.
type Gateway struct {
	ID, Domain string
}

// Gateways lists the account's dedicated gateways.
func (c *Client) Gateways(ctx context.Context) ([]Gateway, error) {
	b, err := c.json(ctx, call{method: http.MethodGet, url: c.API + "/v3/gateways", auth: true})
	if err != nil {
		return nil, err
	}
	gws, err := parseGateways(b)
	if err != nil {
		return nil, fmt.Errorf("Pinata's gateway list could not be read: %w", err)
	}
	return gws, nil
}

// GatewayBaseFor returns where files are read back for a gateway domain
// from the gateway list: GatewayBase if it is set, or else the domain's
// host under mypinata.cloud. A domain that is not a host name is refused.
func (c *Client) GatewayBaseFor(domain string) (string, error) {
	if c.GatewayBase != "" {
		return strings.TrimRight(c.GatewayBase, "/"), nil
	}
	b, ok := gatewayFromAPI(domain)
	if !ok {
		return "", errors.New("Pinata listed a gateway whose name is not a host name")
	}
	return b, nil
}

// Read opens the file under cidText through the gateway at base, asking
// for the file's bytes. The dedicated gateway ignores ?format=car and
// ?format=raw and answers with the file's bytes either way (live check,
// 2026-12-09), so none is asked for. No JWT is sent. The caller closes the
// body.
func (c *Client) Read(ctx context.Context, base, cidText string) (io.ReadCloser, error) {
	resp, idle, err := c.send(ctx, call{method: http.MethodGet, url: base + "/ipfs/" + url.PathEscape(cidText), gateway: true})
	if err != nil {
		return nil, err
	}
	return &idleBody{r: idle.Reader(resp.Body), c: resp.Body, idle: idle}, nil
}

type idleBody struct {
	r    io.Reader
	c    io.Closer
	idle *netutil.IdleTimeout
}

func (b *idleBody) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *idleBody) Close() error {
	b.idle.Stop()
	return b.c.Close()
}

// call is one request.
type call struct {
	method, url string
	body        io.Reader
	length      int64
	ctype       string
	auth        bool // send the JWT
	gateway     bool // the dedicated gateway answers
}

// json makes a call and returns the answer's body, at most 1 MiB.
func (c *Client) json(ctx context.Context, k call) ([]byte, error) {
	b, _, err := c.read(ctx, k)
	return b, err
}

// read makes a call and returns the answer's body, at most 1 MiB, and its
// header.
func (c *Client) read(ctx context.Context, k call) ([]byte, http.Header, error) {
	resp, idle, err := c.send(ctx, k)
	if err != nil {
		return nil, nil, err
	}
	defer idle.Stop()
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(idle.Reader(resp.Body), 1<<20))
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("%w: reading Pinata's answer: %v", ErrUnreachable, c.scrub(err.Error(), 300))
	}
	return b, resp.Header, nil
}

func (c *Client) idle() time.Duration {
	if c.Idle > 0 {
		return c.Idle
	}
	return 3 * time.Minute
}

// send makes one paced request and returns the answer if it is a success.
// The caller stops the idle timeout and closes the body.
func (c *Client) send(ctx context.Context, k call) (*http.Response, *netutil.IdleTimeout, error) {
	if err := c.pace.wait(ctx); err != nil {
		return nil, nil, err
	}
	rctx, idle := netutil.WithIdleTimeout(ctx, c.idle())
	body := k.body
	if body != nil {
		body = idle.Reader(body)
	}
	req, err := http.NewRequestWithContext(rctx, k.method, k.url, body)
	if err != nil {
		idle.Stop()
		return nil, nil, err
	}
	if k.length > 0 {
		req.ContentLength = k.length
	}
	if k.ctype != "" {
		req.Header.Set("Content-Type", k.ctype)
	}
	if k.auth && !k.gateway {
		req.Header.Set("Authorization", "Bearer "+c.jwt)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		idle.Stop()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		host := req.URL.Host
		if idle.Fired() {
			return nil, nil, fmt.Errorf("%w: %s did not answer within %s", ErrUnreachable, host, c.idle())
		}
		return nil, nil, fmt.Errorf("%w at %s: %s", ErrUnreachable, host, c.scrub(err.Error(), 300))
	}
	if resp.StatusCode/100 == 2 {
		return resp, idle, nil
	}
	defer idle.Stop()
	defer resp.Body.Close()
	e := &Error{Status: resp.StatusCode, Gateway: k.gateway}
	if resp.StatusCode/100 != 3 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		e.Reason, e.Message = c.message(b)
		if m := errID.FindStringSubmatch(string(b)); m != nil {
			e.Code = m[1]
		}
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && secs > 0 {
		e.RetryAfter = time.Duration(secs) * time.Second
	}
	return nil, nil, e
}

var errID = regexp.MustCompile(`ERR_ID:(\d+)`)

// message reads an error answer: the error's reason and a message made of
// whatever the answer says, cleaned for printing and then with secrets
// removed. Cleaning comes first, because it drops invisible characters: a
// secret split by one would pass the removal and be joined again after.
// Pinata answered errors as {"error":"..."}, as {"error":{"reason":...,
// "details":...,"message":...}} and, from the gateway, as plain text.
func (c *Client) message(b []byte) (reason, msg string) {
	var v any
	if json.Unmarshal(b, &v) == nil {
		var parts []string
		switch e := jget(v, "error").(type) {
		case string:
			parts = append(parts, e)
		case map[string]any:
			reason = jstr(e, "reason")
			for _, k := range []string{"reason", "details", "message"} {
				if s := jstr(e, k); s != "" {
					parts = append(parts, s)
				}
			}
		}
		if len(parts) == 0 {
			if s := jstr(v, "message"); s != "" {
				parts = append(parts, s)
			}
		}
		if len(parts) == 0 {
			out, _ := scrubJSON(v)
			j, _ := json.Marshal(out)
			parts = append(parts, string(j))
		}
		msg = strings.Join(parts, ": ")
	} else {
		msg = strings.TrimSpace(string(b))
	}
	return c.scrub(reason, 100), c.scrub(msg, 300)
}

// scrub cleans s for printing, removes secrets from it, and only then cuts
// it to n characters, so that no secret is left cut in half where the
// removal cannot find it.
func (c *Client) scrub(s string, n int) string {
	return netutil.Clean(c.redact(netutil.Clean(s, len(s))), n)
}

// Scrub is scrub, for text that did not come through the client.
func (c *Client) Scrub(s string, n int) string { return c.scrub(s, n) }

// Redact removes the JWT, its parts and the longer values in its payload
// from s, and every stretch of redactRun or more characters that also
// occurs in one of them.
func (c *Client) Redact(s string) string { return c.redact(s) }

// redactRun is the shortest stretch of a secret that is removed wherever
// it stands, so that a secret echoed in pieces, split by a space, a line
// break or an escape, leaves no piece longer than redactRun-1 characters.
const redactRun = 12

func (c *Client) redact(s string) string {
	for _, x := range c.secrets {
		s = strings.ReplaceAll(s, x, "<redacted>")
	}
	if len(c.windows) == 0 || len(s) < redactRun {
		return s
	}
	cover := make([]bool, len(s))
	found := false
	for i := 0; i+redactRun <= len(s); i++ {
		if c.windows[s[i:i+redactRun]] {
			for k := i; k < i+redactRun; k++ {
				cover[k] = true
			}
			found = true
		}
	}
	if !found {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if !cover[i] {
			b.WriteByte(s[i])
			i++
			continue
		}
		b.WriteString("<redacted>")
		for i < len(s) && cover[i] {
			i++
		}
	}
	return b.String()
}

// windowsOf lists every stretch of redactRun bytes in the secrets that is
// plain ASCII, so a match never cuts a character in two.
func windowsOf(secrets []string) map[string]bool {
	out := map[string]bool{}
	for _, x := range secrets {
		for i := 0; i+redactRun <= len(x); i++ {
			w := x[i : i+redactRun]
			ascii := true
			for k := 0; k < len(w); k++ {
				if w[k] >= 0x80 {
					ascii = false
					break
				}
			}
			if ascii {
				out[w] = true
			}
		}
	}
	return out
}

// secretsFrom lists the strings to remove from text: the token, each part
// of it, the longer values in its payload (keys, ids, an email), and any
// extra secrets given. Longer ones come first, so a whole token is
// replaced before its parts.
func secretsFrom(token string, extra ...string) []string {
	out := []string{}
	if token != "" {
		out = append(out, token)
	}
	for _, x := range extra {
		if x != "" {
			out = append(out, x)
		}
	}
	parts := strings.Split(token, ".")
	for _, p := range parts {
		if len(p) >= 8 && len(parts) > 1 {
			out = append(out, p)
		}
	}
	if len(parts) == 3 {
		if raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "=")); err == nil {
			var v any
			if json.Unmarshal(raw, &v) == nil {
				var walk func(any)
				walk = func(v any) {
					switch x := v.(type) {
					case map[string]any:
						for _, e := range x {
							walk(e)
						}
					case []any:
						for _, e := range x {
							walk(e)
						}
					case string:
						if len(x) >= 16 || (len(x) >= 6 && strings.Contains(x, "@")) {
							out = append(out, x)
						}
					}
				}
				walk(v)
			}
		}
	}
	n := len(out)
	for i := 0; i < n; i++ {
		if q := url.QueryEscape(out[i]); q != out[i] {
			out = append(out, q)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// LooksLikeJWT reports whether s has a JWT's shape: three non-empty parts
// separated by dots, each of base64url characters. Pinata shows a key's
// JWT beside its API key and secret, which have neither dots nor this
// shape.
func LooksLikeJWT(s string) bool {
	parts := strings.Split(strings.TrimSpace(s), ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if p == "" || !base64url.MatchString(p) {
			return false
		}
	}
	return true
}

var base64url = regexp.MustCompile(`^[A-Za-z0-9_-]+=*$`)

// scrubJSON hides the values of fields whose names suggest a secret, such
// as a gateway's access tokens or an API key, and reports whether any were.
func scrubJSON(v any) (any, bool) {
	hid := false
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			if secretField(k) && e != nil {
				if _, isStr := e.(string); isStr {
					out[k] = "(hidden)"
					hid = true
					continue
				}
			}
			var h bool
			out[k], h = scrubJSON(e)
			hid = hid || h
		}
		return out, hid
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			var h bool
			out[i], h = scrubJSON(e)
			hid = hid || h
		}
		return out, hid
	}
	return v, false
}

func secretField(k string) bool {
	k = strings.ToLower(k)
	switch k {
	case "value", "key", "token", "jwt", "access_token", "accesstoken", "scopedkeykey", "email":
		return true
	}
	return strings.Contains(k, "secret") || strings.Contains(k, "password") || strings.HasSuffix(k, "_key") || strings.HasSuffix(k, "jwt")
}

// uploadBody builds a multipart body with fields and then the file part,
// and returns it with its exact length, so the upload is not sent chunked.
// The file's bytes are read from file as the body is sent.
func uploadBody(fields [][2]string, filename, partType string, file io.Reader, size int64) (io.Reader, int64, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return nil, 0, "", err
		}
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, filename))
	h.Set("Content-Type", partType)
	if _, err := mw.CreatePart(h); err != nil {
		return nil, 0, "", err
	}
	head := buf.Len()
	if err := mw.Close(); err != nil {
		return nil, 0, "", err
	}
	all := buf.Bytes()
	pre, tail := all[:head], all[head:]
	body := io.MultiReader(bytes.NewReader(pre), io.LimitReader(file, size), bytes.NewReader(tail))
	return body, int64(len(pre)) + size + int64(len(tail)), mw.FormDataContentType(), nil
}

// pacer spaces the starts of requests, across goroutines.
type pacer struct {
	mu    sync.Mutex
	every time.Duration
	next  time.Time
}

func (p *pacer) wait(ctx context.Context) error {
	p.mu.Lock()
	at := p.next
	if now := time.Now(); at.Before(now) {
		at = now
	}
	p.next = at.Add(p.every)
	p.mu.Unlock()
	t := time.NewTimer(time.Until(at))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// The answers are read leniently: each parser looks in the places the docs
// and the SDK disagree about.

// parseFileList returns the files listed and the next_page_token, which is
// empty when the answer says there are no more pages. Pinata gave a token
// on each page that held files and null on the empty page after the last.
func parseFileList(b []byte) ([]File, string, error) {
	v, err := decode(b)
	if err != nil {
		return nil, "", err
	}
	d := jget(v, "data")
	list, ok := jarr(d, "files")
	if !ok {
		if list, ok = jarr(v, "files"); !ok {
			return nil, "", errors.New("no files array in data.files or files")
		}
		d = v
	}
	next := jstr(d, "next_page_token")
	if t := jget(d, "next_page_token"); t != nil && next == "" {
		if _, isStr := t.(string); !isStr {
			next = fmt.Sprint(t)
		}
	}
	var out []File
	for _, e := range list {
		size, _ := jint(jget(e, "size"))
		out = append(out, File{ID: jstr(e, "id"), CID: jstr(e, "cid"), Name: jstr(e, "name"), Size: size})
	}
	return out, next, nil
}

func parseUpload(b []byte) (Uploaded, error) {
	v, err := decode(b)
	if err != nil {
		return Uploaded{}, err
	}
	d := jget(v, "data")
	if d == nil {
		d = v
	}
	u := Uploaded{ID: jstr(d, "id"), CID: jstr(d, "cid"), Name: jstr(d, "name")}
	u.Size, _ = jint(jget(d, "size"))
	if t, err := time.Parse(time.RFC3339Nano, jstr(d, "created_at")); err == nil {
		u.Created = t
	}
	// The v3 upload answer spells the flag is_duplicate; the legacy
	// pinFileToIPFS answer spelled it isDuplicate. Either one true makes it
	// a duplicate; it is false only if one says false and neither says
	// true.
	for _, k := range []string{"is_duplicate", "isDuplicate"} {
		x, ok := jget(d, k).(bool)
		switch {
		case !ok:
		case x || u.Duplicate == nil:
			u.Duplicate = &x
		}
	}
	if u.ID == "" || u.CID == "" {
		return u, errors.New("no id or cid in the answer")
	}
	return u, nil
}

func parseGateways(b []byte) ([]Gateway, error) {
	v, err := decode(b)
	if err != nil {
		return nil, err
	}
	for _, path := range [][]string{{"data", "rows"}, {"data", "gateways"}, {"rows"}, {"data"}} {
		if list, ok := jarr(v, path...); ok {
			var out []Gateway
			for _, e := range list {
				g := Gateway{ID: jstr(e, "id"), Domain: jstr(e, "domain")}
				if g.Domain != "" {
					out = append(out, g)
				}
			}
			return out, nil
		}
	}
	return nil, errors.New("no gateway array in data.rows, data.gateways, rows or data")
}

// gatewayFromAPI turns a domain from the gateway list into a base URL: a
// single label is a subdomain of mypinata.cloud, and anything that is not
// a host name is refused.
func gatewayFromAPI(domain string) (string, bool) {
	h := strings.ToLower(strings.TrimSpace(domain))
	if !strings.Contains(h, ".") {
		h += ".mypinata.cloud"
	}
	if len(h) > maxGatewayLen || !isHostName(h) {
		return "", false
	}
	return "https://" + h, true
}

// maxGatewayLen is the longest gateway host accepted. Pinata's gateway
// hosts are about 50 characters; a JWT is several hundred.
const maxGatewayLen = 120

var hostLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

func isHostName(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for _, l := range strings.Split(h, ".") {
		if !hostLabel.MatchString(l) {
			return false
		}
	}
	return true
}

func decode(b []byte) (any, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func jget(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func jstr(v any, path ...string) string {
	s, _ := jget(v, path...).(string)
	return s
}

func jarr(v any, path ...string) ([]any, bool) {
	a, ok := jget(v, path...).([]any)
	return a, ok
}

// jint reads a whole number that is not negative, written as a number or
// as a string of digits.
func jint(v any) (int64, bool) {
	var s string
	switch x := v.(type) {
	case json.Number:
		s = x.String()
	case string:
		s = x
	default:
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n >= 0
}

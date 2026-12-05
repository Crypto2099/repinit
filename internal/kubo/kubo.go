// Package kubo is a client for the RPC API of a Kubo node, which is also
// what IPFS Desktop runs.
package kubo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	gocid "github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/netutil"
)

// DefaultAPI is where Kubo and IPFS Desktop listen by default.
const DefaultAPI = "http://127.0.0.1:5001"

// Client talks to one node. Every RPC call is a POST; Kubo answers a GET
// with 405.
type Client struct {
	Base string
	// Name says who answers, in messages: empty for a node, or the name of
	// a service that offers the same API, such as "Filebase".
	Name string
	// Auth, if set, is the node's API secret, in any of the forms Kubo's
	// API.Authorizations AuthSecret takes: "bearer:TOKEN", "basic:USER:PASS",
	// or a bare token. It is never logged.
	Auth string
	HTTP *http.Client
	// Idle bounds how long a call may go without progress.
	Idle time.Duration
}

// New returns a client for an API address given as a URL
// ("http://192.168.1.20:5001"), a host and port ("192.168.1.20:5001"), or a
// multiaddr as IPFS Desktop shows it ("/ip4/192.168.1.20/tcp/5001").
func New(addr string) (*Client, error) {
	base, err := NormalizeAddr(addr)
	if err != nil {
		return nil, err
	}
	return &Client{Base: base, HTTP: &http.Client{}, Idle: 3 * time.Minute}, nil
}

// NormalizeAddr turns the forms New accepts into a base URL.
func NormalizeAddr(addr string) (string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return DefaultAPI, nil
	}
	if strings.HasPrefix(addr, "/") {
		parts := strings.Split(strings.Trim(addr, "/"), "/")
		if len(parts) < 4 || parts[2] != "tcp" {
			return "", fmt.Errorf("cannot read the address %q; expected something like /ip4/127.0.0.1/tcp/5001", addr)
		}
		host := parts[1]
		switch parts[0] {
		case "ip4", "dns", "dns4", "dns6":
		case "ip6":
			host = "[" + host + "]"
		default:
			return "", fmt.Errorf("cannot read the address %q", addr)
		}
		return "http://" + host + ":" + parts[3], nil
	}
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	u, err := url.Parse(addr)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("cannot read the address %q", addr)
	}
	if u.Port() == "" {
		u.Host += ":5001"
	}
	return u.Scheme + "://" + u.Host, nil
}

// authHeader turns an API secret into an Authorization header value.
func authHeader(secret string) string {
	secret = strings.TrimSpace(secret)
	switch {
	case secret == "":
		return ""
	case strings.HasPrefix(strings.ToLower(secret), "bearer:"):
		return "Bearer " + secret[len("bearer:"):]
	case strings.HasPrefix(strings.ToLower(secret), "basic:"):
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(secret[len("basic:"):]))
	}
	return "Bearer " + secret
}

// ErrUnreachable wraps a failure to connect at all. Every further call
// would fail the same way.
var ErrUnreachable = errors.New("cannot connect")

// scrub removes the API secret from text that came back from the other
// end, in case an error message repeats it, so it cannot reach the
// manifest, the log or the screen.
func (c *Client) scrub(s string) string {
	secret := strings.TrimSpace(c.Auth)
	if i := strings.IndexByte(secret, ':'); i >= 0 && (strings.EqualFold(secret[:i], "bearer") || strings.EqualFold(secret[:i], "basic")) {
		secret = secret[i+1:]
	}
	if len(secret) < 4 {
		return s
	}
	return strings.ReplaceAll(s, secret, "<token>")
}

// who names the other end in messages.
func (c *Client) who() string {
	if c.Name == "" {
		return "the IPFS node"
	}
	return c.Name
}

// Error is an unsuccessful RPC response.
type Error struct {
	Status  int
	Message string
	// Service is the Client's Name: empty for a node.
	Service string
	// RetryAfter is how long the answer asked to wait before trying again,
	// if it said.
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e.Service != "" {
		switch {
		case (e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden) && e.Message != "":
			return fmt.Sprintf("%s refused the request (HTTP %d): %s", e.Service, e.Status, e.Message)
		case e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden:
			return fmt.Sprintf("%s refused the token (HTTP %d)", e.Service, e.Status)
		case e.Message != "":
			return fmt.Sprintf("%s error (HTTP %d): %s", e.Service, e.Status, e.Message)
		}
		return fmt.Sprintf("%s error (HTTP %d)", e.Service, e.Status)
	}
	switch e.Status {
	case http.StatusUnauthorized:
		return "the IPFS node needs an API password (HTTP 401)"
	case http.StatusForbidden:
		return "the IPFS node refused the request (HTTP 403); its API may only accept requests from certain origins"
	}
	if e.Message != "" {
		return fmt.Sprintf("IPFS node error (HTTP %d): %s", e.Status, e.Message)
	}
	return fmt.Sprintf("IPFS node error (HTTP %d)", e.Status)
}

func (c *Client) post(ctx context.Context, cmd string, q url.Values, body io.Reader, contentType string) (*http.Response, *netutil.IdleTimeout, error) {
	ctx, idle := netutil.WithIdleTimeout(ctx, c.Idle)
	return c.postIdle(ctx, idle, cmd, q, body, contentType)
}

// postIdle is post with an idle timeout the caller made, so that progress
// the caller sees, such as an upload, can restart it. ctx must be the one
// WithIdleTimeout returned with idle.
func (c *Client) postIdle(ctx context.Context, idle *netutil.IdleTimeout, cmd string, q url.Values, body io.Reader, contentType string) (*http.Response, *netutil.IdleTimeout, error) {
	u := c.Base + "/api/v0/" + cmd
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, body)
	if err != nil {
		idle.Stop()
		return nil, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if h := authHeader(c.Auth); h != "" {
		req.Header.Set("Authorization", h)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		idle.Stop()
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		if idle.Fired() {
			return nil, nil, fmt.Errorf("%s did not answer within %s", c.who(), c.Idle)
		}
		return nil, nil, fmt.Errorf("%w to %s at %s: %w", ErrUnreachable, c.who(), c.Base, err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		defer idle.Stop()
		var e struct{ Message string }
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if json.Unmarshal(b, &e) != nil {
			e.Message = strings.TrimSpace(string(b))
		}
		ke := &Error{Status: resp.StatusCode, Message: netutil.Clean(c.scrub(e.Message), 300), Service: c.Name}
		if secs, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && secs > 0 {
			ke.RetryAfter = time.Duration(secs) * time.Second
		}
		return nil, nil, ke
	}
	return resp, idle, nil
}

// Version returns the node's Kubo version.
func (c *Client) Version(ctx context.Context) (string, error) {
	resp, idle, err := c.post(ctx, "version", nil, nil, "")
	if err != nil {
		return "", err
	}
	defer idle.Stop()
	defer resp.Body.Close()
	var v struct{ Version string }
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&v); err != nil {
		return "", fmt.Errorf("unexpected answer from %s: %w", c.who(), err)
	}
	return v.Version, nil
}

// ID returns the node's peer ID, which stays the same when the node is
// reached at another address.
func (c *Client) ID(ctx context.Context) (string, error) {
	resp, idle, err := c.post(ctx, "id", nil, nil, "")
	if err != nil {
		return "", err
	}
	defer idle.Stop()
	defer resp.Body.Close()
	var v struct{ ID string }
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&v); err != nil || v.ID == "" {
		return "", fmt.Errorf("unexpected answer from %s to id: %v", c.who(), err)
	}
	return v.ID, nil
}

// PinCheck reports whether cid is pinned recursively. A CID that is not
// pinned is not an error: Kubo answers HTTP 500 with "is not pinned". Only
// an entry for cid itself counts, in either CID version, so an answer about
// some other pin is never taken for this one.
func (c *Client) PinCheck(ctx context.Context, cid string) (bool, error) {
	want, err := gocid.Decode(cid)
	if err != nil {
		return false, err
	}
	q := url.Values{"arg": {cid}, "type": {"recursive"}}
	resp, idle, err := c.post(ctx, "pin/ls", q, nil, "")
	if err != nil {
		var ke *Error
		if errors.As(err, &ke) && strings.Contains(ke.Message, "is not pinned") {
			return false, nil
		}
		return false, err
	}
	defer idle.Stop()
	defer resp.Body.Close()
	var v struct {
		Keys map[string]struct{ Type string }
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&v); err != nil {
		return false, fmt.Errorf("unexpected answer from %s to pin/ls: %w", c.who(), err)
	}
	for key, k := range v.Keys {
		got, err := gocid.Decode(key)
		if err == nil && k.Type == "recursive" && got.Type() == want.Type() && string(got.Hash()) == string(want.Hash()) {
			return true, nil
		}
	}
	return false, nil
}

// PinAdd pins a CID recursively, fetching its blocks over the network if the
// node does not have them. It returns once the pin is complete.
//
// Kubo reports progress every 500 ms whether or not anything was fetched, so
// only a rising block count counts as progress: a node that cannot find the
// content keeps reporting the same number, and the idle timeout ends the
// call.
func (c *Client) PinAdd(ctx context.Context, cid string) error {
	q := url.Values{"arg": {cid}, "recursive": {"true"}, "progress": {"true"}}
	resp, idle, err := c.post(ctx, "pin/add", q, nil, "")
	if err != nil {
		return err
	}
	defer idle.Stop()
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	pinned := false
	last := -1
	for {
		var msg struct {
			Pins     []string
			Progress int
			Message  string
			Type     string
		}
		if err := dec.Decode(&msg); err == io.EOF {
			break
		} else if err != nil {
			if idle.Fired() {
				return fmt.Errorf("%s found no more of %s for %s", c.who(), cid, c.Idle)
			}
			return fmt.Errorf("reading pin/add answer: %w", err)
		}
		if msg.Type == "error" {
			return &Error{Status: http.StatusInternalServerError, Message: netutil.Clean(c.scrub(msg.Message), 300), Service: c.Name}
		}
		if msg.Progress > last {
			last = msg.Progress
			idle.Touch()
		}
		if len(msg.Pins) > 0 {
			pinned = true
		}
	}
	if e := resp.Trailer.Get("X-Stream-Error"); e != "" {
		return &Error{Status: http.StatusInternalServerError, Message: netutil.Clean(c.scrub(e), 300), Service: c.Name}
	}
	if !pinned {
		return fmt.Errorf("%s did not confirm the pin for %s", c.who(), cid)
	}
	return nil
}

// DagExport streams the DAG under cid as a CAR. The caller closes the body
// and must verify what it reads: a failure partway through shows up only as
// a short stream.
//
// With local set, the node uses only blocks it already holds and fails at
// once on a missing one instead of searching the network, so a complete
// export proves the node itself has the content.
func (c *Client) DagExport(ctx context.Context, cid string, local bool) (io.ReadCloser, error) {
	q := url.Values{"arg": {cid}, "progress": {"false"}}
	if local {
		q.Set("offline", "true")
	}
	resp, idle, err := c.post(ctx, "dag/export", q, nil, "")
	if err != nil {
		return nil, err
	}
	return &idleBody{Reader: idle.Reader(resp.Body), body: resp.Body, idle: idle}, nil
}

type idleBody struct {
	io.Reader
	body io.Closer
	idle *netutil.IdleTimeout
}

func (b *idleBody) Close() error {
	b.idle.Stop()
	return b.body.Close()
}

// ImportedRoot is one root reported by dag/import.
type ImportedRoot struct {
	CID      string
	PinError string
}

// DagImport uploads a CAR and pins its roots.
//
// Kubo answers only once the whole upload is in, so the idle clock is
// restarted by the upload itself: a large CAR going slowly to a node on
// another machine is progress, not a stall.
func (c *Client) DagImport(ctx context.Context, carPath string) ([]ImportedRoot, error) {
	f, err := os.Open(carPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ctx, idle := netutil.WithIdleTimeout(ctx, c.Idle)
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	// The reader is made here, not in the goroutine, which would otherwise
	// read idle while postIdle's answer is assigned to it.
	upload := idle.Reader(f)
	go func() {
		part, err := mw.CreateFormFile("file", filepath.Base(carPath))
		if err == nil {
			_, err = io.Copy(part, upload)
		}
		if err == nil {
			err = mw.Close()
		}
		pw.CloseWithError(err)
	}()
	q := url.Values{"pin-roots": {"true"}}
	resp, idle, err := c.postIdle(ctx, idle, "dag/import", q, pr, mw.FormDataContentType())
	if err != nil {
		pr.CloseWithError(err)
		return nil, err
	}
	defer idle.Stop()
	defer resp.Body.Close()
	var roots []ImportedRoot
	dec := json.NewDecoder(idle.Reader(resp.Body))
	for {
		var msg struct {
			Root *struct {
				Cid struct {
					Slash string `json:"/"`
				}
				PinErrorMsg string
			}
			Message string
			Type    string
		}
		if err := dec.Decode(&msg); err == io.EOF {
			break
		} else if err != nil {
			return roots, fmt.Errorf("reading dag/import answer: %w", err)
		}
		if msg.Type == "error" {
			return roots, &Error{Status: http.StatusInternalServerError, Message: netutil.Clean(c.scrub(msg.Message), 300), Service: c.Name}
		}
		if msg.Root != nil {
			roots = append(roots, ImportedRoot{CID: msg.Root.Cid.Slash, PinError: c.scrub(msg.Root.PinErrorMsg)})
		}
	}
	return roots, nil
}

// BlockGet returns the block cid names, as raw bytes. The caller must check
// them against the CID. A block larger than max is refused unread.
func (c *Client) BlockGet(ctx context.Context, cid string, max int64) ([]byte, error) {
	resp, idle, err := c.post(ctx, "block/get", url.Values{"arg": {cid}}, nil, "")
	if err != nil {
		return nil, err
	}
	defer idle.Stop()
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(idle.Reader(resp.Body), max+1))
	if err != nil {
		if idle.Fired() {
			return nil, fmt.Errorf("%s stopped sending block %s for %s", c.who(), cid, c.Idle)
		}
		return nil, fmt.Errorf("reading block %s from %s: %w", cid, c.who(), err)
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%s sent more than %d bytes for block %s", c.who(), max, cid)
	}
	return data, nil
}

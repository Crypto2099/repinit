// Package blockfrost is a read-only client for Blockfrost's IPFS API.
//
// It calls only GET /ipfs/pin/list and GET /ipfs/gateway/{path}. It has no
// way to add, pin or unpin anything, by design: removing a pin at Blockfrost
// gains the user nothing and could remove the last copy of their content.
package blockfrost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"github.com/crypto2099/repinit/internal/netutil"
)

// DefaultBaseURL is Blockfrost's IPFS API.
const DefaultBaseURL = "https://ipfs.blockfrost.io/api/v0"

// PageSize is the largest page pin/list returns.
const PageSize = 100

// Client talks to Blockfrost's IPFS API. The project ID is held only in
// memory and sent only in the project_id header; it never appears in a URL,
// an error or a log line.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	// Backoff is the first retry delay after a 429 or 5xx; it doubles on
	// each retry. Tests set it short.
	Backoff time.Duration
	// Idle bounds how long a request may wait for an answer, or a download
	// may go without receiving data.
	Idle time.Duration

	projectID string
	limiter   *rate.Limiter
}

// New returns a client for the given project ID. Blockfrost allows 10
// requests a second per IP; the client stays at that rate.
func New(projectID string) *Client {
	return &Client{
		BaseURL:   DefaultBaseURL,
		HTTP:      &http.Client{CheckRedirect: sameSiteRedirect},
		Backoff:   2 * time.Second,
		Idle:      2 * time.Minute,
		projectID: strings.TrimSpace(projectID),
		limiter:   rate.NewLimiter(rate.Limit(10), 10),
	}
}

// sameSiteRedirect refuses a redirect to another host or from https to
// http. Go forwards custom headers such as project_id on every redirect, so
// following one off Blockfrost's site would hand the project ID to whoever
// runs the other end.
func sameSiteRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("Blockfrost redirected too many times")
	}
	first := via[0].URL
	if req.URL.Host != first.Host || (first.Scheme == "https" && req.URL.Scheme != "https") {
		return fmt.Errorf("Blockfrost redirected to %s://%s; not following, so the project ID is not sent there", req.URL.Scheme, req.URL.Host)
	}
	return nil
}

// LooksLikeIPFSProjectID reports whether id has the shape of a Blockfrost
// IPFS project ID: "ipfs" followed by letters and digits. A Cardano project
// ID starts with the network name instead ("mainnet", "preprod", "preview").
func LooksLikeIPFSProjectID(id string) bool {
	id = strings.TrimSpace(id)
	return strings.HasPrefix(id, "ipfs") && looksLikeID(id[len("ipfs"):], len(id))
}

// LooksLikeProjectID reports whether s has the shape of any Blockfrost
// project ID, IPFS or Cardano: the network name and 32 letters and digits.
// It is used to keep an ID pasted at the wrong prompt from being sent
// anywhere or logged, so it allows a little slack in the length, but not so
// much that a host name such as ipfsnode01 is refused.
func LooksLikeProjectID(s string) bool {
	s = strings.TrimSpace(s)
	for _, pre := range []string{"ipfs", "mainnet", "preprod", "preview"} {
		rest := s[min(len(pre), len(s)):]
		if strings.HasPrefix(s, pre) && len(rest) >= 28 && len(rest) <= 40 && looksLikeID(rest, len(s)) {
			return true
		}
	}
	return false
}

func looksLikeID(rest string, total int) bool {
	if total < 20 {
		return false
	}
	for _, r := range rest {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// Int64 decodes a JSON number or a string holding one. Blockfrost sends pin
// sizes as strings.
type Int64 int64

func (n *Int64) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*n = 0
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("not an integer: %s", b)
	}
	*n = Int64(v)
	return nil
}

// Pin is one entry of the pin list.
type Pin struct {
	TimeCreated Int64  `json:"time_created"`
	TimePinned  Int64  `json:"time_pinned"`
	IPFSHash    string `json:"ipfs_hash"`
	Size        Int64  `json:"size"`
	State       string `json:"state"`
	Filecoin    bool   `json:"filecoin"`
}

// QuotaError means the project's daily request quota is used up (HTTP 402).
// It resets at midnight UTC.
type QuotaError struct{}

func (QuotaError) Error() string {
	return "Blockfrost daily request limit reached (HTTP 402)"
}

// ResetsAt returns the next midnight UTC after now.
func (QuotaError) ResetsAt(now time.Time) time.Time {
	u := now.UTC()
	return time.Date(u.Year(), u.Month(), u.Day()+1, 0, 0, 0, 0, time.UTC)
}

// BannedError means Blockfrost has automatically banned this IP address for
// sending too many requests (HTTP 418).
type BannedError struct{}

func (BannedError) Error() string {
	return "Blockfrost has temporarily banned this IP address for too many requests (HTTP 418)"
}

// AuthError means Blockfrost rejected the project ID (HTTP 403).
type AuthError struct{ Message string }

func (e AuthError) Error() string {
	if e.Message != "" {
		return "Blockfrost rejected the project ID: " + e.Message
	}
	return "Blockfrost rejected the project ID (HTTP 403)"
}

// IsStop reports whether err means every further request to Blockfrost will
// fail until something changes (quota, ban or a bad project ID), so work
// should stop rather than continue CID by CID.
func IsStop(err error) bool {
	var q QuotaError
	var b BannedError
	var a AuthError
	return errors.As(err, &q) || errors.As(err, &b) || errors.As(err, &a)
}

// HTTPError is any other unsuccessful response.
type HTTPError struct {
	Status  int
	Message string
}

func (e *HTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("Blockfrost returned HTTP %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("Blockfrost returned HTTP %d", e.Status)
}

// NotFound reports whether err is an HTTP 404.
func NotFound(err error) bool {
	var h *HTTPError
	return errors.As(err, &h) && h.Status == http.StatusNotFound
}

const maxRetries = 4

// get performs a GET with rate limiting and retries 429 and 5xx responses
// and network errors with exponential backoff. It never retries 402 or 418:
// retrying into a quota stop or a ban only makes the ban longer.
func (c *Client) get(ctx context.Context, path string, q url.Values) (*http.Response, error) {
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	delay := c.Backoff
	for attempt := 0; ; attempt++ {
		if err := c.limiter.Wait(ctx); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("project_id", c.projectID)
		req.Header.Set("User-Agent", "repinit")
		resp, err := c.HTTP.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempt >= maxRetries {
				return nil, scrub(err)
			}
		} else {
			switch {
			case resp.StatusCode == http.StatusOK:
				return resp, nil
			case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
				if attempt >= maxRetries {
					return nil, readError(resp)
				}
				if ra := retryAfter(resp); ra > delay {
					delay = ra
				}
				drain(resp)
			default:
				return nil, readError(resp)
			}
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		delay *= 2
	}
}

func drain(resp *http.Response) {
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
}

func retryAfter(resp *http.Response) time.Duration {
	s, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil || s < 0 {
		return 0
	}
	return time.Duration(s) * time.Second
}

// scrub removes the request URL from a transport error. The URL holds no
// secret, but the message reads better without it.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("cannot reach Blockfrost: %w", ue.Err)
	}
	return err
}

func readError(resp *http.Response) error {
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		Message string `json:"message"`
	}
	json.Unmarshal(body, &e)
	e.Message = netutil.Clean(e.Message, 300)
	switch resp.StatusCode {
	case http.StatusPaymentRequired:
		return QuotaError{}
	case http.StatusTeapot:
		return BannedError{}
	case http.StatusForbidden:
		return AuthError{Message: e.Message}
	}
	return &HTTPError{Status: resp.StatusCode, Message: e.Message}
}

// PinList returns one page of the pin list, oldest first.
func (c *Client) PinList(ctx context.Context, page int) ([]Pin, error) {
	ctx, idle := netutil.WithIdleTimeout(ctx, c.Idle)
	defer idle.Stop()
	q := url.Values{}
	q.Set("count", strconv.Itoa(PageSize))
	q.Set("page", strconv.Itoa(page))
	q.Set("order", "asc")
	resp, err := c.get(ctx, "/ipfs/pin/list", q)
	if err != nil {
		if idle.Fired() {
			return nil, ErrStalled
		}
		return nil, err
	}
	defer resp.Body.Close()
	var pins []Pin
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&pins); err != nil {
		return nil, fmt.Errorf("reading pin list page %d: %w", page, err)
	}
	return pins, nil
}

// ListAll pages through the whole pin list until a page comes back empty,
// calling progress after each page with the number of pins seen so far.
func (c *Client) ListAll(ctx context.Context, progress func(page, total int)) ([]Pin, error) {
	var all []Pin
	for page := 1; ; page++ {
		pins, err := c.PinList(ctx, page)
		if err != nil {
			return all, err
		}
		if len(pins) == 0 {
			return all, nil
		}
		all = append(all, pins...)
		if progress != nil {
			progress(page, len(all))
		}
	}
}

// Gateway downloads the file at an IPFS path through Blockfrost's gateway.
// The caller closes the body. The returned length is -1 when Blockfrost
// does not say.
func (c *Client) Gateway(ctx context.Context, ipfsPath string) (io.ReadCloser, int64, error) {
	ctx, idle := netutil.WithIdleTimeout(ctx, c.Idle)
	resp, err := c.get(ctx, "/ipfs/gateway/"+ipfsPath, nil)
	if err != nil {
		idle.Stop()
		if idle.Fired() {
			return nil, 0, ErrStalled
		}
		return nil, 0, err
	}
	return &idleBody{r: idle.Reader(resp.Body), body: resp.Body, idle: idle}, resp.ContentLength, nil
}

// ErrStalled means Blockfrost stopped answering partway through a request.
var ErrStalled = errors.New("Blockfrost stopped responding")

type idleBody struct {
	r    io.Reader
	body io.Closer
	idle *netutil.IdleTimeout
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF && b.idle.Fired() {
		err = ErrStalled
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.idle.Stop()
	return b.body.Close()
}

// Package koios is a read-only client for the Koios API
// (https://api.koios.rest/koiosapi.yaml), limited to what is needed to list
// the tokens a wallet or policy holds and read their metadata.
//
// The API description's Limits section sets, for the public tier, which
// needs no token: 100 requests per 10 seconds per IP (then HTTP 429 for 60
// seconds), 1,000 rows a page, a 30-second query limit (HTTP 504) and a cap
// on request bodies (HTTP 413). Koios's tiers page
// (https://koios.rest/tiers.html) adds a daily request limit. The client
// stays at four requests a second, never retries a 429, and sizes bulk
// requests to stay under the body cap.
package koios

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/crypto2099/repinit/internal/netutil"
)

// DefaultBaseURL is Koios's mainnet API.
const DefaultBaseURL = "https://api.koios.rest/api/v1"

// PageSize is the most rows Koios returns in one page.
const PageSize = 1000

// Request body sizes, in bytes. Without a token on 2026-12-08, Koios
// accepted bodies of 5,119 bytes and refused 5,121 ("Please ensure your
// request body size is below 5120 bytes"); its API description says 1 kb
// for the public tier. Bodies start under BodyLimit and drop under
// SmallBodyLimit after a 413.
const (
	BodyLimit      = 5000
	SmallBodyLimit = 1000
)

// Client talks to Koios. The token, if any, is held only in memory and sent
// only in the Authorization header; it never appears in a URL, an error or a
// log line.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	// Idle bounds how long a request may wait for an answer or go without
	// receiving data.
	Idle time.Duration
	// Backoff is the first retry delay after a 502, 503 or a network error.
	Backoff time.Duration
	// MaxAnswer caps how many bytes of one successful answer are read.
	MaxAnswer int64
	// BodyLimit is the current upper bound for a bulk request body.
	BodyLimit int
	// Note, if set, is told about events worth reporting, such as a body
	// size refused.
	Note func(string)
	// UserAgent names the program and its version to Koios; empty means
	// "repinit".
	UserAgent string

	token    string
	limiter  *rate.Limiter
	requests atomic.Int64
	largest  atomic.Int64
}

// New returns a client. token may be empty for the public tier.
func New(token string) *Client {
	return &Client{
		BaseURL:   DefaultBaseURL,
		HTTP:      &http.Client{CheckRedirect: sameSiteRedirect},
		Idle:      90 * time.Second,
		Backoff:   2 * time.Second,
		MaxAnswer: 64 << 20,
		BodyLimit: BodyLimit,
		token:     strings.TrimSpace(token),
		limiter:   rate.NewLimiter(rate.Limit(4), 1),
	}
}

// Requests returns how many requests have been sent.
func (c *Client) Requests() int64 { return c.requests.Load() }

// LargestBody returns the largest request body Koios accepted.
func (c *Client) LargestBody() int64 { return c.largest.Load() }

// sameSiteRedirect refuses a redirect to another host or from https to http,
// so the token cannot be forwarded to anyone else.
func sameSiteRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return &redirectError{"Koios redirected too many times"}
	}
	first := via[0].URL
	if req.URL.Host != first.Host || (first.Scheme == "https" && req.URL.Scheme != "https") {
		return &redirectError{fmt.Sprintf("Koios redirected to %s://%s; not following", req.URL.Scheme, netutil.Clean(req.URL.Host, 100))}
	}
	return nil
}

// redirectError is a redirect refused by sameSiteRedirect.
type redirectError struct{ msg string }

func (e *redirectError) Error() string { return e.msg }

// finalError is a failure that sending the same request again cannot fix:
// a refused redirect, or an answer over MaxAnswer.
type finalError struct{ err error }

func (e *finalError) Error() string { return e.err.Error() }
func (e *finalError) Unwrap() error { return e.err }

// idleError means Koios sent nothing for Client.Idle. It is retried once.
type idleError struct{ err error }

func (e *idleError) Error() string { return e.err.Error() }
func (e *idleError) Unwrap() error { return e.err }

// RateLimitError means Koios refused the request with HTTP 429. Every
// further request would be refused too, so the caller stops.
type RateLimitError struct {
	Message    string
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	wait := "at least a minute"
	if e.RetryAfter > time.Minute {
		wait = "at least " + e.RetryAfter.Round(time.Minute).String()
	}
	msg := "Koios is refusing more requests from this computer for now (HTTP 429)"
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg + ". Wait " + wait + " before running the scan again. If it says a daily limit is reached, wait until tomorrow (UTC) or use a Koios token."
}

// BodyTooLargeError means Koios refused a request body (HTTP 413).
type BodyTooLargeError struct {
	Size    int
	Message string
}

func (e *BodyTooLargeError) Error() string {
	msg := fmt.Sprintf("Koios refused a request of %d bytes as too large (HTTP 413)", e.Size)
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg
}

// TimeoutError means Koios's own query took longer than its 30-second
// limit (HTTP 504). It is not a network failure.
type TimeoutError struct{ What string }

func (e *TimeoutError) Error() string {
	return "Koios gave up on " + e.What + " because the query took longer than its 30-second limit (HTTP 504)"
}

// AuthError means Koios rejected the token (HTTP 401 or 403).
type AuthError struct {
	Status  int
	Message string
}

func (e *AuthError) Error() string {
	msg := fmt.Sprintf("Koios refused the request (HTTP %d)", e.Status)
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg + ". If a Koios token was given, check it, or run without one."
}

// HTTPError is any other unsuccessful answer.
type HTTPError struct {
	Status  int
	Message string
}

func (e *HTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("Koios returned HTTP %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("Koios returned HTTP %d", e.Status)
}

const maxRetries = 3

// do sends one request and returns the body of a successful answer. It
// retries 502, 503 and network errors with backoff, an idle timeout once,
// and nothing else: a 429 is never retried, because retrying into the limit
// only extends it, and a refused redirect or an answer too large to read
// would only happen again.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, body []byte) ([]byte, error) {
	u := strings.TrimRight(c.BaseURL, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	delay := c.Backoff
	idleRetried := false
	for attempt := 0; ; attempt++ {
		if err := c.limiter.Wait(ctx); err != nil {
			return nil, err
		}
		b, status, hdr, err := c.once(ctx, method, u, body)
		retry := false
		var final *finalError
		var idle *idleError
		switch {
		case err != nil && ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.As(err, &final):
			return nil, final.err
		case errors.As(err, &idle):
			if idleRetried {
				return nil, idle.err
			}
			idleRetried, retry = true, true
		case err != nil:
			retry = true
		case status == http.StatusBadGateway || status == http.StatusServiceUnavailable:
			retry = true
			err = &HTTPError{Status: status, Message: message(b)}
		case status == http.StatusTooManyRequests:
			e := &RateLimitError{Message: message(b)}
			if s, err := strconv.Atoi(hdr.Get("Retry-After")); err == nil && s > 0 {
				e.RetryAfter = time.Duration(s) * time.Second
			}
			return nil, e
		case status == http.StatusOK || status == http.StatusPartialContent:
			if int64(len(body)) > c.largest.Load() {
				c.largest.Store(int64(len(body)))
			}
			return b, nil
		default:
			return nil, statusError(status, b, len(body))
		}
		if !retry || attempt >= maxRetries {
			return nil, err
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

func (c *Client) once(ctx context.Context, method, u string, body []byte) ([]byte, int, http.Header, error) {
	ctx, idle := netutil.WithIdleTimeout(ctx, c.Idle)
	defer idle.Stop()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	ua := c.UserAgent
	if ua == "" {
		ua = "repinit"
	}
	req.Header.Set("User-Agent", ua)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	c.requests.Add(1)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		if idle.Fired() {
			return nil, 0, nil, &idleError{fmt.Errorf("Koios did not answer within %s", c.Idle)}
		}
		var re *redirectError
		if errors.As(err, &re) {
			return nil, 0, nil, &finalError{re}
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, 0, nil, fmt.Errorf("cannot reach Koios: %w", err)
	}
	defer resp.Body.Close()
	success := resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent
	limit := c.MaxAnswer
	if !success {
		limit = 4096
	}
	b, err := io.ReadAll(io.LimitReader(idle.Reader(resp.Body), limit+1))
	if err != nil {
		if idle.Fired() {
			return nil, 0, nil, &idleError{fmt.Errorf("Koios stopped sending for %s", c.Idle)}
		}
		return nil, 0, nil, fmt.Errorf("reading Koios's answer: %w", err)
	}
	if int64(len(b)) > limit {
		if success {
			return nil, 0, nil, &finalError{fmt.Errorf("Koios's answer is larger than %d bytes", c.MaxAnswer)}
		}
		b = b[:limit]
	}
	return b, resp.StatusCode, resp.Header, nil
}

// message pulls a readable message out of an error answer: PostgREST's
// {"message", "hint"} object, or the first line of plain text.
func message(b []byte) string {
	var e struct {
		Message string `json:"message"`
		Hint    string `json:"hint"`
	}
	if json.Unmarshal(b, &e) == nil && e.Message != "" {
		if e.Hint != "" {
			return netutil.Clean(e.Message+" ("+e.Hint+")", 300)
		}
		return netutil.Clean(e.Message, 300)
	}
	if bytes.HasPrefix(bytes.TrimSpace(b), []byte("<")) {
		return ""
	}
	return netutil.Snippet(bytes.NewReader(b), 300)
}

func statusError(status int, b []byte, size int) error {
	msg := message(b)
	switch status {
	case http.StatusRequestEntityTooLarge:
		return &BodyTooLargeError{Size: size, Message: msg}
	case http.StatusGatewayTimeout:
		return &TimeoutError{What: "the request"}
	case http.StatusUnauthorized, http.StatusForbidden:
		return &AuthError{Status: status, Message: msg}
	}
	return &HTTPError{Status: status, Message: msg}
}

// IsStop reports whether err means further requests will fail the same way.
func IsStop(err error) bool {
	var r *RateLimitError
	var a *AuthError
	return errors.As(err, &r) || errors.As(err, &a)
}

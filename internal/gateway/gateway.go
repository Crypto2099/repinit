// Package gateway fetches content as CAR files from IPFS trustless gateways.
//
// A gateway only has content it can find on the IPFS network, so this works
// for a Blockfrost pin only while some node, such as Blockfrost's own,
// provides it. Every block received is verified against its CID; nothing a
// gateway sends is trusted.
package gateway

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/netutil"
)

// Default is the gateway list used when the user gives none. No single
// gateway is depended on, and one that keeps failing is set aside during a
// run. ipfs.io and dweb.link are left out because they redirect CAR requests
// to trustless-gateway.link, which is left out too: it answered with
// Cloudflare errors (HTTP 521 and 526) on 2026-12-04 and again on
// 2026-12-19, and asking it first cost every file a failed request.
// ipfs.filebase.io and gateway.pinata.cloud returned verified CARs on both
// days. 4everland.io is left out: on 2026-12-09 it answered every CAR
// request for real content, including content it had served on 2026-12-04,
// with HTTP 200 and an empty body after about 30 seconds, so it only
// delayed the sources after it.
var Default = []string{
	"https://ipfs.filebase.io",
	"https://gateway.pinata.cloud",
}

// DefaultPace is the time left between the starts of two requests to one
// gateway. Measured on 2026-12-09, ipfs.filebase.io answers about 50
// requests at once and after that about 50 a minute, refusing the rest with
// HTTP 429. One request every 1.5 seconds is 40 a minute. gateway.pinata.cloud
// allows fewer: at this pace it answered 29 requests and then refused for
// about 20 seconds.
const DefaultPace = 1500 * time.Millisecond

// DefaultBackoff is how long a gateway is left alone after it first refuses
// a request for coming too soon. ipfs.filebase.io answered again within two
// seconds of a refusal.
const DefaultBackoff = 5 * time.Second

// DefaultPatience is how long a patient client goes on asking a gateway that
// does nothing but refuse. See SetPatient.
const DefaultPatience = 10 * time.Minute

const (
	// maxPause is the longest the client's own backoff leaves a gateway
	// alone after a refusal.
	maxPause = 20 * time.Second
	// fileShare is the part of a patient client's Patience that one file
	// may use: once a file has been asked for again, it is not waited
	// with for more than a quarter of it. A gateway is given up on only
	// when it has refused for the whole of it, so one file that a gateway
	// will not serve cannot bring that about by itself.
	fileShare = 4
	// maxRest is the longest a Retry-After keeps a gateway unasked. It is
	// longer than DefaultPatience, so a gateway that asks for more time
	// than a patient client has is not waited for.
	maxRest = 15 * time.Minute
)

// Client fetches from one gateway. It is shared by the workers of a run and
// must not be copied.
type Client struct {
	Base string
	HTTP *http.Client
	// Idle is how long to wait with no data before giving up on one
	// request. Gateways took 30 to 85 seconds to give up on content they
	// could not find, measured on 2026-12-04; content they can find starts
	// arriving well before a minute.
	Idle time.Duration
	// Pace is the least time between the starts of two requests, however
	// many workers share the client. Zero means no pacing.
	Pace time.Duration
	// Backoff is how long the gateway is left alone after it refuses a
	// request for coming too soon. It doubles with each refusal in a row,
	// up to maxPause. A longer Retry-After in the answer replaces it, up
	// to maxRest.
	Backoff time.Duration
	// Patience is how long a patient client goes on asking a gateway that
	// does nothing but refuse. One file gets a quarter of it.
	Patience time.Duration
	// OnLimited, if set, is called when the gateway has refused a request
	// for coming too soon and a worker is about to wait and ask again,
	// which only a patient client does. The gateway is sent nothing for
	// the time given. Several workers waiting for the same rest to end
	// make one call. Set it before the first Fetch.
	OnLimited func(wait time.Duration)

	mu      sync.Mutex
	next    time.Time // pacing: no request starts before this
	live    uint64    // answers that show the gateway working; see answered and Block
	rest    time.Time // after a refusal: no request starts before this
	told    time.Time // the rest that OnLimited has been called for
	turns   uint64    // turns given so far; each carries its number
	slowed  uint64    // the last turn given when a refusal last set rest
	inRow   int       // refusals in a row, with no other answer between
	since   time.Time // when the present run of refusals began
	patient bool      // see SetPatient

	// A patient client lets the files a gateway has refused ask again one
	// at a time, and asks for no other file until they are through.
	floor  chan struct{} // held by the refused Fetch that is asking again
	queued int           // refused Fetches that hold the floor or wait for it
	clear  chan struct{} // closed when queued returns to zero

	probing bool // a probe is on its way; see probe
}

func New(base string) *Client {
	return &Client{
		Base:     strings.TrimRight(base, "/"),
		HTTP:     &http.Client{},
		Idle:     60 * time.Second,
		Pace:     DefaultPace,
		Backoff:  DefaultBackoff,
		Patience: DefaultPatience,
		floor:    make(chan struct{}, 1),
	}
}

// ErrNotCAR means the gateway answered with something other than a CAR,
// which usually means it does not support trustless requests.
var ErrNotCAR = errors.New("gateway did not return a CAR")

// ErrLimited is matched by the error Fetch returns when the gateway would
// not take the request because too many had been sent. It says nothing
// about the content: the gateway may well have it.
var ErrLimited = errors.New("the gateway is limiting how many requests it accepts")

// ErrNotAsked is matched as well as ErrLimited when Fetch sent the gateway
// no request at all, because an earlier refusal has the gateway left alone.
var ErrNotAsked = errors.New("the gateway was not asked")

// limitedError is the error behind ErrLimited and ErrNotAsked.
type limitedError struct {
	msg        string
	retryAfter time.Duration
	notAsked   bool
}

func (e *limitedError) Error() string { return e.msg }
func (e *limitedError) Is(target error) bool {
	return target == ErrLimited || (e.notAsked && target == ErrNotAsked)
}

// Fetch requests the whole DAG under c and reads it into s. The caller still
// has to walk the DAG to prove it is complete; a gateway may end the stream
// early when it cannot find a block.
//
// Requests to the gateway are spaced by Pace. When the gateway answers "too
// many requests" it is left alone for a while, and what Fetch does then
// depends on SetPatient. By default it returns an error that matches
// ErrLimited, and so does every call made while the gateway is being left
// alone, without a request. A patient client waits and asks again.
//
// Each request is bounded by Idle.
func (g *Client) Fetch(ctx context.Context, c cid.Cid, s *carfile.Store) error {
	return g.ask(ctx, func(answered func()) error { return g.fetch(ctx, c, s, answered) })
}

// Block requests c's own block, with ?format=raw, and returns it once its
// bytes hash to c. It is paced and handles refusals exactly as Fetch does,
// sharing the client's turns with Fetch. idle, if above zero, replaces Idle
// for this request: a block the gateway has comes within seconds, and one
// it lacks runs to the timeout.
//
// A request the gateway accepted and never answered is the gateway
// searching, and not unavailability (IsUnavailable), only if the gateway
// showed it was working while the request was pending: it answered another
// request after this one was sent, with anything but a refusal for rate or a
// server error other than 504. Gateways answer "not found" only after 30 to
// 85 seconds, so a gateway asked only for blocks nobody has may answer
// nothing within a short idle though it is working. A request still
// unanswered after a third of its idle, while the gateway has given no such
// answer since it was sent, therefore has the client send a probe (see
// probe), whose answer is such an answer when it comes before this request
// runs out of time. A third leaves the probe two thirds of the idle; at
// gateway.pinata.cloud an answer of any kind takes 5 to 7 seconds.
func (g *Client) Block(ctx context.Context, c cid.Cid, idle time.Duration) ([]byte, error) {
	var data []byte
	err := g.ask(ctx, func(answered func()) error {
		var err error
		data, err = g.block(ctx, c, idle, answered)
		return err
	})
	return data, err
}

// ask runs one request through the client's turns, asking again after a
// refusal when the client is patient. request makes one request and calls
// answered as soon as the gateway has given any answer but a refusal.
func (g *Client) ask(ctx context.Context, request func(answered func()) error) error {
	// queued: this call is among the refused ones that ask again one at a
	// time. holding: it is the one whose turn it is.
	var queued, holding bool
	leave := func() {
		if queued {
			g.leave(holding)
			queued, holding = false, false
		}
	}
	defer leave()

	asked := 0
	var firstRefused time.Time
	for {
		seq, err := g.turn(ctx, holding)
		if err != nil {
			var lim *limitedError
			if errors.As(err, &lim) && asked > 0 {
				lim.notAsked = false
				lim.msg = fmt.Sprintf("%s (HTTP 429), asked %s", ErrLimited, times(asked))
			}
			return err
		}
		asked++
		err = request(leave)
		var lim *limitedError
		if !errors.As(err, &lim) {
			return err
		}
		// Nothing of a refused request reached s, so asking again is safe.
		if firstRefused.IsZero() {
			firstRefused = time.Now()
		}
		wait, tell, again := g.refused(seq, lim.retryAfter, !queued, firstRefused)
		if !again {
			if asked > 1 {
				lim.msg += ", asked " + times(asked)
			}
			return lim
		}
		if tell && g.OnLimited != nil {
			g.OnLimited(wait)
		}
		if !queued {
			queued = true
			select {
			case g.floor <- struct{}{}:
				holding = true
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

func times(n int) string {
	if n == 1 {
		return "once"
	}
	return fmt.Sprintf("%d times", n)
}

// SetPatient chooses what Fetch does when the gateway refuses requests, and
// starts the account of refusals afresh. Call it between passes, not while
// a Fetch is running.
//
// Not patient, the default: the gateway is one source among several, and a
// worker that waited for it would hold up a file another source may have.
// A refusal is returned at once, and so is every call made while the
// gateway is being left alone.
//
// Patient: nothing else is left to ask, so a refused file waits and is asked
// for again. Refused files ask again one at a time, and no other file is
// asked for until they are through, so workers do not race for the few
// answers a gateway gives, and the gateway is not sent several requests at
// the moment it says it has had too many. A gateway that refuses nothing is
// asked by all workers side by side, as always.
//
// The waiting has two bounds. A refused file is asked for again at least
// once, but when it is refused again and waiting once more would take it
// past a quarter of Patience, Fetch returns the refusal and the next file
// is asked for: the gateway may be refusing that one file only. A gateway
// that has given no answer but refusals for the whole of Patience is given
// up on, and from then on calls made while it is being left alone return at
// once without a request.
func (g *Client) SetPatient(patient bool) {
	g.mu.Lock()
	g.patient = patient
	g.inRow = 0
	g.since = time.Now()
	if g.floor == nil {
		g.floor = make(chan struct{}, 1)
	}
	g.mu.Unlock()
}

// waits reports whether a refused worker waits for the gateway's rest to
// end and asks again: the client is patient, and by the end of the rest the
// gateway will not have been refusing for longer than Patience. Call with
// mu held.
func (g *Client) waits() bool {
	return g.patient && g.rest.Sub(g.since) <= g.Patience
}

// turn waits until the gateway may be sent another request, and returns the
// number the turn was given (they count up from one). holding says the
// caller is the refused Fetch whose turn it is to ask again. When the gateway is being left alone and
// is not waited for, turn returns an ErrNotAsked error at once.
func (g *Client) turn(ctx context.Context, holding bool) (uint64, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		g.mu.Lock()
		now := time.Now()
		if g.rest.After(now) && !g.waits() {
			g.mu.Unlock()
			return 0, &limitedError{msg: ErrLimited.Error() + ", and was not asked for this file", notAsked: true}
		}
		if !holding && g.queued > 0 {
			// Refused files are asking again. Nothing else is asked for
			// until they are through.
			clear := g.clear
			g.mu.Unlock()
			select {
			case <-clear:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
			continue
		}
		at := g.next
		if g.rest.After(at) {
			at = g.rest
		}
		wait := at.Sub(now)
		if wait <= 0 {
			g.next = now.Add(g.Pace)
			g.turns++
			seq := g.turns
			g.mu.Unlock()
			return seq, nil
		}
		// A rest that began before the client was patient has not been
		// reported to anyone, and may be a long one.
		var tell time.Duration
		if g.rest.After(now) && !g.told.Equal(g.rest) {
			g.told = g.rest
			tell = g.rest.Sub(now)
		}
		g.mu.Unlock()
		if tell > 0 && g.OnLimited != nil {
			g.OnLimited(tell)
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return 0, ctx.Err()
		case <-t.C:
		}
	}
}

// answered records an answer other than a refusal for coming too soon,
// with its status. Any such answer ends a run of refusals. Only one that is
// not a server error, or is a 504 (a gateway that timed out searching),
// shows the gateway working: a 502, a 503 or a CDN's 52x may come from in
// front of a gateway that is not.
func (g *Client) answered(code int) {
	g.mu.Lock()
	g.inRow = 0
	if code < 500 || code == http.StatusGatewayTimeout {
		g.live++
	}
	g.mu.Unlock()
}

// refused records a "too many requests" answer to a request whose turn was
// had the number seq. It returns how long the gateway is now left alone,
// whether the caller is the one to report that through OnLimited, and
// whether the worker waits and asks again. With again and join, the caller
// is counted among the refused Fetches that ask again one at a time, and
// has to call leave when done. firstRefused is when the caller's Fetch was
// first refused.
//
// Workers share the client, so requests already on their way when the
// gateway starts refusing all come back refused. Only the first of them is
// news: it counts and sets the rest, and the others meet the same rest. A
// refusal is news when its turn was given after the last refusal that set a
// rest. Turns are told apart by their numbers, not by the time they were
// given: on Windows the clock moves in ticks, so two events in one tick
// carry equal times.
func (g *Client) refused(seq uint64, retryAfter time.Duration, join bool, firstRefused time.Time) (wait time.Duration, tell, again bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	fresh := seq > g.slowed
	if fresh {
		g.slowed = g.turns
		if g.inRow == 0 {
			g.since = now
		}
		g.inRow++
		pause := min(g.Backoff<<min(g.inRow-1, 16), maxPause)
		if retryAfter > pause {
			pause = min(retryAfter, maxRest)
		}
		if until := now.Add(pause); until.After(g.rest) {
			g.rest = until
		}
	}
	// A file's first refusal is always waited out, whatever rest the
	// gateway asks for. After that the file has a share of the patience,
	// so that the files after it are asked for while there is some left.
	// join is true at the first refusal only.
	again = g.waits() && (join || g.rest.Sub(firstRefused) <= g.Patience/fileShare)
	if !again {
		return 0, false, false
	}
	if join {
		if g.queued == 0 {
			g.clear = make(chan struct{})
		}
		g.queued++
	}
	// The worker that met the refusal first reports it, or whoever is
	// first to wait for a rest nobody has been told of.
	if fresh || (g.rest.After(now) && !g.told.Equal(g.rest)) {
		g.told = g.rest
		tell = true
	}
	return max(g.rest.Sub(now), 0), tell, true
}

// leave takes the caller out of the refused Fetches that ask again one at a
// time, giving up the floor if it holds it.
func (g *Client) leave(holding bool) {
	if holding {
		<-g.floor
	}
	g.mu.Lock()
	g.queued--
	if g.queued == 0 {
		close(g.clear)
	}
	g.mu.Unlock()
}

// fetch makes one request. It calls answered once the gateway has given any
// answer but a refusal for coming too soon, before the transfer.
func (g *Client) fetch(ctx context.Context, c cid.Cid, s *carfile.Store, answered func()) error {
	ctx, idle := netutil.WithIdleTimeout(ctx, g.Idle)
	defer idle.Stop()

	u := g.Base + "/ipfs/" + c.String() + "?format=car&dag-scope=all"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.ipld.car; version=1; order=dfs; dups=n")
	req.Header.Set("User-Agent", "repinit")
	resp, err := g.HTTP.Do(req)
	if err != nil {
		if idle.Fired() {
			return fmt.Errorf("no answer within %s", g.Idle)
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return &limitedError{
			msg:        statusError(resp).Error(),
			retryAfter: retryAfter(resp.Header.Get("Retry-After"), time.Now()),
		}
	}
	g.answered(resp.StatusCode)
	answered()
	if resp.StatusCode != http.StatusOK {
		return statusError(resp)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/vnd.ipld.car") {
		return fmt.Errorf("%w (Content-Type %q)", ErrNotCAR, ct)
	}
	idle.Touch()
	body := &markedReader{r: idle.Reader(resp.Body)}
	before := s.Len()
	if err := carfile.ReadCAR(body, s, c); err != nil {
		if idle.Fired() {
			return fmt.Errorf("transfer stalled for %s", g.Idle)
		}
		if body.cut(err) {
			n := s.Len() - before
			blocks := "blocks"
			if n == 1 {
				blocks = "block"
			}
			return fmt.Errorf("%w after %d %s: %w", ErrCutOff, n, blocks, err)
		}
		return err
	}
	return nil
}

// ErrCutOff is matched by the error Fetch returns when the gateway's answer
// began as a CAR and the transfer then broke off: the connection was reset
// or closed, or the answer ended in the middle of a block. The blocks that
// arrived before it are in the store and verified. It is never matched by an
// error from writing the store (a full disk comes back as it is), by a
// stall, or by an answer that is not a valid CAR or has a bad block.
var ErrCutOff = errors.New("the gateway cut the transfer off")

// markedReader passes reads through and remembers the error the body
// itself gave, so that an error from the reader is told apart from one that
// came from what was done with the bytes.
type markedReader struct {
	r   io.Reader
	err error // the first read error other than a clean end
}

func (m *markedReader) Read(p []byte) (int, error) {
	n, err := m.r.Read(p)
	if err != nil && err != io.EOF && m.err == nil {
		m.err = err
	}
	return n, err
}

// cut reports whether err, which ReadCAR returned, is the transfer being cut
// off: it carries the error the body gave, or it is an answer that ended in
// the middle of a section.
func (m *markedReader) cut(err error) bool {
	if m.err != nil && errors.Is(err, m.err) {
		return true
	}
	return errors.Is(err, io.ErrUnexpectedEOF)
}

func (g *Client) liveCount() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.live
}

// block makes one raw block request. It calls answered once the gateway
// has given any answer but a refusal for coming too soon.
func (g *Client) block(ctx context.Context, c cid.Cid, idle time.Duration, answered func()) ([]byte, error) {
	if idle <= 0 {
		idle = g.Idle
	}
	parent := ctx
	ctx, it := netutil.WithIdleTimeout(ctx, idle)
	defer it.Stop()
	// Whether the request reached the gateway: an error before that is
	// the gateway being out of reach, not an answer about the block.
	var wrote atomic.Bool
	var liveAtWrite atomic.Uint64
	var probeTimer atomic.Pointer[time.Timer]
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			// A write that failed did not reach the gateway.
			if info.Err == nil {
				live := g.liveCount()
				liveAtWrite.Store(live)
				wrote.Store(true)
				t := time.AfterFunc(idle/3, func() { g.probe(parent, idle, live) })
				if old := probeTimer.Swap(t); old != nil {
					old.Stop()
				}
			}
		},
	})

	u := g.Base + "/ipfs/" + c.String() + "?format=raw"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.ipld.raw")
	req.Header.Set("User-Agent", "repinit")
	resp, err := g.HTTP.Do(req)
	if t := probeTimer.Load(); t != nil {
		t.Stop()
	}
	if err != nil {
		if parent.Err() != nil {
			return nil, err
		}
		// The trace sees a write into the transport's buffer, not the
		// flush to the connection, so a write that failed is read from
		// the error as well.
		var op *net.OpError
		// A connection closed under the request with no answer is the
		// same failed write seen from the read side, or, on HTTP/2, this
		// side closing the shared connection; a timeout shows as a
		// cancelled context instead.
		if !wrote.Load() || (errors.As(err, &op) && op.Op == "write") || errors.Is(err, net.ErrClosed) {
			return nil, &unreachableError{err: err}
		}
		if it.Fired() {
			// Silence after the request was sent is the gateway searching
			// only if it answered something else meanwhile, a probe
			// included; otherwise it may not be working at all.
			if g.liveCount() <= liveAtWrite.Load() {
				return nil, &unreachableError{err: fmt.Errorf("no answer within %s, and nothing the gateway answered meanwhile showed it working", idle)}
			}
			return nil, fmt.Errorf("no answer within %s", idle)
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &limitedError{
			msg:        statusError(resp).Error(),
			retryAfter: retryAfter(resp.Header.Get("Retry-After"), time.Now()),
		}
	}
	g.answered(resp.StatusCode)
	answered()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}
	it.Touch()
	data, err := io.ReadAll(io.LimitReader(it.Reader(resp.Body), carfile.MaxBlockSize+1))
	if err != nil {
		if it.Fired() {
			return nil, fmt.Errorf("transfer stalled for %s", idle)
		}
		return nil, err
	}
	if len(data) > carfile.MaxBlockSize {
		return nil, fmt.Errorf("the gateway sent more than %d bytes for one block", carfile.MaxBlockSize)
	}
	if err := carfile.VerifyBlock(c, data); err != nil {
		return nil, fmt.Errorf("the gateway's answer is not the block (Content-Type %q): %w", netutil.Clean(resp.Header.Get("Content-Type"), 80), err)
	}
	return data, nil
}

// probe asks the gateway for a block no cache can hold, and counts a
// verified answer as one that shows the gateway working (live). The block is
// that of a new random identity CID, whose bytes are the CID itself: a
// gateway answers it without searching, but no cache has seen the address,
// so the answer comes from behind any cache. The empty folder's block, which
// every node holds, would not do: on 2026-12-20 both default gateways served
// it from a cache (x-filebase-cache and cf-cache-status HIT), which answers
// while the gateway behind it is hung. Both served a random identity CID
// verified, ipfs.filebase.io as a cache miss in 0.4 s and gateway.pinata.cloud
// in 4.8 s.
//
// It is sent for a request that was written when the live count was since,
// and only if the gateway has shown it is working by no answer after that:
// otherwise the request's silence already counts as a search. One probe at a
// time: a request whose timer fires while one is on its way sends none of
// its own, and the probe's answer counts for every request still pending when
// it comes. It keeps the client's pace and is not sent while the gateway is
// being left alone after a refusal, as checked before the pacing wait. Only
// a verified block counts: a refusal, an error status or anything else shows
// nothing, and the probe does not record a refusal or end a run of them,
// which only the requests for content account for.
func (g *Client) probe(ctx context.Context, idle time.Duration, since uint64) {
	g.mu.Lock()
	now := time.Now()
	if g.probing || g.live > since || g.rest.After(now) {
		g.mu.Unlock()
		return
	}
	g.probing = true
	at := g.next
	if at.Before(now) {
		at = now
	}
	g.next = at.Add(g.Pace)
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.probing = false
		g.mu.Unlock()
	}()
	if wait := time.Until(at); wait > 0 {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}

	c, err := probeCID()
	if err != nil {
		return
	}
	ctx, it := netutil.WithIdleTimeout(ctx, idle)
	defer it.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.Base+"/ipfs/"+c.String()+"?format=raw", nil)
	if err != nil {
		return
	}
	req.Header.Set("Accept", "application/vnd.ipld.raw")
	req.Header.Set("User-Agent", "repinit")
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	it.Touch()
	data, err := io.ReadAll(io.LimitReader(it.Reader(resp.Body), carfile.MaxBlockSize+1))
	if err != nil || carfile.VerifyBlock(c, data) != nil {
		return
	}
	g.mu.Lock()
	g.live++
	g.mu.Unlock()
}

// probeCID makes a CIDv1 raw identity CID of 16 random bytes.
func probeCID() (cid.Cid, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return cid.Undef, err
	}
	h, err := mh.Encode(b, mh.IDENTITY)
	if err != nil {
		return cid.Undef, err
	}
	return cid.NewCidV1(cid.Raw, h), nil
}

// retryAfter reads a Retry-After header, which is a number of seconds or a
// date. Anything else, and a time already past, is zero. The result is at
// most maxRest.
func retryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(min(secs, int(maxRest/time.Second))) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return min(max(t.Sub(now), 0), maxRest)
	}
	return 0
}

// statusError describes an unsuccessful answer in plain words. HTML error
// pages are left out; they say nothing the status does not.
func statusError(resp *http.Response) error {
	code := resp.StatusCode
	var what string
	switch {
	case code == http.StatusGatewayTimeout:
		what = "could not find it on the IPFS network in time"
	case code == http.StatusNotFound:
		what = "could not find it"
	case code == http.StatusTooManyRequests:
		what = "is limiting how many requests it accepts"
	case code == http.StatusNotAcceptable || code == http.StatusBadRequest:
		what = "does not support CAR downloads"
	case code >= 520 && code <= 530:
		what = "is not working right now"
	case code >= 500:
		what = "had an internal error"
	default:
		what = "refused the request"
	}
	msg := fmt.Sprintf("the gateway %s (HTTP %d)", what, code)
	if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(ct, "text/plain") {
		if s := strings.TrimSpace(netutil.Snippet(resp.Body, 200)); s != "" {
			msg += ": " + s
		}
	}
	return &httpError{code: code, msg: msg}
}

// httpError is an unsuccessful answer, with its status.
type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

// unreachableError is a request that failed before it reached the gateway
// (no address, no connection, no completed TLS handshake, a failed write),
// or a raw block request that the gateway never answered while showing
// nothing else that it was working (see Block).
type unreachableError struct{ err error }

func (e *unreachableError) Error() string {
	return "the gateway could not be reached: " + e.err.Error()
}
func (e *unreachableError) Unwrap() error { return e.err }

// IsUnavailable reports whether err says the gateway could not be asked or
// had no working answer, which says nothing about the content: no
// connection (including a DNS, dial or TLS handshake that timed out, or an
// idle timeout before the request was written), or a server error other
// than 504 (a gateway that timed out looking for content is the answer "not
// found in time"). A request that was sent and then ran out of time, or was
// cancelled, is not unavailability, except a raw block request during
// which the gateway answered nothing else (see Block).
func IsUnavailable(err error) bool {
	var ue0 *unreachableError
	if errors.As(err, &ue0) {
		return true
	}
	var he *httpError
	if errors.As(err, &he) {
		return he.code >= 500 && he.code != http.StatusGatewayTimeout
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return !ue.Timeout() && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
	}
	return false
}

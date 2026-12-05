// Package gateway fetches content as CAR files from IPFS trustless gateways.
//
// A gateway only has content it can find on the IPFS network, so this works
// for a Blockfrost pin only while some node, such as Blockfrost's own,
// provides it. Every block received is verified against its CID; nothing a
// gateway sends is trusted.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/netutil"
)

// Default is the gateway list used when the user gives none. No single
// gateway is depended on, and one that keeps failing is set aside during a
// run. ipfs.io and dweb.link are left out because they redirect CAR requests
// to trustless-gateway.link, so listing them would only ask the same service
// three times. As checked on 2026-12-04: trustless-gateway.link answered
// with Cloudflare errors (HTTP 521 and 526); the other three returned
// verified CARs; 4everland also returns a CAR for content it does not have,
// which verification rejects.
var Default = []string{
	"https://trustless-gateway.link",
	"https://ipfs.filebase.io",
	"https://gateway.pinata.cloud",
	"https://4everland.io",
}

// Client fetches from one gateway.
type Client struct {
	Base string
	HTTP *http.Client
	// Idle is how long to wait with no data before giving up. Gateways took
	// 30 to 85 seconds to give up on content they could not find, measured
	// on 2026-12-04; content they can find starts arriving well before a
	// minute.
	Idle time.Duration
}

func New(base string) *Client {
	return &Client{
		Base: strings.TrimRight(base, "/"),
		HTTP: &http.Client{},
		Idle: 60 * time.Second,
	}
}

// ErrNotCAR means the gateway answered with something other than a CAR,
// which usually means it does not support trustless requests.
var ErrNotCAR = errors.New("gateway did not return a CAR")

// Fetch requests the whole DAG under c and reads it into s. The caller still
// has to walk the DAG to prove it is complete; a gateway may end the stream
// early when it cannot find a block.
func (g *Client) Fetch(ctx context.Context, c cid.Cid, s *carfile.Store) error {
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
	if resp.StatusCode != http.StatusOK {
		return statusError(resp)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/vnd.ipld.car") {
		return fmt.Errorf("%w (Content-Type %q)", ErrNotCAR, ct)
	}
	idle.Touch()
	if err := carfile.ReadCAR(idle.Reader(resp.Body), s, c); err != nil {
		if idle.Fired() {
			return fmt.Errorf("transfer stalled for %s", g.Idle)
		}
		return err
	}
	return nil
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
	return errors.New(msg)
}

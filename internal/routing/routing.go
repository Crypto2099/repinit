// Package routing asks a Delegated Routing V1 service which peers announce a
// CID (specs.ipfs.tech/routing/http-routing-v1), and names the hosted
// services among them by the DNS names in their addresses.
//
// A record says only that a peer claimed the content within the DHT's
// expiry of 48 hours. It carries no time and no pin state, so nothing here
// says a CID is pinned.
package routing

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/netutil"
)

// Default is the public router run by the IPFS Foundation as a best-effort
// utility. It answered 400 lookups at 3 a second on 2026-12-09.
const Default = "https://delegated-ipfs.dev"

// Result is one lookup.
type Result struct {
	Status    int        `json:"status,omitempty"`
	Millis    int64      `json:"ms"`
	Providers []Provider `json:"providers"`
	Error     string     `json:"error,omitempty"`
}

// Provider is one peer that claims to hold the CID. Addresses are counted
// by kind and only their DNS names are kept, which is what tells a hosted
// service from a node behind somebody's router.
type Provider struct {
	ID        string   `json:"id"`
	Schema    string   `json:"schema,omitempty"`
	Protocols []string `json:"protocols,omitempty"`
	Addrs     int      `json:"addrs"`
	Direct    int      `json:"direct"`
	Relay     int      `json:"relay"`
	HTTP      int      `json:"http"`
	Hosts     []string `json:"hosts,omitempty"`
}

// Client asks one routing service. It is safe for concurrent use.
type Client struct {
	Base string
	HTTP *http.Client
	// Timeout bounds one lookup.
	Timeout time.Duration
	// Pace is the least time between the starts of two lookups. Zero means
	// no pacing.
	Pace time.Duration

	mu   sync.Mutex
	next time.Time
}

func New(base string) *Client {
	return &Client{
		Base:    strings.TrimRight(base, "/"),
		HTTP:    &http.Client{},
		Timeout: 15 * time.Second,
		Pace:    350 * time.Millisecond,
	}
}

func (c *Client) wait(ctx context.Context) error {
	c.mu.Lock()
	now := time.Now()
	at := c.next
	if at.Before(now) {
		at = now
	}
	c.next = at.Add(c.Pace)
	c.mu.Unlock()
	if d := at.Sub(now); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// Providers asks which peers announce id. A 404 is the service's answer for
// "nobody", not an error. Every text taken from the answer is cleaned.
func (c *Client) Providers(ctx context.Context, id cid.Cid) Result {
	res := Result{Providers: []Provider{}}
	if err := c.wait(ctx); err != nil {
		res.Error = err.Error()
		return res
	}
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	started := time.Now()
	defer func() { res.Millis = time.Since(started).Milliseconds() }()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/routing/v1/providers/"+id.String(), nil)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "repinit")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		res.Error = netutil.Clean(err.Error(), 300)
		return res
	}
	defer resp.Body.Close()
	res.Status = resp.StatusCode
	if resp.StatusCode == http.StatusNotFound {
		return res
	}
	if resp.StatusCode != http.StatusOK {
		res.Error = netutil.Clean(netutil.Snippet(resp.Body, 200), 200)
		if res.Error == "" {
			res.Error = http.StatusText(resp.StatusCode)
		}
		return res
	}
	var body struct {
		Providers []struct {
			Schema    string
			ID        string
			Addrs     []string
			Protocols []string
		}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&body); err != nil {
		res.Error = "answer is not the expected JSON: " + netutil.Clean(err.Error(), 300)
		return res
	}
	for _, in := range body.Providers {
		pr := Provider{
			ID:     netutil.Clean(in.ID, 100),
			Schema: netutil.Clean(in.Schema, 40),
			Addrs:  len(in.Addrs),
		}
		for _, proto := range in.Protocols {
			pr.Protocols = append(pr.Protocols, netutil.Clean(proto, 60))
		}
		hosts := map[string]bool{}
		for _, a := range in.Addrs {
			parts := strings.Split(a, "/")
			if strings.Contains(a, "/p2p-circuit") {
				pr.Relay++
			} else {
				pr.Direct++
			}
			if strings.Contains(a, "/http") {
				pr.HTTP++
			}
			if len(parts) > 2 && strings.HasPrefix(parts[1], "dns") {
				hosts[strings.ToLower(netutil.Clean(parts[2], 120))] = true
			}
		}
		for h := range hosts {
			pr.Hosts = append(pr.Hosts, h)
		}
		sort.Strings(pr.Hosts)
		res.Providers = append(res.Providers, pr)
	}
	return res
}

// Service names the hosted pinning service a provider belongs to, from the
// DNS names in its addresses, or "" when it names none. Seen on 2026-12-09:
// bitswap.pinata.cloud and gateway-v1.pinata.cloud (and -v3) for Pinata,
// bitswap.filebase.io and trustless.filebase.io for Filebase.
func Service(p Provider) string {
	for _, h := range p.Hosts {
		switch {
		case h == "pinata.cloud" || strings.HasSuffix(h, ".pinata.cloud"):
			return "Pinata"
		case h == "filebase.io" || strings.HasSuffix(h, ".filebase.io"):
			return "Filebase"
		}
	}
	return ""
}

// Summary is who announces a CID, in the words the report uses.
type Summary struct {
	// Services are the named services among the providers, sorted.
	Services []string `json:"services,omitempty"`
	// Others counts providers no service name was found for; Relayed is
	// how many of them are reachable only through a relay.
	Others  int `json:"others,omitempty"`
	Relayed int `json:"relayed,omitempty"`
}

// Summarize sorts a lookup's providers into named services and others.
func Summarize(r Result) Summary {
	var s Summary
	seen := map[string]bool{}
	for _, p := range r.Providers {
		if name := Service(p); name != "" {
			if !seen[name] {
				seen[name] = true
				s.Services = append(s.Services, name)
			}
			continue
		}
		s.Others++
		if p.Direct == 0 && p.Relay > 0 {
			s.Relayed++
		}
	}
	sort.Strings(s.Services)
	return s
}

// Announced says somebody announces the CID.
func (s Summary) Announced() bool { return len(s.Services) > 0 || s.Others > 0 }

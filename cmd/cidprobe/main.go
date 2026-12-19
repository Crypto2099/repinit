// Command cidprobe asks, for each CID on standard input, who announces it on
// the IPFS network and whether its root block can be fetched, and reads the
// content's kind and size out of that block. It is an exploration command:
// it fetches one block per CID, pins nothing and writes nothing but its own
// output.
//
// Two questions are kept apart, because neither answers the other. The
// routing lookup says which peers claim to hold the CID. The block fetch
// says whether a gateway could produce the root block just now, and the
// block is accepted only when it hashes to the CID.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/netutil"
	rt "github.com/crypto2099/repinit/internal/routing"
)

const userAgent = "repinit"

type record struct {
	CID     string   `json:"cid"`
	Routing *routing `json:"routing,omitempty"`
	Block   *block   `json:"block,omitempty"`
}

// routing and provider are the routing service's answer, as the
// internal/routing package records it.
type (
	routing  = rt.Result
	provider = rt.Provider
)

type block struct {
	OK       bool      `json:"ok"`
	Gateway  string    `json:"gateway,omitempty"`
	Millis   int64     `json:"ms,omitempty"`
	Bytes    int       `json:"bytes,omitempty"`
	Kind     string    `json:"kind,omitempty"`
	Size     uint64    `json:"size,omitempty"`
	DAGBytes uint64    `json:"dag_bytes,omitempty"`
	Links    int       `json:"links,omitempty"`
	Attempts []attempt `json:"attempts"`
}

type attempt struct {
	Gateway string `json:"gateway"`
	Status  int    `json:"status,omitempty"`
	Millis  int64  `json:"ms"`
	Error   string `json:"error,omitempty"`
}

// limiter spaces the requests sent to one host.
type limiter struct{ tick <-chan time.Time }

func newLimiter(perSecond float64) *limiter {
	return &limiter{tick: time.NewTicker(time.Duration(float64(time.Second) / perSecond)).C}
}

func (l *limiter) wait(ctx context.Context) error {
	select {
	case <-l.tick:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type prober struct {
	http           *http.Client
	router         string
	gateways       []string
	routingTimeout time.Duration
	blockTimeout   time.Duration
	limits         map[string]*limiter

	// The -car mode.
	scope      string
	maxBytes   int64
	carTimeout time.Duration
	tmp        string
}

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func realMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cidprobe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		out      = fs.String("out", "", "write one JSON line per CID to this file (default: standard output)")
		router   = fs.String("router", "https://delegated-ipfs.dev", "delegated routing service to ask for providers; \"none\" skips the lookup")
		gateways = fs.String("gateways", "https://ipfs.filebase.io,https://gateway.pinata.cloud", "trustless gateways to ask for the root block, in order; \"none\" skips the fetch")
		workers  = fs.Int("workers", 6, "CIDs worked on at once")
		rate     = fs.Float64("rate", 3, "requests per second sent to any one host")
		rTimeout = fs.Duration("routing-timeout", 30*time.Second, "how long to wait for a routing answer")
		bTimeout = fs.Duration("block-timeout", 30*time.Second, "how long to wait for a root block from one gateway")
		carMode  = fs.Bool("car", false, "ask every gateway for a CAR of each line instead, check it, and skip the routing lookup; lines may be CID/path")
		scope    = fs.String("scope", "entity", "with -car: the dag-scope to ask for (block, entity or all)")
		maxBytes = fs.Int64("max-bytes", 64<<20, "with -car: stop reading one answer after this many bytes of blocks")
		cTimeout = fs.Duration("car-timeout", 2*time.Minute, "with -car: how long one gateway may take to send its whole answer")
	)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: cidprobe [flags] < cids.txt   (one CID per line; with -car, CID or CID/path)")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *workers < 1 || *rate <= 0 {
		fmt.Fprintln(stderr, "cidprobe: -workers and -rate must be positive")
		return 2
	}
	if *carMode && *scope != "block" && *scope != "entity" && *scope != "all" {
		fmt.Fprintln(stderr, "cidprobe: -scope is block, entity or all")
		return 2
	}
	if *carMode && *maxBytes <= 0 {
		fmt.Fprintln(stderr, "cidprobe: -max-bytes must be positive")
		return 2
	}

	targets, err := readTargets(stdin, *carMode)
	if err != nil {
		fmt.Fprintln(stderr, "cidprobe:", err)
		return 2
	}
	if len(targets) == 0 {
		fmt.Fprintln(stderr, "cidprobe: no CIDs on standard input")
		return 2
	}

	p := &prober{
		http:           &http.Client{},
		routingTimeout: *rTimeout,
		blockTimeout:   *bTimeout,
		limits:         map[string]*limiter{},
		scope:          *scope,
		maxBytes:       *maxBytes,
		carTimeout:     *cTimeout,
	}
	if *carMode {
		*router = "none"
		if *gateways == "none" {
			fmt.Fprintln(stderr, "cidprobe: -car needs at least one gateway")
			return 2
		}
		tmp, err := os.MkdirTemp("", "cidprobe-*")
		if err != nil {
			fmt.Fprintln(stderr, "cidprobe:", err)
			return 1
		}
		defer os.RemoveAll(tmp)
		p.tmp = tmp
	}
	if *router != "none" {
		p.router = strings.TrimRight(*router, "/")
		p.limits[hostOf(p.router)] = newLimiter(*rate)
	}
	if *gateways != "none" {
		for _, g := range strings.Split(*gateways, ",") {
			if g = strings.TrimRight(strings.TrimSpace(g), "/"); g != "" {
				p.gateways = append(p.gateways, g)
				if _, ok := p.limits[hostOf(g)]; !ok {
					p.limits[hostOf(g)] = newLimiter(*rate)
				}
			}
		}
	}

	w := stdout
	if *out != "" {
		f, err := os.Create(*out)
		if err != nil {
			fmt.Fprintln(stderr, "cidprobe:", err)
			return 1
		}
		defer f.Close()
		w = f
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var (
		mu     sync.Mutex
		done   int
		wg     sync.WaitGroup
		enc    = json.NewEncoder(w)
		work   = make(chan target)
		sum    = newSummary()
		carSum = newCarSummary(p.gateways)
	)
	started := time.Now()
	for i := 0; i < *workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range work {
				var rec any
				if *carMode {
					r := p.probeCAR(ctx, t)
					rec = r
					mu.Lock()
					carSum.add(r)
				} else {
					r := p.probe(ctx, t.Root)
					rec = r
					mu.Lock()
					sum.add(r)
				}
				_ = enc.Encode(rec)
				done++
				if done%25 == 0 || done == len(targets) {
					fmt.Fprintf(stderr, "%d of %d, %s\n", done, len(targets), time.Since(started).Round(time.Second))
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, t := range targets {
		select {
		case work <- t:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()

	if *carMode {
		carSum.print(stderr, len(targets), time.Since(started))
	} else {
		sum.print(stderr, len(targets), time.Since(started))
	}
	if ctx.Err() != nil {
		return 1
	}
	return 0
}

func hostOf(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	return u.Host
}

func (p *prober) probe(ctx context.Context, c cid.Cid) record {
	rec := record{CID: c.String()}
	if p.router != "" {
		rec.Routing = p.findProviders(ctx, c)
	}
	if len(p.gateways) > 0 {
		rec.Block = p.rootBlock(ctx, c)
	}
	return rec
}

// findProviders asks the routing service which peers announce c. A 404 is
// the service's answer for "nobody", not an error.
func (p *prober) findProviders(ctx context.Context, c cid.Cid) *routing {
	if err := p.limits[hostOf(p.router)].wait(ctx); err != nil {
		return &routing{Providers: []provider{}, Error: err.Error()}
	}
	rc := rt.New(p.router)
	rc.HTTP, rc.Timeout, rc.Pace = p.http, p.routingTimeout, 0
	res := rc.Providers(ctx, c)
	return &res
}

// rootBlock asks each gateway in turn for c's block and stops at the first
// one whose bytes hash to c. An answer that does not verify counts for
// nothing, whatever its status.
func (p *prober) rootBlock(ctx context.Context, c cid.Cid) *block {
	res := &block{Attempts: []attempt{}}
	for _, g := range p.gateways {
		at := attempt{Gateway: g}
		data, status, ms, err := p.fetchBlock(ctx, g, c)
		at.Status, at.Millis = status, ms
		if err == nil {
			err = carfile.VerifyBlock(c, data)
		}
		if err != nil {
			at.Error = cleanErr(err)
			res.Attempts = append(res.Attempts, at)
			if ctx.Err() != nil {
				return res
			}
			continue
		}
		res.Attempts = append(res.Attempts, at)
		res.OK, res.Gateway, res.Millis, res.Bytes = true, g, ms, len(data)
		res.Kind, res.Size, res.DAGBytes, res.Links = carfile.Describe(c, data)
		return res
	}
	return res
}

func (p *prober) fetchBlock(ctx context.Context, gateway string, c cid.Cid) ([]byte, int, int64, error) {
	if err := p.limits[hostOf(gateway)].wait(ctx); err != nil {
		return nil, 0, 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, p.blockTimeout)
	defer cancel()
	started := time.Now()
	ms := func() int64 { return time.Since(started).Milliseconds() }

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gateway+"/ipfs/"+c.String()+"?format=raw", nil)
	if err != nil {
		return nil, 0, 0, err
	}
	req.Header.Set("Accept", "application/vnd.ipld.raw")
	req.Header.Set("User-Agent", userAgent)
	resp, err := p.http.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, 0, ms(), fmt.Errorf("no answer within %s", p.blockTimeout)
		}
		return nil, 0, ms(), err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, ms(), fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, carfile.MaxBlockSize+1))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, resp.StatusCode, ms(), fmt.Errorf("transfer not finished within %s", p.blockTimeout)
		}
		return nil, resp.StatusCode, ms(), err
	}
	return data, resp.StatusCode, ms(), nil
}

func cleanErr(err error) string {
	return netutil.Clean(err.Error(), 300)
}

type summary struct {
	announced, fetched     int
	both, onlyAnn, onlyGot int
	neither                int
	routingErrors          int
	kinds                  map[string]int
	fileBytes              uint64
}

func newSummary() *summary { return &summary{kinds: map[string]int{}} }

func (s *summary) add(r record) {
	ann := r.Routing != nil && len(r.Routing.Providers) > 0
	got := r.Block != nil && r.Block.OK
	if r.Routing != nil && r.Routing.Error != "" {
		s.routingErrors++
	}
	if ann {
		s.announced++
	}
	if got {
		s.fetched++
		s.kinds[r.Block.Kind]++
		s.fileBytes += r.Block.Size
	}
	switch {
	case ann && got:
		s.both++
	case ann:
		s.onlyAnn++
	case got:
		s.onlyGot++
	default:
		s.neither++
	}
}

func (s *summary) print(w io.Writer, total int, took time.Duration) {
	fmt.Fprintf(w, "\n%d CIDs in %s\n", total, took.Round(time.Second))
	fmt.Fprintf(w, "  announced by at least one peer:     %d\n", s.announced)
	fmt.Fprintf(w, "  root block fetched and verified:    %d\n", s.fetched)
	fmt.Fprintf(w, "  announced and fetched:              %d\n", s.both)
	fmt.Fprintf(w, "  announced, not fetched:             %d\n", s.onlyAnn)
	fmt.Fprintf(w, "  fetched, nobody announces it:       %d\n", s.onlyGot)
	fmt.Fprintf(w, "  neither:                            %d\n", s.neither)
	fmt.Fprintf(w, "  routing lookups that failed:        %d\n", s.routingErrors)
	kinds := make([]string, 0, len(s.kinds))
	for k := range s.kinds {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		fmt.Fprintf(w, "  kind %-28s %d\n", k+":", s.kinds[k])
	}
	fmt.Fprintf(w, "  bytes the fetched files declare:    %d\n", s.fileBytes)
}

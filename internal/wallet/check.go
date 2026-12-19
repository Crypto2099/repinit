package wallet

// The check asks, for each target, who announces it and for its root block.
// For a reference into a folder it walks the path one raw block at a time,
// the folder block, the shard blocks the name hashes to, then the end's own
// root block, because a CAR request for a path is not reliable: Filebase
// sends the whole file whatever dag-scope says, and Pinata cuts answers off
// (wallet-scan.md, section E2). Every block is verified before it is used,
// and kept under blocks/, so the folder blocks on a path stay with the
// backup as proof and a single-block file needs no second request.
//
// Results go to check.jsonl, one line per target as it is checked, so a
// stopped run keeps what it learned.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/kubo"
	"github.com/crypto2099/repinit/internal/netutil"
	"github.com/crypto2099/repinit/internal/routing"
)

type checkRec struct {
	Key          string           `json:"key"`
	Root         string           `json:"root"`
	Path         string           `json:"path,omitempty"`
	At           time.Time        `json:"at"`
	Routing      *routing.Summary `json:"routing,omitempty"`
	RoutingError string           `json:"routing_error,omitempty"`
	Found        bool             `json:"found"`
	Gateway      string           `json:"gateway,omitempty"`
	End          string           `json:"end,omitempty"`
	Steps        []checkStep      `json:"steps,omitempty"`
	// Missing is the block no gateway gave: the root, a folder or shard
	// block on the path, or the path's end.
	Missing string `json:"missing,omitempty"`
	// PathError says the path could not be followed though its blocks
	// came: no entry by the name, or something that is not a folder.
	PathError string         `json:"path_error,omitempty"`
	Kind      string         `json:"kind,omitempty"`
	Size      uint64         `json:"size,omitempty"`
	DAGBytes  uint64         `json:"dag_bytes,omitempty"`
	Links     int            `json:"links,omitempty"`
	Attempts  []checkAttempt `json:"attempts,omitempty"`
	// Limited says a source refused the missing block for coming too
	// soon (or was not asked because it had been given up on), so the
	// target was not answered by every source; the next run asks again.
	// readChecks sets it for records written before this rule.
	Limited bool  `json:"limited,omitempty"`
	Millis  int64 `json:"ms"`
}

type checkStep struct {
	CID    string `json:"cid"`
	Kind   string `json:"kind,omitempty"`
	Name   string `json:"name"`
	Shards int    `json:"shard_blocks,omitempty"`
}

type checkAttempt struct {
	Gateway string `json:"gateway"`
	Block   string `json:"block"`
	Error   string `json:"error"`
	Limited bool   `json:"limited,omitempty"`
	// Unavailable says the gateway could not be reached or answered with a
	// server error, which says nothing about the block.
	Unavailable bool `json:"unavailable,omitempty"`
}

// blockAsker is a place the check can ask for one raw block: a trustless
// gateway, or the user's IPFS node. The answer is verified by the caller.
type blockAsker interface {
	name() string
	block(ctx context.Context, c cid.Cid, idle time.Duration) ([]byte, error)
}

type gatewayAsker struct{ g *gateway.Client }

func (a gatewayAsker) name() string { return a.g.Base }
func (a gatewayAsker) block(ctx context.Context, c cid.Cid, idle time.Duration) ([]byte, error) {
	return a.g.Block(ctx, c, idle)
}

// kuboAsker asks the user's node, which searches the network itself. Its
// search is bounded by twice the idle timeout.
type kuboAsker struct{ k *kubo.Client }

func (a kuboAsker) name() string { return "your IPFS node" }
func (a kuboAsker) block(ctx context.Context, c cid.Cid, idle time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*idle)
	defer cancel()
	data, err := a.k.BlockGet(ctx, c.String(), carfile.MaxBlockSize)
	if err != nil {
		return nil, err
	}
	if err := carfile.VerifyBlock(c, data); err != nil {
		return nil, fmt.Errorf("the node's answer is not the block: %w", err)
	}
	return data, nil
}

type checker struct {
	dir        string
	gateways   []*gateway.Client
	askers     []blockAsker // the gateways in order, then the node
	router     *routing.Client
	workers    int
	idleFound  time.Duration // a block's timeout when somebody announces it
	idleNobody time.Duration // and when nobody does
	out        io.Writer
	// onCheck, if set, is called for every target finished, beside show.
	onCheck func(CheckEvent)

	mu   sync.Mutex
	file *os.File
	done int
	// given counts the root blocks each gateway has given, in earlier runs
	// and this one; failed names the gateways that refused or could not be
	// reached in this run.
	given  map[string]int
	failed map[string]bool
	// wins counts targets one gateway missed and another found; both counts
	// targets two gateways were each asked about and both missed. Both
	// come from earlier runs' records and this run's.
	wins map[[2]string]int
	both map[[2]string]int
}

// run checks every target that has no result yet, and returns the latest
// result of every target. recheck asks again about those not found.
func (ck *checker) run(ctx context.Context, targets []*btarget, recheck bool) (map[string]*checkRec, error) {
	path := filepath.Join(ck.dir, checkName)
	results, err := readChecks(path)
	if err != nil {
		return nil, err
	}
	ck.mu.Lock()
	ck.given, ck.failed = map[string]int{}, map[string]bool{}
	ck.wins, ck.both = map[[2]string]int{}, map[[2]string]int{}
	err = readHistory(path, ck.noteRecord)
	ck.mu.Unlock()
	if err != nil {
		return nil, err
	}
	var todo []*btarget
	for _, t := range targets {
		r := results[t.Key]
		if r == nil || r.Limited || (recheck && !r.Found && r.PathError == "") {
			todo = append(todo, t)
		}
	}
	fmt.Fprintf(ck.out, "Check: %d of %d targets to ask about.\n", len(todo), len(targets))
	if len(todo) == 0 {
		return results, nil
	}
	if err := os.MkdirAll(filepath.Join(ck.dir, blocksDirName), 0o755); err != nil {
		return nil, err
	}
	ck.file, err = os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer ck.file.Close()
	// A line cut off by a hard stop must not swallow the next record.
	if err := endLine(path, ck.file); err != nil {
		return nil, err
	}
	for _, g := range ck.gateways {
		// Nothing else can be asked for a block, so a refusal is waited
		// out, within the client's bounds.
		g.SetPatient(true)
	}
	started := time.Now()
	jobs := make(chan *btarget)
	var wg sync.WaitGroup
	var saveErr error
	for range ck.workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range jobs {
				rec, err := ck.one(ctx, t)
				if ctx.Err() != nil {
					return
				}
				ck.mu.Lock()
				if err != nil {
					// Not a finding about the target: nothing is saved.
					if saveErr == nil {
						saveErr = err
					}
					ck.mu.Unlock()
					continue
				}
				results[t.Key] = rec
				ck.noteRecord(rec)
				if rec.Found {
					// A gateway that gives a block is working again.
					delete(ck.failed, rec.Gateway)
				}
				if err := ck.save(rec); err != nil && saveErr == nil {
					saveErr = err
				}
				ck.done++
				ck.show(rec, ck.done, len(todo))
				if ck.onCheck != nil {
					ck.onCheck(CheckEvent{Done: ck.done, Total: len(todo), Root: rec.Root, Path: netutil.Clean(rec.Path, 200), Found: rec.Found, Limited: rec.Limited, PathError: rec.PathError, Kind: rec.Kind, Bytes: rec.DAGBytes})
				}
				ck.mu.Unlock()
			}
		}()
	}
feed:
	for _, t := range todo {
		select {
		case jobs <- t:
		case <-ctx.Done():
			break feed
		}
		ck.mu.Lock()
		failed := saveErr
		ck.mu.Unlock()
		if failed != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
	fmt.Fprintf(ck.out, "Check finished %d targets in %s.\n", ck.done, time.Since(started).Round(time.Second))
	if saveErr != nil {
		return nil, fmt.Errorf("the check stopped: %w", saveErr)
	}
	return results, ctx.Err()
}

func (ck *checker) save(rec *checkRec) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = ck.file.Write(append(b, '\n'))
	return err
}

func (ck *checker) show(r *checkRec, done, total int) {
	who := "router not asked"
	switch {
	case r.Routing != nil:
		who = announcedBy(*r.Routing)
	case r.RoutingError != "":
		who = "router failed"
	}
	what := r.Root
	if r.Path != "" {
		what += "/" + netutil.Clean(r.Path, 80)
	}
	switch {
	case r.Limited:
		fmt.Fprintf(ck.out, "check %d/%d NOT ANSWERED %s: a gateway refused for coming too soon, could not be reached, or had a server error; asked again on the next run\n", done, total, what)
	case r.PathError != "":
		fmt.Fprintf(ck.out, "check %d/%d PATH %s: %s\n", done, total, what, r.PathError)
	case !r.Found:
		fmt.Fprintf(ck.out, "check %d/%d NOT FOUND %s (%s, %.1fs)\n", done, total, what, who, float64(r.Millis)/1000)
	default:
		fmt.Fprintf(ck.out, "check %d/%d found %s: %s %s (%s; %s)\n", done, total, what, r.Kind, human(int64(r.DAGBytes)), who, r.Gateway)
	}
}

// announcedBy says who announces a CID, never that it is pinned.
func announcedBy(s routing.Summary) string {
	var parts []string
	parts = append(parts, s.Services...)
	if s.Others > 0 {
		n := fmt.Sprintf("%d other node", s.Others)
		if s.Others > 1 {
			n += "s"
		}
		parts = append(parts, n)
	}
	if len(parts) == 0 {
		return "nobody announces it"
	}
	return "announced by " + strings.Join(parts, ", ")
}

// one checks a target. An error is about this machine (a block that could
// not be kept on disk), not about the target, and stops the check.
func (ck *checker) one(ctx context.Context, t *btarget) (*checkRec, error) {
	started := time.Now()
	rec := &checkRec{Key: t.Key, Root: t.Root.String(), At: started.UTC()}
	if len(t.Segments) > 0 {
		rec.Path = netutil.Clean(strings.Join(t.Segments, "/"), 500)
	}
	defer func() { rec.Millis = time.Since(started).Milliseconds() }()

	idle := ck.idleFound
	if ck.router != nil {
		res := ck.router.Providers(ctx, t.Root)
		if res.Error != "" {
			rec.RoutingError = res.Error
		} else {
			s := routing.Summarize(res)
			rec.Routing = &s
			if !s.Announced() {
				idle = ck.idleNobody
			}
		}
	}
	g := &gwGetter{ctx: ctx, askers: ck.askersFor(rec), idle: idle, blocks: filepath.Join(ck.dir, blocksDirName), cache: map[string][]byte{}, failed: ck.fail}
	finish := func(missing cid.Cid) (*checkRec, error) {
		if err := g.diskError(); err != nil {
			return nil, err
		}
		rec.Attempts = g.attempts
		rec.Missing = missing.String()
		rec.Limited = refusedFor(rec.Attempts, rec.Missing)
		return rec, nil
	}

	cur := t.Root
	for _, name := range t.Segments {
		st, next, err := carfile.Lookup(ctx, g, cur, name)
		rec.Steps = append(rec.Steps, checkStep{CID: st.CID.String(), Kind: st.Kind, Name: netutil.Clean(name, 200), Shards: st.Shards})
		if err != nil {
			if m := g.lastMissing(); m.Defined() {
				return finish(m)
			}
			if err := g.diskError(); err != nil {
				return nil, err
			}
			rec.Attempts = g.attempts
			rec.PathError = netutil.Clean(err.Error(), 300)
			return rec, nil
		}
		cur = next
	}
	data, err := g.Get(cur)
	if err != nil {
		return finish(cur)
	}
	rec.Attempts = g.attempts
	rec.Found, rec.End, rec.Gateway = true, cur.String(), g.from
	rec.Kind, rec.Size, rec.DAGBytes, rec.Links = carfile.Describe(cur, data)
	return rec, nil
}

// minBothMissed is how many targets two gateways must both have been asked
// about, and both missed, before one of them is no longer asked alone.
const minBothMissed = 10

// askersFor says whom to ask about a target, in order. The gateways are
// ranked by the root blocks they have given, in earlier runs and this one,
// most first, ties in list order, and a gateway that has failed in this run
// last. Every gateway is asked, so a target is recorded as not found only
// when every gateway answered that it had not found it, with one exception
// for a target nobody announces: a gateway that is out-found by no other and
// whose every other gateway has missed at least minBothMissed targets that it
// missed too is given up on for such targets, and is asked alone, with the
// user's node after it. A gateway that has failed in this run is never asked
// alone. A gateway that is not asked records no attempt.
func (ck *checker) askersFor(rec *checkRec) []blockAsker {
	ck.mu.Lock()
	defer ck.mu.Unlock()
	var gws, rest []blockAsker
	for _, a := range ck.askers {
		if _, ok := a.(gatewayAsker); ok {
			gws = append(gws, a)
		} else {
			rest = append(rest, a)
		}
	}
	sort.SliceStable(gws, func(i, j int) bool {
		fi, fj := ck.failed[gws[i].name()], ck.failed[gws[j].name()]
		if fi != fj {
			return fj
		}
		return ck.given[gws[i].name()] > ck.given[gws[j].name()]
	})
	if rec.Routing != nil && !rec.Routing.Announced() && len(gws) > 1 {
		for _, a := range gws {
			if ck.given[a.name()] > 0 && !ck.failed[a.name()] && ck.leads(a.name(), gws) {
				return append([]blockAsker{a}, rest...)
			}
		}
	}
	return append(gws, rest...)
}

// leads says no other gateway has found what name missed, and every other
// gateway has missed minBothMissed targets that name missed too. The caller
// holds ck.mu.
func (ck *checker) leads(name string, gws []blockAsker) bool {
	for _, o := range gws {
		other := o.name()
		if other == name {
			continue
		}
		if ck.wins[[2]string{other, name}] > 0 || ck.both[pairKey(name, other)] < minBothMissed {
			return false
		}
	}
	return true
}

func pairKey(a, b string) [2]string {
	if b < a {
		a, b = b, a
	}
	return [2]string{a, b}
}

// noteRecord counts a finished record toward the ranking. The caller holds
// ck.mu, or is the only one running.
func (ck *checker) noteRecord(rec *checkRec) {
	names := map[string]bool{}
	for _, a := range ck.askers {
		if _, ok := a.(gatewayAsker); ok {
			names[a.name()] = true
		}
	}
	if rec.Found && names[rec.Gateway] {
		ck.given[rec.Gateway]++
	}
	// Gateways that answered that they did not have a block of this target.
	var missed []string
	seen := map[string]bool{}
	for _, a := range rec.Attempts {
		if names[a.Gateway] && !a.Limited && !a.Unavailable && !seen[a.Gateway] {
			seen[a.Gateway] = true
			missed = append(missed, a.Gateway)
		}
	}
	switch {
	case rec.Found:
		for _, m := range missed {
			if m != rec.Gateway && names[rec.Gateway] {
				ck.wins[[2]string{rec.Gateway, m}]++
			}
		}
	case rec.PathError == "" && !rec.Limited:
		for x := range missed {
			for y := x + 1; y < len(missed); y++ {
				ck.both[pairKey(missed[x], missed[y])]++
			}
		}
	}
}

// fail notes that a gateway refused or could not be reached.
func (ck *checker) fail(name string) {
	ck.mu.Lock()
	ck.failed[name] = true
	ck.mu.Unlock()
}

// gwGetter fetches blocks for one target from the askers in order, and
// keeps each verified block under blocks/ by its CIDv1. boxo may read a
// sharded folder's shards in parallel, so it is locked.
type gwGetter struct {
	ctx    context.Context
	askers []blockAsker
	idle   time.Duration
	blocks string

	mu       sync.Mutex
	cache    map[string][]byte
	attempts []checkAttempt
	from     string
	missing  cid.Cid
	disk     error // a verified block that could not be kept
	failed   func(gateway string)
}

var errNoGateway = errors.New("no gateway gave the block")

func (g *gwGetter) Get(c cid.Cid) ([]byte, error) {
	g.mu.Lock()
	if data, ok := g.cache[c.KeyString()]; ok {
		g.mu.Unlock()
		return data, nil
	}
	g.mu.Unlock()
	if data, err := readBlock(g.blocks, c); err == nil {
		g.keep(c, data, "")
		return data, nil
	}
	for _, a := range g.askers {
		data, err := a.block(g.ctx, c, g.idle)
		if err == nil {
			if err := writeBlock(g.blocks, c, data); err != nil {
				err = fmt.Errorf("could not keep block %s on disk: %w", c, err)
				g.mu.Lock()
				g.disk = err
				g.mu.Unlock()
				return nil, err
			}
			g.keep(c, data, a.name())
			return data, nil
		}
		if g.ctx.Err() != nil {
			return nil, g.ctx.Err()
		}
		at := checkAttempt{
			Gateway: a.name(), Block: c.String(),
			Error: netutil.Clean(err.Error(), 300), Limited: errors.Is(err, gateway.ErrLimited),
		}
		if _, ok := a.(gatewayAsker); ok {
			at.Unavailable = gateway.IsUnavailable(err)
			if (at.Limited || at.Unavailable) && g.failed != nil {
				g.failed(a.name())
			}
		}
		g.mu.Lock()
		g.attempts = append(g.attempts, at)
		g.mu.Unlock()
	}
	g.mu.Lock()
	g.missing = c
	g.mu.Unlock()
	return nil, fmt.Errorf("%w %s", errNoGateway, c)
}

func (g *gwGetter) keep(c cid.Cid, data []byte, from string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cache[c.KeyString()] = data
	if from != "" {
		g.from = from
	} else if g.from == "" {
		g.from = "kept from an earlier check"
	}
}

func (g *gwGetter) lastMissing() cid.Cid {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.missing
}

func (g *gwGetter) diskError() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.disk
}

// refusedFor says a source refused the missing block for coming too soon
// (or was not asked because it had been given up on), or could not be
// reached or answered with a server error. Such a target was not answered
// by every source, so it is not recorded as not found.
func refusedFor(attempts []checkAttempt, missing string) bool {
	for _, a := range attempts {
		if a.Block == missing && (a.Limited || a.Unavailable) {
			return true
		}
	}
	return false
}

// endLine adds a line break to a file that does not end with one.
func endLine(path string, f *os.File) error {
	r, err := os.Open(path)
	if err != nil {
		return err
	}
	defer r.Close()
	fi, err := r.Stat()
	if err != nil || fi.Size() == 0 {
		return err
	}
	last := make([]byte, 1)
	if _, err := r.ReadAt(last, fi.Size()-1); err != nil {
		return err
	}
	if last[0] != '\n' {
		_, err = f.Write([]byte{'\n'})
	}
	return err
}

func blockPath(dir string, c cid.Cid) string { return filepath.Join(dir, canonical(c)) }

// readBlock reads a kept block and verifies it again.
func readBlock(dir string, c cid.Cid) ([]byte, error) {
	data, err := os.ReadFile(blockPath(dir, c))
	if err != nil {
		return nil, err
	}
	if len(data) > carfile.MaxBlockSize {
		return nil, errors.New("kept block is too large")
	}
	if err := carfile.VerifyBlock(c, data); err != nil {
		return nil, err
	}
	return data, nil
}

func writeBlock(dir string, c cid.Cid, data []byte) error {
	final := blockPath(dir, c)
	if _, err := readBlock(dir, c); err == nil {
		return nil
	}
	f, err := os.CreateTemp(dir, ".block-*")
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(f.Name())
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return err
	}
	if err := fsutil.Rename(f.Name(), final); err != nil {
		os.Remove(f.Name())
		return err
	}
	return nil
}

// readChecks reads check.jsonl; the latest line for a key wins. A line cut
// off by a stop is skipped, and its target is checked again.
func readChecks(path string) (map[string]*checkRec, error) {
	out := map[string]*checkRec{}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var r checkRec
		if json.Unmarshal(sc.Bytes(), &r) != nil || r.Key == "" {
			continue
		}
		if !r.Found && r.PathError == "" && refusedFor(r.Attempts, r.Missing) {
			r.Limited = true
		}
		out[r.Key] = &r
	}
	return out, sc.Err()
}

// readHistory passes every record of check.jsonl to note, in order.
func readHistory(path string, note func(*checkRec)) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var r checkRec
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.Key != "" {
			if !r.Found && r.PathError == "" && refusedFor(r.Attempts, r.Missing) {
				r.Limited = true
			}
			note(&r)
		}
	}
	return sc.Err()
}

// localSource gives the backup stage a CID whose DAG the check kept under
// blocks/, whole as a single-block file's is, or in part: the check keeps
// only the root block of a larger file.
type localSource struct{ dir string }

func (localSource) Name() string    { return "blocks kept by the check" }
func (localSource) Networked() bool { return false }

var errNotAllKept = errors.New("the check did not keep every block")

func (l localSource) Fetch(ctx context.Context, c cid.Cid, tmpDir string, limit int64) (*carfile.Store, string, error) {
	s, err := carfile.NewSpool(tmpDir)
	if err != nil {
		return nil, "", err
	}
	s.SetLimit(limit)
	if err := l.Fill(ctx, c, s); err != nil {
		s.Close()
		return nil, "", err
	}
	return s, "", nil
}

// Fill copies into st the blocks of the DAG under c that blocks/ holds,
// without a request, and returns an error when some are missing. A block
// that is not there, or does not verify, ends only its own branch: the
// blocks of the other branches are still copied.
func (l localSource) Fill(ctx context.Context, c cid.Cid, st *carfile.Store) error {
	seen := map[string]bool{}
	stack := []cid.Cid{c}
	complete := true
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if id.Prefix().MhType == mh.IDENTITY || seen[id.KeyString()] {
			continue
		}
		seen[id.KeyString()] = true
		data, err := readBlock(l.dir, id)
		if err != nil {
			complete = false
			continue
		}
		if err := st.Put(id, data); err != nil {
			return err
		}
		links, err := carfile.Links(id, data)
		if err != nil {
			return err
		}
		for i := len(links) - 1; i >= 0; i-- {
			stack = append(stack, links[i])
		}
	}
	if !complete {
		return errNotAllKept
	}
	return nil
}

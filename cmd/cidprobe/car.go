package main

// The -car mode asks every gateway for a CAR, of a CID or of a path below a
// folder CID, and checks the answer itself: every block hashes to its CID,
// the path is resolved from the blocks that came (the header's roots are
// not trusted, as the trustless gateway spec says), and for a file the
// bytes read out of the DAG are counted against the size its root block
// declares.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs/hamt"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/netutil"
)

// target is one input line: a root CID and, for a reference into a folder,
// the path below it. Each segment is percent-decoded once, which is how the
// path gateway spec turns a request path into a content path.
type target struct {
	Root     cid.Cid
	Segments []string
}

func (t target) path() string { return strings.Join(t.Segments, "/") }

// readTargets reads one CID or CID/path per line, skipping blank lines,
// comments and repeats. An ipfs:// prefix and a trailing slash are allowed.
// A line that cannot be read stops the run before anything is sent, and
// its text is never echoed: a recovery phrase pasted by mistake must not
// reach the screen.
func readTargets(r io.Reader, allowPath bool) ([]target, error) {
	var out []target
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "ipfs://")
		root, rest, _ := strings.Cut(line, "/")
		c, err := cid.Decode(root)
		if err != nil {
			return nil, fmt.Errorf("line %d is not a CID", n)
		}
		t := target{Root: c}
		for _, seg := range strings.Split(rest, "/") {
			if seg == "" {
				continue
			}
			name, err := url.PathUnescape(seg)
			if err != nil {
				return nil, fmt.Errorf("line %d: the path is not valid percent-encoding", n)
			}
			if name == "." || name == ".." || strings.Contains(name, "/") {
				return nil, fmt.Errorf("line %d: the path has a segment no folder entry can have", n)
			}
			t.Segments = append(t.Segments, name)
		}
		if len(t.Segments) > 0 && !allowPath {
			return nil, fmt.Errorf("line %d has a path below the CID; paths need -car", n)
		}
		key := c.KeyString() + "/" + t.path()
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, t)
	}
	return out, sc.Err()
}

type carRecord struct {
	Root    string      `json:"root"`
	Path    string      `json:"path,omitempty"`
	Scope   string      `json:"scope"`
	Answers []carAnswer `json:"answers"`
}

// carAnswer is what one gateway sent and what the blocks show.
type carAnswer struct {
	Gateway     string `json:"gateway"`
	Status      int    `json:"status,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Redirected  string `json:"redirected_to,omitempty"`
	Millis      int64  `json:"ms"`
	// Error is a refusal, a transport error or a bad block. Blocks read
	// before it are still examined. Bytes counts the CAR's bytes as they
	// arrived, header and sections included.
	Error  string   `json:"error,omitempty"`
	Roots  []string `json:"roots,omitempty"`
	RootIs string   `json:"roots_are,omitempty"`
	Blocks int      `json:"blocks"`
	Bytes  int64    `json:"bytes"`
	Capped bool     `json:"capped,omitempty"`

	Steps []step `json:"steps,omitempty"`
	// PathOK is set when there was a path and every folder block on it
	// came and held the next name.
	PathOK    bool   `json:"path_ok"`
	PathError string `json:"path_error,omitempty"`

	Terminal  string   `json:"terminal,omitempty"`
	Kind      string   `json:"kind,omitempty"`
	Size      uint64   `json:"size,omitempty"`
	Complete  bool     `json:"complete"`
	Missing   string   `json:"missing,omitempty"`
	ReadBytes int64    `json:"read_bytes,omitempty"`
	SizeOK    *bool    `json:"size_matches,omitempty"`
	Entries   int      `json:"entries,omitempty"`
	Names     []string `json:"names,omitempty"`
	// Extra counts blocks that are neither on the path nor part of what
	// the scope asked for at its end.
	Extra int `json:"extra"`
}

// step is one folder passed on the way to the path's end.
type step struct {
	CID    string `json:"cid"`
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Shards int    `json:"shard_blocks,omitempty"`
}

const maxNames = 12

func (p *prober) probeCAR(ctx context.Context, t target) carRecord {
	rec := carRecord{Root: t.Root.String(), Path: netutil.Clean(t.path(), 400), Scope: p.scope, Answers: []carAnswer{}}
	for _, g := range p.gateways {
		rec.Answers = append(rec.Answers, p.fetchCAR(ctx, g, t))
		if ctx.Err() != nil {
			break
		}
	}
	return rec
}

func (p *prober) fetchCAR(ctx context.Context, gateway string, t target) (ans carAnswer) {
	ans.Gateway = gateway
	if err := p.limits[hostOf(gateway)].wait(ctx); err != nil {
		ans.Error = err.Error()
		return ans
	}
	ctx, cancel := context.WithTimeout(ctx, p.carTimeout)
	defer cancel()
	started := time.Now()
	defer func() { ans.Millis = time.Since(started).Milliseconds() }()

	u := gateway + "/ipfs/" + t.Root.String()
	for _, seg := range t.Segments {
		u += "/" + url.PathEscape(seg)
	}
	u += "?format=car&dag-scope=" + p.scope
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		ans.Error = err.Error()
		return ans
	}
	req.Header.Set("Accept", "application/vnd.ipld.car; version=1; order=dfs; dups=n")
	req.Header.Set("User-Agent", userAgent)
	resp, err := p.http.Do(req)
	if err != nil {
		ans.Error = timeoutOr(err, "no answer within "+p.carTimeout.String())
		return ans
	}
	defer resp.Body.Close()
	ans.Status = resp.StatusCode
	ans.ContentType = netutil.Clean(resp.Header.Get("Content-Type"), 120)
	if h := resp.Request.URL.Host; h != hostOf(gateway) {
		ans.Redirected = netutil.Clean(h, 200)
	}
	if resp.StatusCode != http.StatusOK {
		ans.Error = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, netutil.Clean(netutil.Snippet(resp.Body, 200), 200))
		return ans
	}

	s, err := carfile.NewSpool(p.tmp)
	if err != nil {
		ans.Error = err.Error()
		return ans
	}
	defer s.Close()
	s.SetLimit(p.maxBytes)
	body := &countingReader{r: resp.Body}
	roots, err := carfile.ReadCARAnyRoot(body, s)
	ans.Bytes = body.n
	for _, r := range roots {
		ans.Roots = append(ans.Roots, r.String())
	}
	if err != nil {
		ans.Capped = errors.Is(err, carfile.ErrSpoolFull)
		ans.Error = timeoutOr(err, "transfer not finished within "+p.carTimeout.String())
	}
	ans.Blocks = s.Len()
	examine(ctx, &ans, s, t, p.scope)
	switch {
	case len(roots) == 0:
		ans.RootIs = "none"
	case len(roots) == 1 && roots[0].Equals(t.Root):
		ans.RootIs = "root"
	case len(roots) == 1 && ans.Terminal != "" && roots[0].String() == ans.Terminal:
		ans.RootIs = "path end"
	default:
		ans.RootIs = "other"
	}
	return ans
}

func timeoutOr(err error, msg string) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return msg
	}
	return cleanErr(err)
}

// examine resolves the path from the blocks held, then checks what the
// scope asked for at the path's end.
func examine(ctx context.Context, ans *carAnswer, s *carfile.Store, t target, scope string) {
	tr := &tracking{s: s, used: map[string]bool{}}
	defer func() { ans.Extra = s.Len() - tr.count() }()

	cur := t.Root
	for i, name := range t.Segments {
		st, next, err := lookup(ctx, tr, cur, name)
		if st.CID != "" {
			ans.Steps = append(ans.Steps, st)
		}
		if err != nil {
			ans.PathError = fmt.Sprintf("step %d: %s", i+1, cleanErr(err))
			return
		}
		cur = next
	}
	ans.PathOK = len(t.Segments) > 0
	ans.Terminal = cur.String()

	data, err := tr.Get(cur)
	if err != nil {
		ans.Missing = cur.String()
		return
	}
	ans.Kind, ans.Size, _, _ = carfile.Describe(cur, data)

	switch {
	case scope == "block":
		ans.Complete = true
	case ans.Kind == "file":
		if _, err := carfile.Walk(cur, tr, nil); err != nil {
			ans.Missing = cleanErr(err)
			return
		}
		ans.Complete = true
		fr, err := carfile.NewFileReaderContext(ctx, cur, tr)
		if err != nil {
			ans.Missing = "file cannot be read: " + cleanErr(err)
			return
		}
		n, err := io.Copy(io.Discard, fr)
		ans.ReadBytes = n
		if err != nil {
			ans.Missing = "file cannot be read: " + cleanErr(err)
			return
		}
		ok := uint64(n) == ans.Size
		ans.SizeOK = &ok
	case ans.Kind == "directory":
		pn, err := merkledag.DecodeProtobuf(data)
		if err != nil {
			ans.Missing = cleanErr(err)
			return
		}
		ans.Complete = true
		ans.Entries = len(pn.Links())
		for _, l := range pn.Links() {
			if len(ans.Names) == maxNames {
				break
			}
			ans.Names = append(ans.Names, netutil.Clean(l.Name, 120))
		}
		if scope == "all" {
			if _, err := carfile.Walk(cur, tr, nil); err != nil {
				ans.Complete = false
				ans.Missing = cleanErr(err)
			}
		}
	case ans.Kind == "directory, sharded":
		sh, err := hamt.NewHamtFromDag(carfile.DAG(tr), carfile.Node(cur, data))
		if err != nil {
			ans.Missing = cleanErr(err)
			return
		}
		ls, err := sh.EnumLinks(ctx)
		if err != nil {
			ans.Missing = cleanErr(err)
			return
		}
		ans.Complete = true
		ans.Entries = len(ls)
		sort.Slice(ls, func(i, j int) bool { return ls[i].Name < ls[j].Name })
		for _, l := range ls {
			if len(ans.Names) == maxNames {
				break
			}
			ans.Names = append(ans.Names, netutil.Clean(l.Name, 120))
		}
		if scope == "all" {
			if _, err := carfile.Walk(cur, tr, nil); err != nil {
				ans.Complete = false
				ans.Missing = cleanErr(err)
			}
		}
	default:
		if _, err := carfile.Walk(cur, tr, nil); err != nil {
			ans.Missing = cleanErr(err)
			return
		}
		ans.Complete = true
	}
}

// lookup finds name in the folder at dir. It reports the folder's kind and,
// for a sharded folder, how many shard blocks the lookup read.
func lookup(ctx context.Context, tr *tracking, dir cid.Cid, name string) (step, cid.Cid, error) {
	st := step{CID: dir.String(), Name: netutil.Clean(name, 200)}
	cs, next, err := carfile.Lookup(ctx, tr, dir, name)
	st.Kind, st.Shards = cs.Kind, cs.Shards
	return st, next, err
}

// tracking reads blocks from a Store and remembers which ones were read,
// so blocks that came but serve nothing can be counted. boxo walks a
// sharded folder's shards in parallel, so the record is locked.
type tracking struct {
	s    *carfile.Store
	mu   sync.Mutex
	used map[string]bool
}

func (t *tracking) Get(c cid.Cid) ([]byte, error) {
	data, err := t.s.Get(c)
	if err == nil && c.Prefix().MhType != mh.IDENTITY {
		t.mu.Lock()
		t.used[string(c.Hash())] = true
		t.mu.Unlock()
	}
	return data, err
}

func (t *tracking) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.used)
}

// countingReader counts the bytes of the CAR as they arrive.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// carSummary counts, per gateway, how the answers went.
type carSummary struct {
	order []string
	by    map[string]*gwCount
}

type gwCount struct {
	answered, empty, pathOK, complete, sizeOK, sizeBad, extra int
	roots                                                     map[string]int
	refused                                                   map[int]int
	errors                                                    int
}

func newCarSummary(gateways []string) *carSummary {
	s := &carSummary{order: gateways, by: map[string]*gwCount{}}
	for _, g := range gateways {
		s.by[g] = &gwCount{roots: map[string]int{}, refused: map[int]int{}}
	}
	return s
}

func (s *carSummary) add(r carRecord) {
	for _, a := range r.Answers {
		c := s.by[a.Gateway]
		if c == nil {
			continue
		}
		switch {
		case a.Status == http.StatusOK:
			c.answered++
			c.roots[a.RootIs]++
			if a.Blocks == 0 {
				c.empty++
			}
		case a.Status != 0:
			c.refused[a.Status]++
		default:
			c.errors++
		}
		if a.PathOK {
			c.pathOK++
		}
		if a.Complete {
			c.complete++
		}
		if a.SizeOK != nil {
			if *a.SizeOK {
				c.sizeOK++
			} else {
				c.sizeBad++
			}
		}
		if a.Extra > 0 {
			c.extra++
		}
	}
}

func (s *carSummary) print(w io.Writer, total int, took time.Duration) {
	fmt.Fprintf(w, "\n%d targets in %s\n", total, took.Round(time.Second))
	for _, g := range s.order {
		c := s.by[g]
		fmt.Fprintf(w, "%s\n", g)
		fmt.Fprintf(w, "  answered 200:                       %d\n", c.answered)
		fmt.Fprintf(w, "  answered 200 with no blocks:        %d\n", c.empty)
		fmt.Fprintf(w, "  path resolved from the blocks:      %d\n", c.pathOK)
		fmt.Fprintf(w, "  complete for the scope:             %d\n", c.complete)
		fmt.Fprintf(w, "  file size equals bytes read:        %d\n", c.sizeOK)
		fmt.Fprintf(w, "  file size differs from bytes read:  %d\n", c.sizeBad)
		fmt.Fprintf(w, "  answers with blocks not asked for:  %d\n", c.extra)
		fmt.Fprintf(w, "  no answer or a broken one:          %d\n", c.errors)
		codes := make([]int, 0, len(c.refused))
		for code := range c.refused {
			codes = append(codes, code)
		}
		sort.Ints(codes)
		for _, code := range codes {
			fmt.Fprintf(w, "  HTTP %d:                           %d\n", code, c.refused[code])
		}
		kinds := make([]string, 0, len(c.roots))
		for k := range c.roots {
			kinds = append(kinds, k)
		}
		sort.Strings(kinds)
		for _, k := range kinds {
			fmt.Fprintf(w, "  header roots are %-18s %d\n", k+":", c.roots[k])
		}
	}
}

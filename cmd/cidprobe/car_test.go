package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs/hamt"
	"github.com/ipfs/go-cid"
	format "github.com/ipfs/go-ipld-format"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/testutil"
)

// recordingDAG remembers which nodes boxo's own HAMT lookup reads, so a
// test can send exactly the shard blocks a gateway should send.
type recordingDAG struct {
	format.DAGService
	mu   sync.Mutex
	read []cid.Cid
}

func (r *recordingDAG) Get(ctx context.Context, c cid.Cid) (format.Node, error) {
	r.mu.Lock()
	r.read = append(r.read, c)
	r.mu.Unlock()
	return r.DAGService.Get(ctx, c)
}

// dagBlocks lists the blocks of the DAG under root in walk order.
func dagBlocks(t *testing.T, d *testutil.MemDAG, root cid.Cid) []cid.Cid {
	t.Helper()
	var out []cid.Cid
	if _, err := carfile.Walk(root, d, func(c cid.Cid, _ []byte) error {
		out = append(out, c)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func without(cs []cid.Cid, drop cid.Cid) []cid.Cid {
	var out []cid.Cid
	for _, c := range cs {
		if !c.Equals(drop) {
			out = append(out, c)
		}
	}
	return out
}

type carFixture struct {
	d             *testutil.MemDAG
	outer, inner  cid.Cid
	file, small   cid.Cid
	fileData      []byte
	sharded       cid.Cid
	shardName     string
	shardFile     cid.Cid
	shardFileData []byte
	shardPath     []cid.Cid // shard blocks boxo reads to find shardName
	answers       map[string][]byte
	roots         map[string][]cid.Cid
}

const spaced = "Cacophonous Blaze Morana.png"

func newCarFixture(t *testing.T) *carFixture {
	t.Helper()
	f := &carFixture{d: testutil.NewMemDAG(), answers: map[string][]byte{}}
	f.fileData = testutil.RandomBytes(11, 600<<10)
	f.inner = testutil.ImportDir(t, f.d, map[string][]byte{spaced: f.fileData, "a.png": []byte("a")})
	f.file = testutil.ImportFile(t, f.d, f.fileData, testutil.KuboDefault)
	f.small = testutil.ImportFile(t, f.d, []byte("a"), testutil.KuboDefault)

	// The outer folder holds the inner one under "sub".
	f.outer = testutil.ImportDir(t, f.d, map[string][]byte{"readme.txt": []byte("r")})
	outerNode, err := f.d.GetNode(context.Background(), f.outer)
	if err != nil {
		t.Fatal(err)
	}
	innerNode, err := f.d.GetNode(context.Background(), f.inner)
	if err != nil {
		t.Fatal(err)
	}
	pn := outerNode.Copy().(*merkledag.ProtoNode)
	if err := pn.AddNodeLink("sub", innerNode); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Add(context.Background(), pn); err != nil {
		t.Fatal(err)
	}
	f.outer = pn.Cid()

	files := map[string][]byte{}
	for i := 0; i < 40; i++ {
		files[fmt.Sprintf("card-%02d.png", i)] = []byte(fmt.Sprintf("card %d", i))
	}
	f.shardFileData = testutil.RandomBytes(12, 300<<10)
	files["card-07.png"] = f.shardFileData
	f.sharded = testutil.ImportShardedDir(t, f.d, files, 8)
	// Use an entry that sits in a sub-shard, so the lookup passes through
	// more than one shard block: the multi-chunk file if it does.
	pick := func(name string) bool {
		rec := &recordingDAG{DAGService: f.d.DAGService()}
		root, err := f.d.GetNode(context.Background(), f.sharded)
		if err != nil {
			t.Fatal(err)
		}
		sh, err := hamt.NewHamtFromDag(rec, root)
		if err != nil {
			t.Fatal(err)
		}
		l, err := sh.Find(context.Background(), name)
		if err != nil {
			t.Fatal(err)
		}
		if len(rec.read) == 0 {
			return false
		}
		f.shardName, f.shardFile = name, l.Cid
		f.shardPath = append([]cid.Cid{f.sharded}, rec.read...)
		return true
	}
	if !pick("card-07.png") {
		for name := range files {
			if pick(name) {
				break
			}
		}
	}
	if f.shardName == "" {
		t.Fatal("no entry of the sharded folder sits in a sub-shard")
	}
	return f
}

func (f *carFixture) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("format") != "car" {
			http.Error(w, "car only", http.StatusBadRequest)
			return
		}
		key := r.URL.Path + "?" + r.URL.Query().Get("dag-scope")
		b, ok := f.answers[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testProber(t *testing.T, gateways ...string) *prober {
	p := &prober{
		http:       &http.Client{},
		gateways:   gateways,
		limits:     map[string]*limiter{},
		scope:      "entity",
		maxBytes:   64 << 20,
		carTimeout: 10 * time.Second,
		tmp:        t.TempDir(),
	}
	for _, g := range gateways {
		p.limits[hostOf(g)] = newLimiter(1000)
	}
	return p
}

func TestCARPathThroughPlainFolders(t *testing.T) {
	f := newCarFixture(t)
	file := dagBlocks(t, f.d, f.file)
	if len(file) != 4 {
		t.Fatalf("fixture file has %d blocks, want 4", len(file))
	}
	whole := append([]cid.Cid{f.outer, f.inner}, file...)
	base := "/ipfs/" + f.outer.String() + "/sub/" + spaced + "?"
	f.answers[base+"entity"] = testutil.CARWith(t, f.d, []cid.Cid{f.outer}, whole...)
	srv := f.serve(t)
	p := testProber(t, srv.URL)
	tg := target{Root: f.outer, Segments: []string{"sub", spaced}}

	a := p.fetchCAR(context.Background(), srv.URL, tg)
	if a.Status != 200 || !a.PathOK || !a.Complete || a.SizeOK == nil || !*a.SizeOK {
		t.Fatalf("whole answer: %+v", a)
	}
	if a.Terminal != f.file.String() || a.Kind != "file" || a.Size != uint64(len(f.fileData)) || a.ReadBytes != int64(len(f.fileData)) {
		t.Fatalf("path end: %+v", a)
	}
	if len(a.Steps) != 2 || a.Steps[0].Kind != "directory" || a.Steps[1].Name != spaced || a.Extra != 0 || a.RootIs != "root" {
		t.Fatalf("steps, extra or roots: %+v", a)
	}
	if a.Blocks != 6 || a.Bytes == 0 {
		t.Fatalf("blocks %d, bytes %d", a.Blocks, a.Bytes)
	}

	// A slow answer's time is recorded.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(30 * time.Millisecond)
		http.NotFound(w, r)
	}))
	defer slow.Close()
	p.limits[hostOf(slow.URL)] = newLimiter(1000)
	if a := p.fetchCAR(context.Background(), slow.URL, tg); a.Millis < 30 {
		t.Fatalf("time %d ms, want at least 30", a.Millis)
	}

	// The middle folder's block left out: the path cannot be followed.
	f.answers[base+"entity"] = testutil.CARWith(t, f.d, []cid.Cid{f.outer}, without(whole, f.inner)...)
	a = p.fetchCAR(context.Background(), srv.URL, tg)
	if a.PathOK || !strings.Contains(a.PathError, "step 2") || !strings.Contains(a.PathError, "missing") || a.Complete {
		t.Fatalf("missing folder block: %+v", a)
	}
	if a.Extra != len(file) {
		t.Fatalf("the file's blocks should count as extra when the path cannot reach them: %+v", a)
	}

	// A chunk of the file left out: the path holds, the file is incomplete.
	f.answers[base+"entity"] = testutil.CARWith(t, f.d, []cid.Cid{f.outer}, without(whole, file[2])...)
	a = p.fetchCAR(context.Background(), srv.URL, tg)
	if !a.PathOK || a.Complete || a.Missing == "" || a.SizeOK != nil {
		t.Fatalf("missing chunk: %+v", a)
	}

	// The file's CID named as the root, and an unrelated block added.
	f.answers[base+"entity"] = testutil.CARWith(t, f.d, []cid.Cid{f.file}, append(whole, f.small)...)
	a = p.fetchCAR(context.Background(), srv.URL, tg)
	if !a.Complete || a.RootIs != "path end" || a.Extra != 1 {
		t.Fatalf("roots and extra: %+v", a)
	}

	// A name the folder does not hold.
	f.answers["/ipfs/"+f.outer.String()+"/sub/b.png?entity"] = testutil.CARWith(t, f.d, []cid.Cid{f.outer}, f.outer, f.inner)
	a = p.fetchCAR(context.Background(), srv.URL, target{Root: f.outer, Segments: []string{"sub", "b.png"}})
	if a.PathOK || !strings.Contains(a.PathError, "no entry") {
		t.Fatalf("absent name: %+v", a)
	}

	// Nothing for this path: a refusal is recorded with its status.
	a = p.fetchCAR(context.Background(), srv.URL, target{Root: f.outer, Segments: []string{"nothing"}})
	if a.Status != 404 || !strings.HasPrefix(a.Error, "HTTP 404") || a.PathOK {
		t.Fatalf("404: %+v", a)
	}
}

func TestCARPathThroughShardedFolder(t *testing.T) {
	f := newCarFixture(t)
	if len(f.shardPath) < 2 {
		t.Fatalf("lookup read %d shard blocks; the fixture needs a sub-shard", len(f.shardPath))
	}
	file := dagBlocks(t, f.d, f.shardFile)
	blocks := append(append([]cid.Cid{}, f.shardPath...), file...)
	f.answers["/ipfs/"+f.sharded.String()+"/"+f.shardName+"?entity"] = testutil.CARWith(t, f.d, []cid.Cid{f.sharded}, blocks...)
	srv := f.serve(t)
	p := testProber(t, srv.URL)

	a := p.fetchCAR(context.Background(), srv.URL, target{Root: f.sharded, Segments: []string{f.shardName}})
	if !a.PathOK || !a.Complete || a.Terminal != f.shardFile.String() || a.Extra != 0 {
		t.Fatalf("sharded path: %+v", a)
	}
	if len(a.Steps) != 1 || a.Steps[0].Kind != "directory, sharded" || a.Steps[0].Shards != len(f.shardPath) {
		t.Fatalf("steps: %+v, want %d shard blocks", a.Steps, len(f.shardPath))
	}

	// One shard block on the path left out.
	f.answers["/ipfs/"+f.sharded.String()+"/"+f.shardName+"?entity"] = testutil.CARWith(t, f.d, []cid.Cid{f.sharded}, without(blocks, f.shardPath[len(f.shardPath)-1])...)
	a = p.fetchCAR(context.Background(), srv.URL, target{Root: f.sharded, Segments: []string{f.shardName}})
	if a.PathOK || !strings.Contains(a.PathError, "shard block is missing") {
		t.Fatalf("missing shard: %+v", a)
	}

	// The whole sharded folder at entity scope: its entries are counted.
	all := dagBlocks(t, f.d, f.sharded)
	f.answers["/ipfs/"+f.sharded.String()+"?entity"] = testutil.CARWith(t, f.d, []cid.Cid{f.sharded}, all...)
	a = p.fetchCAR(context.Background(), srv.URL, target{Root: f.sharded})
	if !a.Complete || a.Kind != "directory, sharded" || a.Entries != 40 || len(a.Names) != maxNames {
		t.Fatalf("sharded folder: %+v", a)
	}
}

func TestCARScopesAndLimits(t *testing.T) {
	f := newCarFixture(t)
	file := dagBlocks(t, f.d, f.file)
	f.answers["/ipfs/"+f.file.String()+"?block"] = testutil.CARWith(t, f.d, []cid.Cid{f.file}, f.file)
	f.answers["/ipfs/"+f.file.String()+"?entity"] = testutil.CARWith(t, f.d, []cid.Cid{f.file}, file...)
	f.answers["/ipfs/"+f.inner.String()+"?entity"] = testutil.CARWith(t, f.d, []cid.Cid{f.inner}, f.inner)
	srv := f.serve(t)
	p := testProber(t, srv.URL)

	p.scope = "block"
	a := p.fetchCAR(context.Background(), srv.URL, target{Root: f.file})
	if a.PathOK || len(a.Steps) != 0 {
		t.Fatalf("a bare CID has no path to resolve: %+v", a)
	}
	if !a.Complete || a.Kind != "file" || a.Size != uint64(len(f.fileData)) || a.SizeOK != nil || a.Extra != 0 {
		t.Fatalf("block scope: %+v", a)
	}

	p.scope = "entity"
	a = p.fetchCAR(context.Background(), srv.URL, target{Root: f.inner})
	if !a.Complete || a.Kind != "directory" || a.Entries != 2 || len(a.Names) != 2 {
		t.Fatalf("folder at entity scope: %+v", a)
	}

	p.maxBytes = 300 << 10
	a = p.fetchCAR(context.Background(), srv.URL, target{Root: f.file})
	if !a.Capped || a.Complete || a.Error == "" {
		t.Fatalf("over the limit: %+v", a)
	}
}

func TestCARRedirectIsRecorded(t *testing.T) {
	f := newCarFixture(t)
	f.answers["/ipfs/"+f.small.String()+"?entity"] = testutil.CARWith(t, f.d, []cid.Cid{f.small}, f.small)
	to := f.serve(t)
	from := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, to.URL+r.URL.RequestURI(), http.StatusMovedPermanently)
	}))
	defer from.Close()
	p := testProber(t, from.URL)
	a := p.fetchCAR(context.Background(), from.URL, target{Root: f.small})
	if !a.Complete || a.Redirected != hostOf(to.URL) {
		t.Fatalf("redirect: %+v", a)
	}
}

func TestReadTargetsWithPaths(t *testing.T) {
	const v0 = "QmPyH1Uvy4d7dLQVT79fSsKHR8ws73cmGSseauM7HUY2uc"
	in := "ipfs://" + v0 + "/sub/Cacophonous%20Blaze%20Morana.png\n" +
		v0 + "/sub/Cacophonous Blaze Morana.png\n" +
		v0 + "//sub//x.png/\n"
	got, err := readTargets(strings.NewReader(in), true)
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v, %v", got, err)
	}
	if got[0].path() != "sub/"+spaced || got[1].path() != "sub/x.png" {
		t.Fatalf("paths %q, %q", got[0].path(), got[1].path())
	}
	for _, bad := range []string{v0 + "/a%zz", v0 + "/../x", v0 + "/a%2Fb"} {
		if _, err := readTargets(strings.NewReader(bad), true); err == nil || strings.Contains(err.Error(), "zz") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
	if _, err := readTargets(strings.NewReader(v0+"/x.png"), false); err == nil || !strings.Contains(err.Error(), "-car") {
		t.Errorf("a path without -car: err = %v", err)
	}
}

func TestCARModeEndToEnd(t *testing.T) {
	f := newCarFixture(t)
	file := dagBlocks(t, f.d, f.file)
	f.answers["/ipfs/"+f.outer.String()+"/sub/"+spaced+"?entity"] = testutil.CARWith(t, f.d, []cid.Cid{f.outer}, append([]cid.Cid{f.outer, f.inner}, file...)...)
	srv := f.serve(t)
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "busy", http.StatusTooManyRequests)
	}))
	defer down.Close()

	stdin := strings.NewReader(f.outer.String() + "/sub/Cacophonous%20Blaze%20Morana.png\n")
	var out, errOut bytes.Buffer
	code := realMain([]string{"-car", "-rate", "1000", "-gateways", srv.URL + "," + down.URL}, stdin, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var rec carRecord
	if err := json.Unmarshal(out.Bytes(), &rec); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if rec.Path != "sub/"+spaced || len(rec.Answers) != 2 || !rec.Answers[0].Complete || rec.Answers[1].Status != 429 {
		t.Fatalf("record: %+v", rec)
	}
	if !strings.Contains(errOut.String(), "file size equals bytes read:        1") || !strings.Contains(errOut.String(), "HTTP 429") {
		t.Fatalf("summary:\n%s", errOut.String())
	}
}

func TestCARPathNameIsEscaped(t *testing.T) {
	const odd = "odd #1?50%.png"
	d := testutil.NewMemDAG()
	dir := testutil.ImportDir(t, d, map[string][]byte{odd: []byte("odd")})
	file := testutil.ImportFile(t, d, []byte("odd"), testutil.KuboDefault)
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.URL.Path != "/ipfs/"+dir.String()+"/"+odd || r.URL.Query().Get("format") != "car" {
			http.NotFound(w, r)
			return
		}
		w.Write(testutil.CARWith(t, d, []cid.Cid{dir}, dir, file))
	}))
	defer srv.Close()
	tg, err := readTargets(strings.NewReader(dir.String()+"/odd%20%231%3F50%25.png"), true)
	if err != nil {
		t.Fatal(err)
	}
	a := testProber(t, srv.URL).fetchCAR(context.Background(), srv.URL, tg[0])
	if !a.PathOK || !a.Complete || a.Terminal != file.String() {
		t.Fatalf("gateway saw %q: %+v", gotPath, a)
	}
}

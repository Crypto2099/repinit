// Package testutil builds small IPFS DAGs and CARs for tests, using the same
// boxo importer Kubo uses, so fixtures have the CIDs real content would have.
package testutil

import (
	"bytes"
	"context"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"

	chunker "github.com/ipfs/boxo/chunker"
	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs/importer/balanced"
	h "github.com/ipfs/boxo/ipld/unixfs/importer/helpers"
	uio "github.com/ipfs/boxo/ipld/unixfs/io"
	"github.com/ipfs/go-cid"
	format "github.com/ipfs/go-ipld-format"
	car "github.com/ipld/go-car/v2"
	"github.com/ipld/go-car/v2/storage"
	mh "github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/carfile"
)

// MemDAG is an in-memory DAGService and carfile.BlockGetter.
type MemDAG struct {
	mu sync.Mutex
	m  map[string]format.Node
}

func NewMemDAG() *MemDAG { return &MemDAG{m: map[string]format.Node{}} }

func (d *MemDAG) Add(_ context.Context, n format.Node) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.m[string(n.Cid().Hash())] = n
	return nil
}

func (d *MemDAG) AddMany(ctx context.Context, ns []format.Node) error {
	for _, n := range ns {
		if err := d.Add(ctx, n); err != nil {
			return err
		}
	}
	return nil
}

func (d *MemDAG) GetNode(_ context.Context, c cid.Cid) (format.Node, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n, ok := d.m[string(c.Hash())]
	if !ok {
		return nil, format.ErrNotFound{Cid: c}
	}
	return n, nil
}

func (d *MemDAG) GetMany(ctx context.Context, cs []cid.Cid) <-chan *format.NodeOption {
	ch := make(chan *format.NodeOption, len(cs))
	for _, c := range cs {
		n, err := d.GetNode(ctx, c)
		ch <- &format.NodeOption{Node: n, Err: err}
	}
	close(ch)
	return ch
}

func (d *MemDAG) Remove(_ context.Context, c cid.Cid) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.m, string(c.Hash()))
	return nil
}

func (d *MemDAG) RemoveMany(ctx context.Context, cs []cid.Cid) error {
	for _, c := range cs {
		d.Remove(ctx, c)
	}
	return nil
}

// Get returns raw block bytes, satisfying carfile.BlockGetter.
func (d *MemDAG) Get(c cid.Cid) ([]byte, error) {
	n, err := d.GetNode(context.Background(), c)
	if err != nil {
		return nil, carfile.ErrMissingBlock
	}
	return n.RawData(), nil
}

// The DAGService interface needs Get with a context; MemDAG's Get is the
// BlockGetter one, so DAGService wraps it.
type dagService struct{ *MemDAG }

func (s dagService) Get(ctx context.Context, c cid.Cid) (format.Node, error) {
	return s.MemDAG.GetNode(ctx, c)
}

// DAGService returns d as a format.DAGService.
func (d *MemDAG) DAGService() format.DAGService { return dagService{d} }

// Blocks returns the number of blocks held.
func (d *MemDAG) Blocks() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.m)
}

// Params selects how a file is imported.
type Params struct {
	CIDv1     bool
	RawLeaves bool
	ChunkSize int64
	MaxLinks  int
}

// KuboDefault is what `ipfs add` does with no options.
var KuboDefault = Params{ChunkSize: 256 << 10, MaxLinks: 174}

// KuboCIDv1 is what `ipfs add --cid-version=1` does.
var KuboCIDv1 = Params{CIDv1: true, RawLeaves: true, ChunkSize: 256 << 10, MaxLinks: 174}

// ImportFile adds data to d as a UnixFS file and returns its root CID.
func ImportFile(t testing.TB, d *MemDAG, data []byte, p Params) cid.Cid {
	t.Helper()
	pref := merkledag.V0CidPrefix()
	if p.CIDv1 {
		pref = merkledag.V1CidPrefix()
		pref.MhType = mh.SHA2_256
	}
	dbp := h.DagBuilderParams{
		Dagserv:    d.DAGService(),
		Maxlinks:   p.MaxLinks,
		RawLeaves:  p.RawLeaves,
		CidBuilder: pref,
	}
	db, err := dbp.New(chunker.NewSizeSplitter(bytes.NewReader(data), p.ChunkSize))
	if err != nil {
		t.Fatal(err)
	}
	n, err := balanced.Layout(db)
	if err != nil {
		t.Fatal(err)
	}
	return n.Cid()
}

// ImportDir adds a directory of the given files (name to content) and returns
// its root CID.
func ImportDir(t testing.TB, d *MemDAG, files map[string][]byte) cid.Cid {
	t.Helper()
	dir, err := uio.NewDirectory(d.DAGService())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, data := range files {
		c := ImportFile(t, d, data, KuboDefault)
		n, err := d.GetNode(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		if err := dir.AddChild(ctx, name, n); err != nil {
			t.Fatal(err)
		}
	}
	n, err := dir.GetNode()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Add(ctx, n); err != nil {
		t.Fatal(err)
	}
	return n.Cid()
}

// ImportShardedDir adds a HAMT-sharded directory of the given files with a
// fan-out of fanout (a power of two from 8 to 1024; Kubo uses 256), and
// returns its root CID. A small fan-out puts entries in sub-shards with few
// files, so a lookup has to pass through more than one shard block.
func ImportShardedDir(t testing.TB, d *MemDAG, files map[string][]byte, fanout int) cid.Cid {
	t.Helper()
	dir, err := uio.NewHAMTDirectory(d.DAGService(), 0, uio.WithMaxHAMTFanout(fanout))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, data := range files {
		c := ImportFile(t, d, data, KuboDefault)
		n, err := d.GetNode(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		if err := dir.AddChild(ctx, name, n); err != nil {
			t.Fatal(err)
		}
	}
	n, err := dir.GetNode()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Add(ctx, n); err != nil {
		t.Fatal(err)
	}
	return n.Cid()
}

// CARWith returns the bytes of a CARv1 whose header names roots and whose
// blocks are the given blocks of d, in that order and with repeats kept
// out. It builds what a gateway sends for a path request, where the blocks
// are a chosen set and not one whole DAG.
func CARWith(t testing.TB, d *MemDAG, roots []cid.Cid, blocks ...cid.Cid) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := storage.NewWritable(&b, roots, car.WriteAsCarV1(true))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range blocks {
		data, err := d.Get(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Put(context.Background(), c.KeyString(), data); err != nil {
			t.Fatal(err)
		}
	}
	return b.Bytes()
}

// RandomBytes returns n deterministic pseudo-random bytes.
func RandomBytes(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

// CAR returns the bytes of a CARv1 holding the DAG under root.
func CAR(t testing.TB, d *MemDAG, root cid.Cid) []byte {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fixture.car")
	if _, err := carfile.WriteCAR(p, root, d); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

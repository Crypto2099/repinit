package carfile

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"sync/atomic"

	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs"
	"github.com/ipfs/boxo/ipld/unixfs/hamt"
	"github.com/ipfs/go-cid"
	format "github.com/ipfs/go-ipld-format"
)

// Kinds Describe gives for UnixFS content.
const (
	KindFile       = "file"
	KindDir        = "directory"
	KindShardedDir = "directory, sharded"
)

// Describe reads what a verified root block says about the content under
// it: its kind, the file's size in bytes when it is a file, the size of the
// whole DAG as the block's links declare it, and the number of links. The
// sizes are the block's own claims; only fetching the rest proves them. A
// sum past the largest uint64 is that largest value.
func Describe(c cid.Cid, data []byte) (kind string, size, dagBytes uint64, links int) {
	switch c.Type() {
	case cid.Raw:
		return KindFile, uint64(len(data)), uint64(len(data)), 0
	case cid.DagProtobuf:
	default:
		return fmt.Sprintf("codec 0x%x", c.Type()), 0, uint64(len(data)), 0
	}
	pn, err := merkledag.DecodeProtobuf(data)
	if err != nil {
		return "dag-pb, unreadable", 0, uint64(len(data)), 0
	}
	dagBytes = uint64(len(data))
	for _, l := range pn.Links() {
		// A hostile block can declare sizes that overflow the sum; it
		// stops at the largest value instead of wrapping round to small.
		if l.Size > math.MaxUint64-dagBytes {
			dagBytes = math.MaxUint64
			break
		}
		dagBytes += l.Size
	}
	links = len(pn.Links())
	fsn, err := unixfs.FSNodeFromBytes(pn.Data())
	if err != nil {
		return "dag-pb, not UnixFS", 0, dagBytes, links
	}
	switch fsn.Type() {
	case unixfs.TFile, unixfs.TRaw:
		return KindFile, fsn.FileSize(), dagBytes, links
	case unixfs.TDirectory:
		return KindDir, 0, dagBytes, links
	case unixfs.THAMTShard:
		return KindShardedDir, 0, dagBytes, links
	case unixfs.TSymlink:
		return "symlink", 0, dagBytes, links
	default:
		return "UnixFS " + fsn.Type().String(), 0, dagBytes, links
	}
}

// ErrNoEntry means a folder has no entry by the name looked up.
var ErrNoEntry = errors.New("the folder has no entry by that name")

// Step is one folder passed on the way down a path.
type Step struct {
	CID  cid.Cid
	Kind string
	// Shards is how many blocks of a sharded folder the lookup read, its
	// root included.
	Shards int
}

// Lookup finds name in the folder at dir, reading blocks from src: the
// folder's block, and for a sharded folder only the shard blocks the name
// hashes to. name is matched exactly, as the folder stores it.
func Lookup(ctx context.Context, src BlockGetter, dir cid.Cid, name string) (Step, cid.Cid, error) {
	st := Step{CID: dir}
	data, err := src.Get(dir)
	if err != nil {
		return st, cid.Undef, fmt.Errorf("folder block %s is missing: %w", dir, err)
	}
	st.Kind, _, _, _ = Describe(dir, data)
	switch st.Kind {
	case KindDir:
		pn, err := merkledag.DecodeProtobuf(data)
		if err != nil {
			return st, cid.Undef, err
		}
		l, err := pn.GetNodeLink(name)
		if err != nil {
			return st, cid.Undef, ErrNoEntry
		}
		return st, l.Cid, nil
	case KindShardedDir:
		cs := &countingGetter{src: src}
		sh, err := hamt.NewHamtFromDag(DAG(cs), Node(dir, data))
		if err != nil {
			return st, cid.Undef, err
		}
		l, err := sh.Find(ctx, name)
		st.Shards = 1 + int(cs.n.Load())
		if errors.Is(err, os.ErrNotExist) {
			return st, cid.Undef, ErrNoEntry
		}
		if err != nil {
			return st, cid.Undef, fmt.Errorf("a shard block is missing: %w", err)
		}
		return st, l.Cid, nil
	default:
		return st, cid.Undef, fmt.Errorf("%s is a %s, not a folder", dir, st.Kind)
	}
}

// countingGetter counts the blocks read through it. boxo may read a sharded
// folder's shards in parallel.
type countingGetter struct {
	src BlockGetter
	n   atomic.Int64
}

func (c *countingGetter) Get(id cid.Cid) ([]byte, error) {
	data, err := c.src.Get(id)
	if err == nil {
		c.n.Add(1)
	}
	return data, err
}

// DAG is a read-only DAGService over a BlockGetter, which is all boxo's
// HAMT code needs to look a name up or list a sharded folder.
func DAG(src BlockGetter) format.DAGService { return blockDAG{src} }

type blockDAG struct{ src BlockGetter }

func (b blockDAG) Get(_ context.Context, c cid.Cid) (format.Node, error) {
	data, err := b.src.Get(c)
	if err != nil {
		return nil, err
	}
	return Node(c, data), nil
}

func (b blockDAG) GetMany(ctx context.Context, cs []cid.Cid) <-chan *format.NodeOption {
	out := make(chan *format.NodeOption, len(cs))
	for _, c := range cs {
		n, err := b.Get(ctx, c)
		out <- &format.NodeOption{Node: n, Err: err}
	}
	close(out)
	return out
}

var errReadOnly = errors.New("read-only")

func (blockDAG) Add(context.Context, format.Node) error       { return errReadOnly }
func (blockDAG) AddMany(context.Context, []format.Node) error { return errReadOnly }
func (blockDAG) Remove(context.Context, cid.Cid) error        { return errReadOnly }
func (blockDAG) RemoveMany(context.Context, []cid.Cid) error  { return errReadOnly }

// Node turns a verified block into a node. A dag-pb block that does not
// decode becomes an empty node, which the HAMT code then refuses.
func Node(c cid.Cid, data []byte) format.Node {
	if c.Type() == cid.Raw {
		n, err := merkledag.NewRawNodeWPrefix(data, c.Prefix())
		if err == nil {
			return n
		}
	}
	pn, err := merkledag.DecodeProtobuf(data)
	if err != nil {
		return new(merkledag.ProtoNode)
	}
	_ = pn.SetCidBuilder(c.Prefix())
	return pn
}

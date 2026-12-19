// Package rebuild recreates a file's original IPFS DAG from its bytes.
//
// Blockfrost's gateway returns a pinned file's bytes but not its blocks.
// Re-chunking the bytes with the same settings `ipfs add` used produces the
// same blocks and the same root CID, because boxo is the library Kubo itself
// uses to add files. The settings are not recorded anywhere, so this tries
// the combinations Kubo has offered, most likely first, and accepts a result
// only when its root CID equals the original exactly. A directory cannot be
// rebuilt this way: its bytes are not what the gateway returns.
package rebuild

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	chunker "github.com/ipfs/boxo/chunker"
	"github.com/ipfs/boxo/ipld/unixfs/importer/balanced"
	h "github.com/ipfs/boxo/ipld/unixfs/importer/helpers"
	"github.com/ipfs/boxo/ipld/unixfs/importer/trickle"
	"github.com/ipfs/go-cid"
	format "github.com/ipfs/go-ipld-format"

	"github.com/crypto2099/repinit/internal/carfile"
)

// Profile is one set of `ipfs add` settings.
type Profile struct {
	Name      string
	RawLeaves bool
	ChunkSize int64
	MaxLinks  int
	Trickle   bool
}

const (
	kib = 1 << 10
	mib = 1 << 20
)

// Profiles lists the settings worth trying for target, most likely first.
// The CID version and hash function come from target itself, so only the
// chunking and layout are guessed.
func Profiles(target cid.Cid) []Profile {
	if target.Version() == 0 {
		return []Profile{
			{Name: "ipfs add defaults (CIDv0, 256 KiB chunks)", ChunkSize: 256 * kib, MaxLinks: 174},
			{Name: "CIDv0 with raw leaves", RawLeaves: true, ChunkSize: 256 * kib, MaxLinks: 174},
			{Name: "CIDv0, trickle layout", ChunkSize: 256 * kib, MaxLinks: 174, Trickle: true},
			{Name: "CIDv0, 1 MiB chunks", ChunkSize: 1 * mib, MaxLinks: 174},
			{Name: "CIDv0, 1 MiB chunks, 1024 links", ChunkSize: 1 * mib, MaxLinks: 1024},
			{Name: "CIDv0, raw leaves, trickle layout", RawLeaves: true, ChunkSize: 256 * kib, MaxLinks: 174, Trickle: true},
			{Name: "CIDv0, raw leaves, 1 MiB chunks", RawLeaves: true, ChunkSize: 1 * mib, MaxLinks: 174},
		}
	}
	return []Profile{
		{Name: "ipfs add --cid-version=1 (raw leaves, 256 KiB chunks)", RawLeaves: true, ChunkSize: 256 * kib, MaxLinks: 174},
		{Name: "unixfs-v1-2025 (raw leaves, 1 MiB chunks, 1024 links)", RawLeaves: true, ChunkSize: 1 * mib, MaxLinks: 1024},
		{Name: "CIDv1 without raw leaves", ChunkSize: 256 * kib, MaxLinks: 174},
		{Name: "CIDv1, raw leaves, 1 MiB chunks", RawLeaves: true, ChunkSize: 1 * mib, MaxLinks: 174},
		{Name: "CIDv1, raw leaves, trickle layout", RawLeaves: true, ChunkSize: 256 * kib, MaxLinks: 174, Trickle: true},
		{Name: "CIDv1, 1 MiB chunks, 1024 links, no raw leaves", ChunkSize: 1 * mib, MaxLinks: 1024},
		{Name: "CIDv1 without raw leaves, trickle layout", ChunkSize: 256 * kib, MaxLinks: 174, Trickle: true},
	}
}

// ErrNoMatch means no profile reproduced the target CID.
var ErrNoMatch = errors.New("no known `ipfs add` settings reproduce this CID from the downloaded file")

// Rebuild re-chunks the file at path until a profile reproduces target, and
// returns a spool in tmpDir holding the rebuilt blocks. The caller closes it.
func Rebuild(ctx context.Context, path string, target cid.Cid, tmpDir string) (*carfile.Store, string, error) {
	switch target.Type() {
	case cid.Raw:
		return rebuildRaw(path, target, tmpDir)
	case cid.DagProtobuf:
	default:
		return nil, "", fmt.Errorf("%w (codec 0x%x is not a UnixFS file)", ErrNoMatch, target.Type())
	}
	for _, p := range Profiles(target) {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		s, ok, err := try(ctx, path, target, p, tmpDir)
		if err != nil {
			return nil, "", err
		}
		if ok {
			return s, p.Name, nil
		}
	}
	return nil, "", ErrNoMatch
}

// rebuildRaw handles a raw CID, which is a whole file stored as one block.
func rebuildRaw(path string, target cid.Cid, tmpDir string) (*carfile.Store, string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, "", err
	}
	if fi.Size() > carfile.MaxBlockSize {
		return nil, "", fmt.Errorf("%w (a raw CID holds one block, and this file is %d bytes)", ErrNoMatch, fi.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	if carfile.VerifyBlock(target, data) != nil {
		return nil, "", ErrNoMatch
	}
	s, err := carfile.NewSpool(tmpDir)
	if err != nil {
		return nil, "", err
	}
	if err := s.Put(target, data); err != nil {
		s.Close()
		return nil, "", err
	}
	return s, "single raw block", nil
}

func try(ctx context.Context, path string, target cid.Cid, p Profile, tmpDir string) (*carfile.Store, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	s, err := carfile.NewSpool(tmpDir)
	if err != nil {
		return nil, false, err
	}
	pref := target.Prefix()
	builder := cid.Prefix{Version: pref.Version, Codec: cid.DagProtobuf, MhType: pref.MhType, MhLength: pref.MhLength}
	dbp := h.DagBuilderParams{
		Dagserv:    &spoolDAG{s: s},
		Maxlinks:   p.MaxLinks,
		RawLeaves:  p.RawLeaves,
		CidBuilder: builder,
	}
	db, err := dbp.New(chunker.NewSizeSplitter(&ctxReader{ctx: ctx, r: bufio.NewReaderSize(f, 1<<20)}, p.ChunkSize))
	if err != nil {
		s.Close()
		return nil, false, err
	}
	var root format.Node
	if p.Trickle {
		root, err = trickle.Layout(db)
	} else {
		root, err = balanced.Layout(db)
	}
	if err != nil {
		s.Close()
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		// Settings this file cannot be built with are a non-match, not a
		// failure of the whole rebuild.
		return nil, false, nil
	}
	if !root.Cid().Equals(target) {
		s.Close()
		return nil, false, nil
	}
	return s, true, nil
}

// Root re-chunks the bytes r gives with p, building CIDs as builder says
// (the CID version and hash function), and returns the root CID and the
// distinct blocks' count and total size. It keeps no block, so it can tell
// what CID a stream of any size would get with p without storing it.
func Root(ctx context.Context, r io.Reader, builder cid.Builder, p Profile) (cid.Cid, carfile.Stats, error) {
	d := &countDAG{seen: map[string]bool{}}
	dbp := h.DagBuilderParams{
		Dagserv:    d,
		Maxlinks:   p.MaxLinks,
		RawLeaves:  p.RawLeaves,
		CidBuilder: builder,
	}
	db, err := dbp.New(chunker.NewSizeSplitter(&ctxReader{ctx: ctx, r: bufio.NewReaderSize(r, 1<<20)}, p.ChunkSize))
	if err != nil {
		return cid.Undef, carfile.Stats{}, err
	}
	var root format.Node
	if p.Trickle {
		root, err = trickle.Layout(db)
	} else {
		root, err = balanced.Layout(db)
	}
	if err != nil {
		if ctx.Err() != nil {
			return cid.Undef, carfile.Stats{}, ctx.Err()
		}
		return cid.Undef, carfile.Stats{}, err
	}
	return root.Cid(), d.st, nil
}

// countDAG is the write side of a DAGService that keeps no node, only the
// count and total size of the distinct ones added.
type countDAG struct {
	seen map[string]bool
	st   carfile.Stats
}

func (d *countDAG) Add(_ context.Context, n format.Node) error {
	if k := n.Cid().KeyString(); !d.seen[k] {
		d.seen[k] = true
		d.st.Blocks++
		d.st.Bytes += int64(len(n.RawData()))
	}
	return nil
}

func (d *countDAG) AddMany(ctx context.Context, ns []format.Node) error {
	for _, n := range ns {
		d.Add(ctx, n)
	}
	return nil
}

func (d *countDAG) Get(_ context.Context, c cid.Cid) (format.Node, error) {
	return nil, format.ErrNotFound{Cid: c}
}

func (d *countDAG) GetMany(_ context.Context, cs []cid.Cid) <-chan *format.NodeOption {
	ch := make(chan *format.NodeOption, len(cs))
	for _, c := range cs {
		ch <- &format.NodeOption{Err: format.ErrNotFound{Cid: c}}
	}
	close(ch)
	return ch
}

func (d *countDAG) Remove(context.Context, cid.Cid) error       { return nil }
func (d *countDAG) RemoveMany(context.Context, []cid.Cid) error { return nil }

// spoolDAG is the write side of a DAGService over a spool. The importer only
// adds nodes; it never reads them back.
type spoolDAG struct{ s *carfile.Store }

func (d *spoolDAG) Add(_ context.Context, n format.Node) error {
	return d.s.Put(n.Cid(), n.RawData())
}

func (d *spoolDAG) AddMany(ctx context.Context, ns []format.Node) error {
	for _, n := range ns {
		if err := d.Add(ctx, n); err != nil {
			return err
		}
	}
	return nil
}

func (d *spoolDAG) Get(_ context.Context, c cid.Cid) (format.Node, error) {
	return nil, format.ErrNotFound{Cid: c}
}

func (d *spoolDAG) GetMany(_ context.Context, cs []cid.Cid) <-chan *format.NodeOption {
	ch := make(chan *format.NodeOption, len(cs))
	for _, c := range cs {
		ch <- &format.NodeOption{Err: format.ErrNotFound{Cid: c}}
	}
	close(ch)
	return ch
}

func (d *spoolDAG) Remove(context.Context, cid.Cid) error       { return nil }
func (d *spoolDAG) RemoveMany(context.Context, []cid.Cid) error { return nil }

// ctxReader stops a long re-chunk when the context is cancelled.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

package carfile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs"
	"github.com/ipfs/go-cid"
)

var (
	// ErrNotFile means the DAG under a CID is not one UnixFS file: it is a
	// directory, a symlink or a HAMT shard, or its codec is not UnixFS.
	ErrNotFile = errors.New("not a UnixFS file")
	// ErrBadFile means a UnixFS file's nodes disagree about its size, it
	// declares more bytes than a file can hold, or reading it would take
	// far more work than the bytes it holds justify.
	ErrBadFile = errors.New("UnixFS file is malformed")
)

const (
	// fileCacheSize is how many decoded blocks a FileReader keeps, so a
	// block linked several times in a row (a run of identical chunks) is
	// fetched and hashed once.
	fileCacheSize = 4
	// The work a FileReader may do is the bytes it hashes plus linkCost
	// for each link it visits, and may not exceed workFactor times the
	// bytes it has returned plus workAllowance. That allows the output of
	// any importer whose chunks are about 40 bytes or more, at any size;
	// with 256 KiB chunks reading costs about one unit per byte. A file
	// cut into smaller chunks than that is refused once it is large: from
	// about 50 MB at 32-byte chunks, and about 8 MB at 16. A DAG built so
	// that reading it is slow (many links to empty nodes, or small chunks
	// padded inside large blocks) runs out of allowance the same way and
	// fails with ErrBadFile.
	linkCost      = 64
	workFactor    = 4
	workAllowance = 32 << 20
)

// FileReader streams the bytes of the UnixFS file under a root CID, reading
// blocks from a BlockGetter as it goes.
//
// Every block is checked against its CID when it is first read, whatever
// src is, and every node's declared size is checked against its own data
// and its children's sizes, so the bytes returned are the file the root CID
// names. A child that declares no bytes is checked once and not descended
// into, since nothing under it can add bytes. A block missing from src
// stops the read with ErrMissingBlock partway through; a caller that must
// not start on an incomplete file walks the DAG first.
//
// Memory holds the data of the current block, a cache of up to 4
// (fileCacheSize) decoded blocks of at most MaxBlockSize each, about 20 MB
// at worst once their links are decoded, the links of one node per level
// of the tree being read, and the CIDs of empty nodes already checked. The
// work is bounded by the bytes returned, as described at linkCost.
type FileReader struct {
	ctx   context.Context
	src   BlockGetter
	size  int64
	read  int64
	work  int64
	buf   []byte
	stack []*fileNode
	cache []cachedBlock
	empty map[string]bool
	err   error
}

// fileNode is an inner node whose children are still being read.
type fileNode struct {
	links []cid.Cid
	sizes []uint64
	next  int
}

type cachedBlock struct {
	key string
	b   fileBlock
}

// NewFileReader reads the root block and returns a reader for the file it
// starts. A root that is not a UnixFS file is refused with ErrNotFile.
func NewFileReader(root cid.Cid, src BlockGetter) (*FileReader, error) {
	return NewFileReaderContext(context.Background(), root, src)
}

// NewFileReaderContext is NewFileReader with a context that Read checks
// before each block, so a long read can be cancelled.
func NewFileReaderContext(ctx context.Context, root cid.Cid, src BlockGetter) (*FileReader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r := &FileReader{ctx: ctx, src: src, empty: map[string]bool{}}
	b, err := r.block(root)
	if err != nil {
		return nil, err
	}
	if b.size > math.MaxInt64 {
		return nil, fmt.Errorf("%s: %w: it declares %d bytes", root, ErrBadFile, b.size)
	}
	r.size = int64(b.size)
	r.buf = b.data
	if len(b.links) > 0 {
		r.stack = append(r.stack, &fileNode{links: b.links, sizes: b.sizes})
	}
	return r, nil
}

// Size is the file's length in bytes, as the root declares it. Read fails
// rather than return a different number of bytes.
func (r *FileReader) Size() int64 { return r.size }

func (r *FileReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.buf) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		r.err = r.advance()
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	r.read += int64(n)
	return n, nil
}

// advance loads the data of the next block in file order: a node's own
// data comes before its children's, and children are read in link order.
func (r *FileReader) advance() error {
	for len(r.stack) > 0 {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if r.work > workFactor*r.read+workAllowance {
			return fmt.Errorf("%w: reading it takes far more work than the %d bytes it has given", ErrBadFile, r.read)
		}
		top := r.stack[len(r.stack)-1]
		if top.next == len(top.links) {
			r.stack = r.stack[:len(r.stack)-1]
			continue
		}
		i := top.next
		top.next++
		c, want := top.links[i], top.sizes[i]
		r.work += linkCost
		if want == 0 && r.empty[c.KeyString()] {
			continue
		}
		b, err := r.block(c)
		if err != nil {
			return err
		}
		if b.size != want {
			return fmt.Errorf("%s: %w: it holds %d bytes, its parent says %d", c, ErrBadFile, b.size, want)
		}
		if want == 0 {
			r.empty[c.KeyString()] = true
			continue
		}
		if len(b.links) > 0 {
			r.stack = append(r.stack, &fileNode{links: b.links, sizes: b.sizes})
		}
		if len(b.data) > 0 {
			r.buf = b.data
			return nil
		}
	}
	if r.read != r.size {
		return fmt.Errorf("%w: read %d bytes, the root says %d", ErrBadFile, r.read, r.size)
	}
	return io.EOF
}

// block returns c decoded, from the cache or else read and verified.
func (r *FileReader) block(c cid.Cid) (fileBlock, error) {
	key := c.KeyString()
	for i, e := range r.cache {
		if e.key == key {
			copy(r.cache[1:i+1], r.cache[:i])
			r.cache[0] = e
			return e.b, nil
		}
	}
	b, n, err := readFileBlock(c, r.src)
	r.work += int64(n)
	if err != nil {
		return fileBlock{}, err
	}
	if len(r.cache) < fileCacheSize {
		r.cache = append(r.cache, cachedBlock{})
	}
	copy(r.cache[1:], r.cache[:len(r.cache)-1])
	r.cache[0] = cachedBlock{key: key, b: b}
	return b, nil
}

// fileBlock is one block of a UnixFS file: the data it holds itself, the
// children that follow that data, the size of each child's content, and
// the size of all of it.
type fileBlock struct {
	data  []byte
	links []cid.Cid
	sizes []uint64
	size  uint64
}

// readFileBlock reads c from src, verifies it, and decodes it as part of a
// UnixFS file. It also returns the block's length, which was hashed. A raw
// block is file data as it stands. A dag-pb block must be a UnixFS file or
// raw node whose declared size is its own data plus its children's.
func readFileBlock(c cid.Cid, src BlockGetter) (fileBlock, int, error) {
	var data []byte
	var err error
	if isIdentity(c) {
		data, err = identityData(c)
	} else {
		data, err = src.Get(c)
		if err == nil {
			err = VerifyBlock(c, data)
		}
	}
	if err != nil {
		return fileBlock{}, len(data), err
	}
	n := len(data)
	switch c.Type() {
	case cid.Raw:
		return fileBlock{data: data, size: uint64(len(data))}, n, nil
	case cid.DagProtobuf:
	default:
		return fileBlock{}, n, fmt.Errorf("%s: codec 0x%x: %w", c, c.Type(), ErrNotFile)
	}
	pn, err := merkledag.DecodeProtobuf(data)
	if err != nil {
		return fileBlock{}, n, fmt.Errorf("%s: decoding dag-pb: %w", c, err)
	}
	fsn, err := unixfs.FSNodeFromBytes(pn.Data())
	if err != nil {
		return fileBlock{}, n, fmt.Errorf("%s: no UnixFS data (%v): %w", c, err, ErrNotFile)
	}
	switch fsn.Type() {
	case unixfs.TFile, unixfs.TRaw:
	default:
		return fileBlock{}, n, fmt.Errorf("%s: UnixFS %s: %w", c, fsn.Type(), ErrNotFile)
	}
	sizes := fsn.BlockSizes()
	if len(sizes) != len(pn.Links()) {
		return fileBlock{}, n, fmt.Errorf("%s: %w: %d links but %d block sizes", c, ErrBadFile, len(pn.Links()), len(sizes))
	}
	total := uint64(len(fsn.Data()))
	for _, s := range sizes {
		if s > math.MaxUint64-total {
			return fileBlock{}, n, fmt.Errorf("%s: %w: block sizes overflow", c, ErrBadFile)
		}
		total += s
	}
	if fsn.FileSize() != total {
		return fileBlock{}, n, fmt.Errorf("%s: %w: it declares %d bytes but holds %d", c, ErrBadFile, fsn.FileSize(), total)
	}
	links := make([]cid.Cid, len(pn.Links()))
	for i, l := range pn.Links() {
		links[i] = l.Cid
	}
	return fileBlock{data: fsn.Data(), links: links, sizes: sizes, size: total}, n, nil
}

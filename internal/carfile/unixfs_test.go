package carfile_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs"
	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"
	mh "github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/testutil"
)

func TestFileReaderReturnsTheFile(t *testing.T) {
	cases := map[string]struct {
		p    testutil.Params
		data []byte
	}{
		"cidv0, one block":          {testutil.KuboDefault, testutil.RandomBytes(10, 1000)},
		"cidv0, several blocks":     {testutil.KuboDefault, testutil.RandomBytes(11, 900_000)},
		"cidv1, one raw block":      {testutil.KuboCIDv1, testutil.RandomBytes(12, 1000)},
		"cidv1, raw leaves":         {testutil.KuboCIDv1, testutil.RandomBytes(13, 900_000)},
		"unixfs-v1-2025":            {testutil.Params{CIDv1: true, RawLeaves: true, ChunkSize: 1 << 20, MaxLinks: 1024}, testutil.RandomBytes(14, 2_500_000)},
		"empty":                     {testutil.KuboDefault, nil},
		"three layers of links":     {testutil.Params{ChunkSize: 1024, MaxLinks: 4}, testutil.RandomBytes(15, 40_000)},
		"same leaf repeated":        {testutil.KuboDefault, make([]byte, 700_000)},
		"same raw leaf repeated":    {testutil.KuboCIDv1, make([]byte, 700_000)},
		"chunk boundary, two exact": {testutil.KuboDefault, testutil.RandomBytes(16, 2*256<<10)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := testutil.NewMemDAG()
			root := testutil.ImportFile(t, d, tc.data, tc.p)

			// Read from a CAR on disk, as callers do with a backup.
			path := filepath.Join(t.TempDir(), "file.car")
			if err := os.WriteFile(path, testutil.CAR(t, d, root), 0o644); err != nil {
				t.Fatal(err)
			}
			s, _, err := carfile.IndexCAR(path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()

			r, err := carfile.NewFileReader(root, s)
			if err != nil {
				t.Fatal(err)
			}
			if r.Size() != int64(len(tc.data)) {
				t.Fatalf("Size = %d, want %d", r.Size(), len(tc.data))
			}
			if err := iotest.TestReader(r, tc.data); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFileReaderStreamsInSmallReads(t *testing.T) {
	d := testutil.NewMemDAG()
	data := testutil.RandomBytes(20, 600_000)
	root := testutil.ImportFile(t, d, data, testutil.KuboDefault)
	r, err := carfile.NewFileReader(root, d)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(iotest.OneByteReader(r))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("bytes differ")
	}
}

func TestFileReaderRefusesADirectory(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportDir(t, d, map[string][]byte{"a.txt": []byte("a"), "b.txt": []byte("b")})
	if _, err := carfile.NewFileReader(root, d); !errors.Is(err, carfile.ErrNotFile) {
		t.Fatalf("err = %v, want ErrNotFile", err)
	}
}

func TestFileReaderRefusesOtherCodecs(t *testing.T) {
	// A dag-cbor block: the map {"a": 1}.
	block := []byte{0xa1, 0x61, 0x61, 0x01}
	c, err := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}.Sum(block)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := carfile.NewFileReader(c, blocks{c.KeyString(): block}); !errors.Is(err, carfile.ErrNotFile) {
		t.Fatalf("err = %v, want ErrNotFile", err)
	}
}

func TestFileReaderRefusesAFileThatLinksToADirectory(t *testing.T) {
	d := testutil.NewMemDAG()
	dir := testutil.ImportDir(t, d, map[string][]byte{"a.txt": []byte("a")})
	dirBlock := mustGet(t, d, dir)
	fsn := unixfs.NewFSNode(unixfs.TFile)
	fsn.AddBlockSize(uint64(len(dirBlock)))
	root := fileNode(t, d, fsn, dir)
	r, err := carfile.NewFileReader(root, d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); !errors.Is(err, carfile.ErrNotFile) {
		t.Fatalf("err = %v, want ErrNotFile", err)
	}
}

func TestFileReaderRefusesWrongSizes(t *testing.T) {
	d := testutil.NewMemDAG()
	leaf := merkledag.NewRawNode([]byte("abc"))
	if err := d.Add(t.Context(), leaf); err != nil {
		t.Fatal(err)
	}

	// The root says its child holds 5 bytes; the child holds 3.
	fsn := unixfs.NewFSNode(unixfs.TFile)
	fsn.AddBlockSize(5)
	root := fileNode(t, d, fsn, leaf.Cid())
	r, err := carfile.NewFileReader(root, d)
	if err != nil {
		t.Fatal(err)
	}
	if r.Size() != 5 {
		t.Fatalf("Size = %d", r.Size())
	}
	if _, err := io.ReadAll(r); !errors.Is(err, carfile.ErrBadFile) {
		t.Fatalf("err = %v, want ErrBadFile", err)
	}

	// Two links but one block size.
	fsn = unixfs.NewFSNode(unixfs.TFile)
	fsn.AddBlockSize(3)
	root = fileNode(t, d, fsn, leaf.Cid(), leaf.Cid())
	if _, err := carfile.NewFileReader(root, d); !errors.Is(err, carfile.ErrBadFile) {
		t.Fatalf("err = %v, want ErrBadFile", err)
	}
}

func TestFileReaderStopsAtAMissingBlock(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(21, 900_000), testutil.KuboDefault)
	links, err := carfile.Links(root, mustGet(t, d, root))
	if err != nil || len(links) < 3 {
		t.Fatalf("links: %v %v", links, err)
	}
	d.Remove(t.Context(), links[2])
	r, err := carfile.NewFileReader(root, d)
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, r)
	if !errors.Is(err, carfile.ErrMissingBlock) {
		t.Fatalf("err = %v, want ErrMissingBlock", err)
	}
	if n != 2*256<<10 {
		t.Fatalf("read %d bytes before the missing block, want %d", n, 2*256<<10)
	}
}

func TestFileReaderVerifiesBlocksItself(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(22, 600_000), testutil.KuboDefault)
	links, err := carfile.Links(root, mustGet(t, d, root))
	if err != nil {
		t.Fatal(err)
	}
	// A source that hands back other bytes for one leaf.
	src := tampered{d: d, c: links[1]}
	r, err := carfile.NewFileReader(root, src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, r); !errors.Is(err, carfile.ErrHashMismatch) {
		t.Fatalf("err = %v, want ErrHashMismatch", err)
	}
}

// fileNode stores a dag-pb node holding fsn and linking to children, and
// returns its CID.
func fileNode(t *testing.T, d *testutil.MemDAG, fsn *unixfs.FSNode, children ...cid.Cid) cid.Cid {
	t.Helper()
	b, err := fsn.GetBytes()
	if err != nil {
		t.Fatal(err)
	}
	n := merkledag.NodeWithData(b)
	for i, c := range children {
		if err := n.AddRawLink(string(rune('a'+i)), &ipld.Link{Cid: c}); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Add(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	return n.Cid()
}

// blocks is a BlockGetter over a map from CID key to block.
type blocks map[string][]byte

func (b blocks) Get(c cid.Cid) ([]byte, error) {
	data, ok := b[c.KeyString()]
	if !ok {
		return nil, carfile.ErrMissingBlock
	}
	return data, nil
}

type tampered struct {
	d *testutil.MemDAG
	c cid.Cid
}

func (s tampered) Get(c cid.Cid) ([]byte, error) {
	data, err := s.d.Get(c)
	if err != nil || !c.Equals(s.c) {
		return data, err
	}
	out := bytes.Clone(data)
	out[len(out)-1] ^= 0xff
	return out, nil
}

func TestFileReaderSkipsEmptyChildren(t *testing.T) {
	// Three levels, each node linking 1000 times to the one below with a
	// declared size of 0. Read must not visit the billion paths.
	d := testutil.NewMemDAG()
	leaf := merkledag.NewRawNode(nil)
	if err := d.Add(t.Context(), leaf); err != nil {
		t.Fatal(err)
	}
	c := leaf.Cid()
	for level := 0; level < 3; level++ {
		fsn := unixfs.NewFSNode(unixfs.TFile)
		children := make([]cid.Cid, 1000)
		for i := range children {
			fsn.AddBlockSize(0)
			children[i] = c
		}
		c = fileNode(t, d, fsn, children...)
	}
	r, err := carfile.NewFileReader(c, d)
	if err != nil {
		t.Fatal(err)
	}
	if r.Size() != 0 {
		t.Fatalf("Size = %d", r.Size())
	}
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(r)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading an empty file of empty nodes did not finish")
	}
}

// paddedLeaf stores a dag-pb leaf holding one byte of file data and about
// 1 MiB of an unknown protobuf field, which decoders skip.
func paddedLeaf(t *testing.T, d *testutil.MemDAG, b byte) cid.Cid {
	t.Helper()
	pb := unixfs.FilePBData([]byte{b}, 1)
	pad := bytes.Repeat([]byte{b}, 1<<20)
	pb = append(pb, 15<<3|2) // field 15, length-delimited
	pb = binary.AppendUvarint(pb, uint64(len(pad)))
	pb = append(pb, pad...)
	n := merkledag.NodeWithData(pb)
	if err := d.Add(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	return n.Cid()
}

func TestFileReaderRepeatedPaddedLeafIsQuick(t *testing.T) {
	d := testutil.NewMemDAG()
	leaf := paddedLeaf(t, d, 'x')
	fsn := unixfs.NewFSNode(unixfs.TFile)
	children := make([]cid.Cid, 2000)
	for i := range children {
		fsn.AddBlockSize(1)
		children[i] = leaf
	}
	root := fileNode(t, d, fsn, children...)
	start := time.Now()
	r, err := carfile.NewFileReader(root, d)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, bytes.Repeat([]byte{'x'}, 2000)) {
		t.Fatalf("read %d bytes", len(got))
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("took %s", took)
	}
}

func TestFileReaderRefusesPaddingThatOutrunsTheCache(t *testing.T) {
	// One leaf more than the reader caches, in turn, so every link misses
	// the cache: each costs 1 MiB of hashing for one byte, and the read
	// must give up early.
	d := testutil.NewMemDAG()
	var leaves []cid.Cid
	for b := byte('a'); b < 'a'+carfile.FileCacheSize+1; b++ {
		leaves = append(leaves, paddedLeaf(t, d, b))
	}
	fsn := unixfs.NewFSNode(unixfs.TFile)
	children := make([]cid.Cid, 2000)
	for i := range children {
		fsn.AddBlockSize(1)
		children[i] = leaves[i%len(leaves)]
	}
	root := fileNode(t, d, fsn, children...)
	start := time.Now()
	r, err := carfile.NewFileReader(root, d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); !errors.Is(err, carfile.ErrBadFile) {
		t.Fatalf("err = %v, want ErrBadFile", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %s to give up", took)
	}
}

func TestFileReaderReadsIdentityCIDs(t *testing.T) {
	ident := func(data []byte) cid.Cid {
		c, err := cid.Prefix{Version: 1, Codec: cid.Raw, MhType: mh.IDENTITY, MhLength: -1}.Sum(data)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	// The whole file inline in its CID.
	r, err := carfile.NewFileReader(ident([]byte("hello")), blocks{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(r); err != nil || string(got) != "hello" {
		t.Fatalf("read %q, %v", got, err)
	}
	// A file node with an inline leaf after a stored one.
	d := testutil.NewMemDAG()
	stored := merkledag.NewRawNode([]byte("abc"))
	d.Add(t.Context(), stored)
	fsn := unixfs.NewFSNode(unixfs.TFile)
	fsn.AddBlockSize(3)
	fsn.AddBlockSize(2)
	root := fileNode(t, d, fsn, stored.Cid(), ident([]byte("de")))
	r, err = carfile.NewFileReader(root, d)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(r); err != nil || string(got) != "abcde" {
		t.Fatalf("read %q, %v", got, err)
	}
}

func TestFileReaderRefusesALargeBlock(t *testing.T) {
	data := make([]byte, carfile.MaxBlockSize+1)
	c, err := cid.Prefix{Version: 1, Codec: cid.Raw, MhType: mh.SHA2_256, MhLength: -1}.Sum(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := carfile.NewFileReader(c, blocks{c.KeyString(): data}); !errors.Is(err, carfile.ErrBlockTooLarge) {
		t.Fatalf("err = %v, want ErrBlockTooLarge", err)
	}
}

func TestFileReaderRefusesARootThatMiscounts(t *testing.T) {
	d := testutil.NewMemDAG()
	leaf := merkledag.NewRawNode([]byte("abc"))
	d.Add(t.Context(), leaf)
	fsn := unixfs.NewFSNode(unixfs.TFile)
	fsn.AddBlockSize(3)
	fsn.UpdateFilesize(2) // declares 5 bytes, its child sizes sum to 3
	root := fileNode(t, d, fsn, leaf.Cid())
	if _, err := carfile.NewFileReader(root, d); !errors.Is(err, carfile.ErrBadFile) {
		t.Fatalf("err = %v, want ErrBadFile", err)
	}
}

func TestFileReaderCanBeCancelled(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(23, 900_000), testutil.KuboDefault)
	ctx, cancel := context.WithCancel(context.Background())
	r, err := carfile.NewFileReaderContext(ctx, root, d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	cancel()
	n, err := io.Copy(io.Discard, r)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// What was already loaded of the first block is still returned.
	if n+10 != 256<<10 {
		t.Fatalf("read %d bytes after cancelling, want the rest of the first block", n)
	}
	if _, err := carfile.NewFileReaderContext(ctx, root, d); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled context still opened a reader: %v", err)
	}
}

func TestDescribeSaturatesDeclaredSizes(t *testing.T) {
	fsn := unixfs.NewFSNode(unixfs.TFile)
	fsn.AddBlockSize(10)
	data, _ := fsn.GetBytes()
	pn := merkledag.NodeWithData(data)
	leaf := merkledag.NewRawNode([]byte("0123456789"))
	for range 5 {
		if err := pn.AddRawLink("", &ipld.Link{Cid: leaf.Cid(), Size: 1 << 62}); err != nil {
			t.Fatal(err)
		}
	}
	_, _, dagBytes, _ := carfile.Describe(pn.Cid(), pn.RawData())
	if dagBytes != math.MaxUint64 {
		t.Fatalf("dagBytes = %d, want the largest uint64", dagBytes)
	}
}

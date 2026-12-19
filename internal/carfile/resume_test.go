package carfile_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"runtime"
	"testing"

	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/testutil"
)

// twentyLeaves is a file of one root over twenty leaves, and the leaves in
// order.
func twentyLeaves(t *testing.T) (*testutil.MemDAG, cid.Cid, []cid.Cid) {
	t.Helper()
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(7, 20_000), testutil.Params{ChunkSize: 1000, MaxLinks: 174})
	data, err := d.Get(root)
	if err != nil {
		t.Fatal(err)
	}
	links, err := carfile.Links(root, data)
	if err != nil || len(links) != 20 {
		t.Fatalf("%d links, %v", len(links), err)
	}
	return d, root, links
}

func spoolOf(t *testing.T, d *testutil.MemDAG, cs ...cid.Cid) *carfile.Store {
	t.Helper()
	s, err := carfile.NewSpool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, c := range cs {
		data, err := d.Get(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Put(c, data); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestWalkerFindsTheFirstMissingBlockAndContinues(t *testing.T) {
	d, root, leaves := twentyLeaves(t)

	// Nothing held: the root.
	w := carfile.NewWalker(root, spoolOf(t, d))
	if m, done, err := w.FirstMissing(); err != nil || done || !m.Equals(root) {
		t.Fatalf("empty store: %s, %v, %v", m, done, err)
	}

	// The root and the first three leaves: the fourth leaf is next.
	s := spoolOf(t, d, append([]cid.Cid{root}, leaves[:3]...)...)
	w = carfile.NewWalker(root, s)
	if m, done, err := w.FirstMissing(); err != nil || done || !m.Equals(leaves[3]) {
		t.Fatalf("missing leaf: %s, %v, %v", m, done, err)
	}
	reads := w.Reads()
	if reads != 4 {
		t.Fatalf("read %d blocks, want the root and three leaves", reads)
	}
	// Asked again with nothing added: the same answer, nothing read again.
	if m, _, _ := w.FirstMissing(); !m.Equals(leaves[3]) || w.Reads() != reads {
		t.Fatalf("asked again: %s after %d reads, was %d", m, w.Reads(), reads)
	}
	// Add leaves 3 to 9, leave a gap at 10, and add 11: the walk goes on
	// from the fourth leaf and reads each held block once.
	for i, l := range leaves {
		if i >= 3 && i != 10 && i < 12 {
			data, _ := d.Get(l)
			s.Put(l, data)
		}
	}
	if m, done, err := w.FirstMissing(); err != nil || done || !m.Equals(leaves[10]) {
		t.Fatalf("gap: %s, %v, %v", m, done, err)
	}
	if w.Reads() != 4+7 {
		t.Fatalf("read %d blocks, want 11", w.Reads())
	}
	// Fill the rest: complete, and every block was read exactly once.
	for i, l := range leaves {
		if i >= 10 {
			data, _ := d.Get(l)
			s.Put(l, data)
		}
	}
	if m, done, err := w.FirstMissing(); err != nil || !done || m.Defined() {
		t.Fatalf("full: %s, %v, %v", m, done, err)
	}
	if w.Reads() != 21 {
		t.Fatalf("read %d blocks, want 21", w.Reads())
	}
}

func TestWalkerMissingInnerNodeAndIdentityLinks(t *testing.T) {
	d := testutil.NewMemDAG()
	// Two levels: 3 children of 2 leaves each, chunk 1000, 2 links a node.
	root := testutil.ImportFile(t, d, testutil.RandomBytes(8, 6000), testutil.Params{ChunkSize: 1000, MaxLinks: 2})
	rd, _ := d.Get(root)
	inner, err := carfile.Links(root, rd)
	if err != nil || len(inner) != 2 {
		t.Fatalf("%d inner links, %v", len(inner), err)
	}
	w := carfile.NewWalker(root, spoolOf(t, d, root))
	if m, _, err := w.FirstMissing(); err != nil || !m.Equals(inner[0]) {
		t.Fatalf("missing inner node: %s, %v", m, err)
	}

	// An identity leaf is held without being stored.
	ident, err := cid.Prefix{Version: 1, Codec: cid.Raw, MhType: mh.IDENTITY, MhLength: -1}.Sum([]byte("de"))
	if err != nil {
		t.Fatal(err)
	}
	stored := merkledag.NewRawNode([]byte("abc"))
	d.Add(t.Context(), stored)
	fsn := unixfs.NewFSNode(unixfs.TFile)
	fsn.AddBlockSize(3)
	fsn.AddBlockSize(2)
	froot := fileNode(t, d, fsn, stored.Cid(), ident)
	w = carfile.NewWalker(froot, spoolOf(t, d, froot, stored.Cid()))
	if m, done, err := w.FirstMissing(); err != nil || !done {
		t.Fatalf("identity link: %s, %v, %v", m, done, err)
	}
}

func TestCopyReachableKeepsOnlyTheDAGAndPassesGaps(t *testing.T) {
	d, root, leaves := twentyLeaves(t)
	other := testutil.ImportFile(t, d, testutil.RandomBytes(9, 3000), testutil.Params{ChunkSize: 1000, MaxLinks: 174})
	od, _ := d.Get(other)
	ol, _ := carfile.Links(other, od)

	// The answer holds the root, leaves 0 to 4, a gap, leaves 6 to 8, and
	// blocks of another file.
	var got []cid.Cid
	got = append(got, root)
	got = append(got, leaves[:5]...)
	got = append(got, leaves[6:9]...)
	got = append(got, other)
	got = append(got, ol...)
	from := spoolOf(t, d, got...)

	opened := 0
	open := func() (*carfile.Store, error) {
		opened++
		return carfile.NewSpool(t.TempDir())
	}
	held, n, _, err := carfile.CopyReachable(root, from, nil, open)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if n != 9 || held.Len() != 9 || opened != 1 {
		t.Fatalf("copied %d, holds %d, opened %d; want 9, 9, 1", n, held.Len(), opened)
	}
	if held.Has(other) || held.Has(ol[0]) || held.Has(leaves[5]) || !held.Has(leaves[8]) {
		t.Fatal("the copy holds a block outside the DAG, or lacks one past the gap")
	}
	// Again: nothing new.
	held, n, found, err := carfile.CopyReachable(root, from, held, open)
	if err != nil || n != 0 || found != 9 || opened != 1 {
		t.Fatalf("second copy: %d new, %d found, %v, opened %d", n, found, err, opened)
	}
	// Nothing of the DAG in the answer: no store is opened.
	held2, n, _, err := carfile.CopyReachable(root, spoolOf(t, d, other), nil, open)
	if err != nil || n != 0 || held2 != nil || opened != 1 {
		t.Fatalf("unrelated answer: %d, %v, %v, opened %d", n, err, held2, opened)
	}
}

func TestCopyReachableStopsAtTheLimit(t *testing.T) {
	d, root, leaves := twentyLeaves(t)
	from := spoolOf(t, d, append([]cid.Cid{root}, leaves...)...)
	held, n, _, err := carfile.CopyReachable(root, from, nil, func() (*carfile.Store, error) {
		s, err := carfile.NewSpool(t.TempDir())
		if err == nil {
			s.SetLimit(5000)
		}
		return s, err
	})
	if held != nil {
		defer held.Close()
	}
	if !errors.Is(err, carfile.ErrSpoolFull) || n == 0 || n >= 21 {
		t.Fatalf("copied %d, err = %v, want ErrSpoolFull part way", n, err)
	}
}

func TestSpoolOnAFileThatCannotBeWrittenFailsPut(t *testing.T) {
	var f *os.File
	var err error
	if runtime.GOOS == "linux" {
		f, err = os.OpenFile("/dev/full", os.O_WRONLY, 0)
	} else {
		f, err = os.Open(os.DevNull) // opened for reading only
	}
	if err != nil {
		t.Skip(err)
	}
	s := carfile.NewSpoolOnFile(f)
	defer s.Close()
	blk := merkledag.NewRawNode([]byte("abc"))
	if err := s.Put(blk.Cid(), blk.RawData()); err == nil {
		t.Fatal("Put succeeded")
	}
}

// A stream that ends cleanly anywhere inside a section is an unexpected
// end, never a plain EOF; between sections it is a clean end.
func TestReadCAREndInsideASectionIsUnexpected(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(21, 2500), testutil.Params{ChunkSize: 1000, MaxLinks: 174})
	full := testutil.CAR(t, d, root)
	clean := 0
	for n := 1; n < len(full); n++ {
		s, _ := carfile.NewSpool(t.TempDir())
		err := carfile.ReadCAR(bytes.NewReader(full[:n]), s, root)
		s.Close()
		switch {
		case err == nil:
			clean++
		case errors.Is(err, io.ErrUnexpectedEOF):
		case n < 12: // inside the header
		default:
			t.Fatalf("cut at %d of %d: %v", n, len(full), err)
		}
	}
	if clean < 2 || clean > 5 {
		t.Fatalf("%d clean ends", clean)
	}
}

// A source that offers the same block over and over is stopped by the
// limit, which counts what is offered.
func TestSpoolLimitCountsRepeatedBlocks(t *testing.T) {
	blk := merkledag.NewRawNode(bytes.Repeat([]byte("x"), 100_000))
	s, _ := carfile.NewSpool(t.TempDir())
	defer s.Close()
	s.SetLimit(200_000)
	var err error
	for i := 0; i < 1000 && err == nil; i++ {
		err = s.Put(blk.Cid(), blk.RawData())
	}
	if !errors.Is(err, carfile.ErrSpoolFull) || s.Len() != 1 {
		t.Fatalf("err = %v, %d blocks", err, s.Len())
	}
}

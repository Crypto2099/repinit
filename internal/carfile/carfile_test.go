package carfile_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/ipfs/go-cid"
	car "github.com/ipld/go-car/v2"
	mh "github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/testutil"
)

func TestWriteCARRoundTripsThroughGoCar(t *testing.T) {
	for name, p := range map[string]testutil.Params{
		"cidv0":     testutil.KuboDefault,
		"cidv1-raw": testutil.KuboCIDv1,
	} {
		t.Run(name, func(t *testing.T) {
			d := testutil.NewMemDAG()
			data := testutil.RandomBytes(1, 700_000) // three chunks
			root := testutil.ImportFile(t, d, data, p)

			path := filepath.Join(t.TempDir(), "out.car")
			st, err := carfile.WriteCAR(path, root, d)
			if err != nil {
				t.Fatal(err)
			}
			if st.Blocks != d.Blocks() {
				t.Fatalf("wrote %d blocks, DAG has %d", st.Blocks, d.Blocks())
			}

			// An independent reader must accept the file and see the same root
			// and blocks.
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			br, err := car.NewBlockReader(f)
			if err != nil {
				t.Fatal(err)
			}
			if len(br.Roots) != 1 || !br.Roots[0].Equals(root) {
				t.Fatalf("roots %v, want %s", br.Roots, root)
			}
			n := 0
			for {
				b, err := br.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if n == 0 && !b.Cid().Equals(root) {
					t.Fatalf("first block %s, want root %s", b.Cid(), root)
				}
				n++
			}
			if n != st.Blocks {
				t.Fatalf("go-car read %d blocks, want %d", n, st.Blocks)
			}

			if _, err := carfile.VerifyFile(path, root); err != nil {
				t.Fatalf("VerifyFile: %v", err)
			}
		})
	}
}

func TestWriteCARRefusesIncompleteDAG(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(2, 600_000), testutil.KuboDefault)
	// Drop one leaf.
	links, err := carfile.Links(root, mustGet(t, d, root))
	if err != nil || len(links) < 2 {
		t.Fatalf("links: %v %v", links, err)
	}
	d.Remove(t.Context(), links[1])

	dir := t.TempDir()
	path := filepath.Join(dir, "out.car")
	if _, err := carfile.WriteCAR(path, root, d); !errors.Is(err, carfile.ErrMissingBlock) {
		t.Fatalf("err = %v, want ErrMissingBlock", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("left files behind: %v", entries)
	}
}

func TestReadCARRejectsTamperedBlock(t *testing.T) {
	d := testutil.NewMemDAG()
	data := testutil.RandomBytes(3, 300_000)
	root := testutil.ImportFile(t, d, data, testutil.KuboDefault)
	b := testutil.CAR(t, d, root)
	b[len(b)-10] ^= 0xff // flip a byte in the last block

	s, err := carfile.NewSpool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := carfile.ReadCAR(bytes.NewReader(b), s, root); !errors.Is(err, carfile.ErrHashMismatch) {
		t.Fatalf("err = %v, want ErrHashMismatch", err)
	}
}

func TestVerifyFileRejectsTamperedFile(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(4, 300_000), testutil.KuboDefault)
	b := testutil.CAR(t, d, root)
	b[len(b)-10] ^= 0xff
	path := filepath.Join(t.TempDir(), "bad.car")
	os.WriteFile(path, b, 0o644)
	if _, err := carfile.VerifyFile(path, root); !errors.Is(err, carfile.ErrHashMismatch) {
		t.Fatalf("err = %v, want ErrHashMismatch", err)
	}
}

func TestVerifyFileRejectsWrongRoot(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, []byte("hello"), testutil.KuboDefault)
	other := testutil.ImportFile(t, d, []byte("other"), testutil.KuboDefault)
	path := filepath.Join(t.TempDir(), "a.car")
	os.WriteFile(path, testutil.CAR(t, d, root), 0o644)
	if _, err := carfile.VerifyFile(path, other); err == nil {
		t.Fatal("VerifyFile accepted a CAR for a different root")
	}
}

func TestReadCARRejectsOversizeSection(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, []byte("x"), testutil.KuboDefault)
	b := testutil.CAR(t, d, root)
	// Append a section that claims to be 3 MiB.
	var lb [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(lb[:], 3<<20)
	b = append(b, lb[:n]...)
	b = append(b, root.Bytes()...)

	s, _ := carfile.NewSpool(t.TempDir())
	defer s.Close()
	if err := carfile.ReadCAR(bytes.NewReader(b), s, root); !errors.Is(err, carfile.ErrBlockTooLarge) {
		t.Fatalf("err = %v, want ErrBlockTooLarge", err)
	}
}

func TestVerifyBlockRejectsLargeBlock(t *testing.T) {
	data := make([]byte, carfile.MaxBlockSize+1)
	c, _ := cid.Prefix{Version: 1, Codec: cid.Raw, MhType: mh.SHA2_256, MhLength: -1}.Sum(data)
	if err := carfile.VerifyBlock(c, data); !errors.Is(err, carfile.ErrBlockTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

func TestDirectoryDAGIsWalkedCompletely(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportDir(t, d, map[string][]byte{
		"a.png": testutil.RandomBytes(5, 400_000),
		"b.txt": []byte("metadata"),
	})
	path := filepath.Join(t.TempDir(), "dir.car")
	st, err := carfile.WriteCAR(path, root, d)
	if err != nil {
		t.Fatal(err)
	}
	if st.Blocks != d.Blocks() {
		t.Fatalf("wrote %d blocks, DAG has %d", st.Blocks, d.Blocks())
	}
	if _, err := carfile.VerifyFile(path, root); err != nil {
		t.Fatal(err)
	}
}

func TestReadCARIgnoresExtraAndDuplicateBlocks(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(6, 500_000), testutil.KuboDefault)
	b := testutil.CAR(t, d, root)
	// Append the whole body again (duplicates) and an unrelated block.
	hdrLen, n := binary.Uvarint(b)
	body := b[n+int(hdrLen):]
	extra := []byte("unrelated")
	ec, _ := cid.Prefix{Version: 1, Codec: cid.Raw, MhType: mh.SHA2_256, MhLength: -1}.Sum(extra)
	var lb [binary.MaxVarintLen64]byte
	m := binary.PutUvarint(lb[:], uint64(len(ec.Bytes())+len(extra)))
	b = append(append(append(append(b, body...), lb[:m]...), ec.Bytes()...), extra...)

	s, _ := carfile.NewSpool(t.TempDir())
	defer s.Close()
	if err := carfile.ReadCAR(bytes.NewReader(b), s, root); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "clean.car")
	st, err := carfile.WriteCAR(path, root, s)
	if err != nil {
		t.Fatal(err)
	}
	if st.Blocks != d.Blocks() {
		t.Fatalf("clean CAR has %d blocks, want %d", st.Blocks, d.Blocks())
	}
}

func mustGet(t *testing.T, d *testutil.MemDAG, c cid.Cid) []byte {
	t.Helper()
	b, err := d.Get(c)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestReadCARRejectsWrongRootBeforeReadingBlocks(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(7, 600_000), testutil.KuboDefault)
	other := testutil.ImportFile(t, d, []byte("other"), testutil.KuboDefault)
	s, _ := carfile.NewSpool(t.TempDir())
	defer s.Close()
	if err := carfile.ReadCAR(bytes.NewReader(testutil.CAR(t, d, root)), s, other); !errors.Is(err, carfile.ErrWrongRoot) {
		t.Fatalf("err = %v", err)
	}
	if s.Len() != 0 {
		t.Fatalf("stored %d blocks of the wrong CAR", s.Len())
	}
}

func TestSpoolLimit(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(8, 600_000), testutil.KuboDefault)
	s, _ := carfile.NewSpool(t.TempDir())
	defer s.Close()
	s.SetLimit(300_000)
	if err := carfile.ReadCAR(bytes.NewReader(testutil.CAR(t, d, root)), s, root); !errors.Is(err, carfile.ErrSpoolFull) {
		t.Fatalf("err = %v", err)
	}
}

func TestReadCARAnyRootReturnsRootsAndVerifies(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(9, 600_000), testutil.KuboDefault)
	other := testutil.ImportFile(t, d, []byte("other"), testutil.KuboDefault)
	b := testutil.CARWith(t, d, []cid.Cid{other}, root, other)
	s, _ := carfile.NewSpool(t.TempDir())
	defer s.Close()
	roots, err := carfile.ReadCARAnyRoot(bytes.NewReader(b), s)
	if err != nil || len(roots) != 1 || !roots[0].Equals(other) || s.Len() != 2 {
		t.Fatalf("roots %v, %d blocks, err %v", roots, s.Len(), err)
	}

	b[len(b)-1] ^= 0xff
	s2, _ := carfile.NewSpool(t.TempDir())
	defer s2.Close()
	roots, err = carfile.ReadCARAnyRoot(bytes.NewReader(b), s2)
	if !errors.Is(err, carfile.ErrHashMismatch) || len(roots) != 1 {
		t.Fatalf("tampered: roots %v, err %v", roots, err)
	}
}

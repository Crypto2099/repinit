package carfile_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/testutil"
)

func TestReadRootReadsOnlyTheRootBlock(t *testing.T) {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, testutil.RandomBytes(3, 700_000), testutil.KuboDefault)
	path := filepath.Join(t.TempDir(), "x.car")
	if _, err := carfile.WriteCAR(path, root, d); err != nil {
		t.Fatal(err)
	}
	want, _ := d.Get(root)
	got, err := carfile.ReadRoot(path, root)
	if err != nil || string(got) != string(want) {
		t.Fatalf("ReadRoot: %v", err)
	}
	kind, size, _, _ := carfile.Describe(root, got)
	if kind != carfile.KindFile || size != 700_000 {
		t.Fatalf("Describe: %s %d", kind, size)
	}

	// Another root is refused before any block is read.
	other := testutil.ImportFile(t, d, []byte("other"), testutil.KuboDefault)
	if _, err := carfile.ReadRoot(path, other); !errors.Is(err, carfile.ErrWrongRoot) {
		t.Fatalf("other root: %v", err)
	}

	// A damaged root block is refused. The root is the first block, so its
	// data ends just before the first leaf's section; damage its last byte.
	b, _ := os.ReadFile(path)
	i := len(b) - 1
	for j := 0; j+len(want) <= len(b); j++ {
		if string(b[j:j+len(want)]) == string(want) {
			i = j + len(want) - 1
			break
		}
	}
	b[i] ^= 0xff
	bad := filepath.Join(t.TempDir(), "bad.car")
	os.WriteFile(bad, b, 0o644)
	if _, err := carfile.ReadRoot(bad, root); !errors.Is(err, carfile.ErrHashMismatch) {
		t.Fatalf("damaged root: %v", err)
	}
}

// A CAR cut short after it was indexed gives an error for the blocks it
// lost, never io.EOF, so a file read through the store cannot end early
// without one.
func TestStoreCutShortIsAnErrorNotTheEnd(t *testing.T) {
	d := testutil.NewMemDAG()
	data := testutil.RandomBytes(4, 900_000)
	root := testutil.ImportFile(t, d, data, testutil.KuboDefault)
	path := filepath.Join(t.TempDir(), "x.car")
	if _, err := carfile.WriteCAR(path, root, d); err != nil {
		t.Fatal(err)
	}
	store, _, err := carfile.IndexCAR(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := os.Truncate(path, 1000); err != nil {
		t.Fatal(err)
	}
	fr, err := carfile.NewFileReader(root, store)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("NewFileReader: %v", err)
	}
	if err == nil {
		n, err := io.Copy(io.Discard, fr)
		if err == nil || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("read %d of %d bytes, then %v", n, len(data), err)
		}
	}
}

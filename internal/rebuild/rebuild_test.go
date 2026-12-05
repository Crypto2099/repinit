package rebuild_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/rebuild"
	"github.com/crypto2099/repinit/internal/testutil"
)

func TestRebuildReproducesOriginalCID(t *testing.T) {
	cases := map[string]struct {
		p    testutil.Params
		size int
	}{
		"kubo default, multi-chunk":  {testutil.KuboDefault, 900_000},
		"kubo default, single chunk": {testutil.KuboDefault, 1000},
		"kubo default, empty":        {testutil.KuboDefault, 0},
		"cid-version=1, multi-chunk": {testutil.KuboCIDv1, 900_000},
		"cid-version=1, single raw":  {testutil.KuboCIDv1, 1000},
		"unixfs-v1-2025":             {testutil.Params{CIDv1: true, RawLeaves: true, ChunkSize: 1 << 20, MaxLinks: 1024}, 3_000_000},
		// More than 174 chunks, so the tree needs a second layer of links.
		"kubo default, two layers": {testutil.KuboDefault, 175*256*1024 + 10},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p, size := tc.p, tc.size
			d := testutil.NewMemDAG()
			data := testutil.RandomBytes(int64(size), size)
			want := testutil.ImportFile(t, d, data, p)

			dir := t.TempDir()
			path := filepath.Join(dir, "download.bin")
			os.WriteFile(path, data, 0o644)

			s, prof, err := rebuild.Rebuild(context.Background(), path, want, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			st, err := carfile.Walk(want, s, nil)
			if err != nil {
				t.Fatalf("rebuilt DAG incomplete: %v", err)
			}
			if st.Blocks != d.Blocks() {
				t.Fatalf("rebuilt %d blocks, original has %d (profile %q)", st.Blocks, d.Blocks(), prof)
			}
		})
	}
}

func TestRebuildRejectsDifferentBytes(t *testing.T) {
	d := testutil.NewMemDAG()
	want := testutil.ImportFile(t, d, []byte("original"), testutil.KuboDefault)
	dir := t.TempDir()
	path := filepath.Join(dir, "download.bin")
	os.WriteFile(path, []byte("changed!"), 0o644)
	if _, _, err := rebuild.Rebuild(context.Background(), path, want, dir); !errors.Is(err, rebuild.ErrNoMatch) {
		t.Fatalf("err = %v, want ErrNoMatch", err)
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 1 {
		t.Fatalf("spool files left behind: %v", left)
	}
}

func TestRebuildCannotMakeADirectory(t *testing.T) {
	d := testutil.NewMemDAG()
	want := testutil.ImportDir(t, d, map[string][]byte{"a.txt": []byte("a")})
	dir := t.TempDir()
	path := filepath.Join(dir, "download.bin")
	os.WriteFile(path, []byte("<html>index of</html>"), 0o644)
	if _, _, err := rebuild.Rebuild(context.Background(), path, want, dir); !errors.Is(err, rebuild.ErrNoMatch) {
		t.Fatalf("err = %v, want ErrNoMatch", err)
	}
}

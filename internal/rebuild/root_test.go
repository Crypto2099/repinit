package rebuild_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/rebuild"
	"github.com/crypto2099/repinit/internal/testutil"
)

// Root gives the CID and the block count and size that importing the same
// bytes with the same settings gives, without keeping any block.
func TestRootMatchesAnImport(t *testing.T) {
	v1 := merkledag.V1CidPrefix()
	v1.MhType = mh.SHA2_256
	for name, tc := range map[string]struct {
		p       testutil.Params
		prefix  cid.Builder
		profile rebuild.Profile
		size    int
	}{
		"v0, multi-chunk":     {testutil.KuboDefault, merkledag.V0CidPrefix(), rebuild.Profile{ChunkSize: 256 << 10, MaxLinks: 174}, 900_000},
		"v0, single chunk":    {testutil.KuboDefault, merkledag.V0CidPrefix(), rebuild.Profile{ChunkSize: 256 << 10, MaxLinks: 174}, 72},
		"v1, single raw":      {testutil.KuboCIDv1, v1, rebuild.Profile{RawLeaves: true, ChunkSize: 256 << 10, MaxLinks: 174}, 1000},
		"v1, multi-chunk":     {testutil.KuboCIDv1, v1, rebuild.Profile{RawLeaves: true, ChunkSize: 256 << 10, MaxLinks: 174}, 700_000},
		"unixfs-v1-2025":      {testutil.Params{CIDv1: true, RawLeaves: true, ChunkSize: 1 << 20, MaxLinks: 1024}, v1, rebuild.Profile{RawLeaves: true, ChunkSize: 1 << 20, MaxLinks: 1024}, 2_500_000},
		"v0, repeated chunks": {testutil.KuboDefault, merkledag.V0CidPrefix(), rebuild.Profile{ChunkSize: 256 << 10, MaxLinks: 174}, -1},
	} {
		t.Run(name, func(t *testing.T) {
			data := testutil.RandomBytes(7, max(tc.size, 0))
			if tc.size < 0 {
				// Four identical chunks: one leaf block, linked four times.
				data = bytes.Repeat(testutil.RandomBytes(8, 256<<10), 4)
			}
			d := testutil.NewMemDAG()
			want := testutil.ImportFile(t, d, data, tc.p)
			wantSt, err := carfile.Walk(want, d, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, st, err := rebuild.Root(context.Background(), bytes.NewReader(data), tc.prefix, tc.profile)
			if err != nil || !got.Equals(want) {
				t.Fatalf("Root = %s, %v, want %s", got, err, want)
			}
			if st != wantSt {
				t.Fatalf("stats %+v, want %+v", st, wantSt)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := rebuild.Root(ctx, bytes.NewReader(make([]byte, 1<<20)), merkledag.V0CidPrefix(), rebuild.Profile{ChunkSize: 256 << 10, MaxLinks: 174}); err == nil {
		t.Fatal("a cancelled context did not stop the re-chunk")
	}
}

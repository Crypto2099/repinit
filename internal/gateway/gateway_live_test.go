//go:build live

// Live tests reach real public gateways. Run them with:
//
//	go test -tags live -v ./internal/gateway/
package gateway

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
)

// The IPFS gateway checker's test content, which is widely provided.
var liveCID = cid.MustParse("bafybeigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi")

func TestLiveDefaultGateways(t *testing.T) {
	for _, base := range Default {
		t.Run(base, func(t *testing.T) {
			g := New(base)
			g.Idle = 60 * time.Second
			dir := t.TempDir()
			s, err := carfile.NewSpool(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			start := time.Now()
			if err := g.Fetch(context.Background(), liveCID, s); err != nil {
				t.Fatalf("fetch: %v", err)
			}
			st, err := carfile.WriteCAR(filepath.Join(dir, "out.car"), liveCID, s)
			if err != nil {
				t.Fatalf("write: %v", err)
			}
			if _, err := carfile.VerifyFile(filepath.Join(dir, "out.car"), liveCID); err != nil {
				t.Fatalf("verify: %v", err)
			}
			t.Logf("%d blocks, %d bytes in %s", st.Blocks, st.Bytes, time.Since(start).Round(time.Millisecond))
		})
	}
}

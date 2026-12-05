package restore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/kubo"
	"github.com/crypto2099/repinit/internal/manifest"
)

// Kubo pins backups on a Kubo node, which is also what IPFS Desktop runs:
// the CAR is imported with its root pinned, then exported again using only
// blocks the node holds, and verified.
type Kubo struct {
	K *kubo.Client
	// PeerID is the node's identity, from kubo.Client.ID.
	PeerID string
}

func (d Kubo) ID() string      { return manifest.KindKubo + ":" + d.PeerID }
func (d Kubo) Kind() string    { return manifest.KindKubo }
func (d Kubo) Address() string { return d.K.Base }

func (d Kubo) Put(ctx context.Context, c cid.Cid, carPath string) error {
	roots, err := d.K.DagImport(ctx, carPath)
	if err != nil {
		return err
	}
	for _, r := range roots {
		rc, err := cid.Decode(r.CID)
		if err != nil || !rc.Equals(c) {
			continue
		}
		if r.PinError != "" {
			return fmt.Errorf("the IPFS node took the file but could not pin it: %s", r.PinError)
		}
		return nil
	}
	return fmt.Errorf("the IPFS node did not report pinning %s", c)
}

func (d Kubo) Check(ctx context.Context, c cid.Cid, tmpDir string, limit int64) (carfile.Stats, error) {
	ok, err := d.K.PinCheck(ctx, c.String())
	if err != nil {
		return carfile.Stats{}, err
	}
	if !ok {
		return carfile.Stats{}, errors.New("the IPFS node does not list it as pinned")
	}
	body, err := d.K.DagExport(ctx, c.String(), true)
	if err != nil {
		return carfile.Stats{}, err
	}
	defer body.Close()
	st, err := carfile.NewSpool(tmpDir)
	if err != nil {
		return carfile.Stats{}, err
	}
	defer st.Close()
	st.SetLimit(limit)
	if err := carfile.ReadCAR(body, st, c); err != nil {
		return carfile.Stats{}, err
	}
	return carfile.Walk(c, st, nil)
}

func (d Kubo) Pinned(ctx context.Context, c cid.Cid) (bool, error) {
	return d.K.PinCheck(ctx, c.String())
}

func (d Kubo) Probe(ctx context.Context) error {
	_, err := d.K.Version(ctx)
	return err
}

// Fatal is true for an unreachable node, refused credentials, and a node
// whose disk is full.
func (d Kubo) Fatal(err error) bool {
	if errors.Is(err, kubo.ErrUnreachable) {
		return true
	}
	var ke *kubo.Error
	if !errors.As(err, &ke) {
		return false
	}
	return ke.Status == http.StatusUnauthorized || ke.Status == http.StatusForbidden || NodeDiskFull(err)
}

// NodeDiskFull reports whether the node said its own disk is full.
func NodeDiskFull(err error) bool {
	var ke *kubo.Error
	return errors.As(err, &ke) && strings.Contains(strings.ToLower(ke.Message), "no space left on device")
}

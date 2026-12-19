package backup

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/blockfrost"
	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/kubo"
	"github.com/crypto2099/repinit/internal/rebuild"
)

// Source is one place a CID's blocks can come from. Fetch returns a spool
// holding verified blocks; the caller proves the DAG complete by writing
// the CAR, and closes the spool.
type Source interface {
	Name() string
	// Networked sources can only succeed if the content is findable on the
	// IPFS network. One that fails several CIDs in a row is set aside for
	// the rest of the run.
	Networked() bool
	// Fetch gets c's blocks. limit, if not zero, caps the bytes accepted.
	Fetch(ctx context.Context, c cid.Cid, tmpDir string, limit int64) (*carfile.Store, string, error)
}

// limited is implemented by a source whose service can refuse a request
// because too many have been sent. Such a refusal says nothing about the
// content, and the source's Fetch reports it with an error that matches
// gateway.ErrLimited.
type limited interface {
	// OnLimited has fn called each time the source starts to wait before
	// asking its service again. A nil fn ends the calls.
	OnLimited(fn func(wait time.Duration))
	// SetPatient says whether the source is the last thing left to ask, so
	// that waiting for it holds up nothing else. Run calls it with false
	// before the first pass and with true before the last.
	SetPatient(patient bool)
}

// GatewaySource fetches from a public trustless gateway. The gateway client
// paces its requests and handles a gateway that limits them.
type GatewaySource struct{ G *gateway.Client }

func (s GatewaySource) OnLimited(fn func(wait time.Duration)) { s.G.OnLimited = fn }
func (s GatewaySource) SetPatient(patient bool)               { s.G.SetPatient(patient) }

func (s GatewaySource) Name() string {
	if u, err := url.Parse(s.G.Base); err == nil && u.Host != "" {
		return "gateway " + u.Host
	}
	return "gateway " + s.G.Base
}

func (s GatewaySource) Networked() bool { return true }

func (s GatewaySource) Fetch(ctx context.Context, c cid.Cid, tmpDir string, limit int64) (*carfile.Store, string, error) {
	st, err := carfile.NewSpool(tmpDir)
	if err != nil {
		return nil, "", err
	}
	st.SetLimit(limit)
	if err := s.G.Fetch(ctx, c, st); err != nil {
		st.Close()
		return nil, "", err
	}
	return st, "", nil
}

// KuboSource has the user's own IPFS node fetch the content over the
// network and pin it, then exports it as a CAR.
type KuboSource struct{ K *kubo.Client }

func (s KuboSource) Name() string    { return "your IPFS node" }
func (s KuboSource) Networked() bool { return true }

func (s KuboSource) Fetch(ctx context.Context, c cid.Cid, tmpDir string, limit int64) (*carfile.Store, string, error) {
	if err := s.K.PinAdd(ctx, c.String()); err != nil {
		return nil, "", err
	}
	body, err := s.K.DagExport(ctx, c.String(), false)
	if err != nil {
		return nil, "", err
	}
	defer body.Close()
	st, err := carfile.NewSpool(tmpDir)
	if err != nil {
		return nil, "", err
	}
	st.SetLimit(limit)
	if err := carfile.ReadCAR(body, st, c); err != nil {
		st.Close()
		return nil, "", err
	}
	return st, "", nil
}

// RebuildSource downloads the file through Blockfrost's gateway and
// rebuilds its blocks, accepting only an exact root CID match.
type RebuildSource struct{ BF *blockfrost.Client }

func (s RebuildSource) Name() string    { return "Blockfrost download, rebuilt" }
func (s RebuildSource) Networked() bool { return false }

func (s RebuildSource) Fetch(ctx context.Context, c cid.Cid, tmpDir string, limit int64) (*carfile.Store, string, error) {
	f, err := os.CreateTemp(tmpDir, "download-*.bin")
	if err != nil {
		return nil, "", err
	}
	defer func() {
		f.Close()
		os.Remove(f.Name())
	}()
	body, _, err := s.BF.Gateway(ctx, c.String())
	if err != nil {
		return nil, "", err
	}
	var src io.Reader = body
	if limit > 0 {
		src = io.LimitReader(body, limit+1)
	}
	n, err := io.Copy(f, src)
	body.Close()
	if err == nil && limit > 0 && n > limit {
		err = fmt.Errorf("the download is larger than %d bytes, far more than Blockfrost lists for this CID", limit)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", fmt.Errorf("downloading from Blockfrost: %w", err)
	}
	if err := f.Sync(); err != nil {
		return nil, "", err
	}
	st, profile, err := rebuild.Rebuild(ctx, f.Name(), c, tmpDir)
	if err != nil {
		return nil, "", err
	}
	return st, profile, nil
}

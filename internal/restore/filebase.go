package restore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/kubo"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/pinata"
)

// FilebaseRPC is Filebase's IPFS RPC API, a subset of Kubo's.
const FilebaseRPC = "https://rpc.filebase.io"

// Filebase pins backups in a Filebase bucket through Filebase's IPFS RPC
// API. The token belongs to one bucket, so it decides where the pins go.
// Filebase has no dag/export, so the check reads the DAG back one block at
// a time with block/get and verifies each block against its CID.
type Filebase struct {
	K *kubo.Client
	// Wait, if set, replaces the pause before each retry of a call Filebase
	// asked to slow down, for tests.
	Wait func(attempt int) time.Duration
}

// NewFilebase returns a destination for the bucket the token belongs to.
// base is FilebaseRPC except in tests.
func NewFilebase(base, token string) Filebase {
	return Filebase{K: &kubo.Client{
		Base: base,
		Name: "Filebase",
		Auth: "bearer:" + token,
		HTTP: &http.Client{},
		Idle: 3 * time.Minute,
	}}
}

// The ID is the same for every bucket. Each run first asks Filebase about
// the pins an earlier run made, so a token for another bucket finds them
// missing and pins them again there.
func (d Filebase) ID() string      { return manifest.KindFilebase }
func (d Filebase) Kind() string    { return manifest.KindFilebase }
func (d Filebase) Address() string { return d.K.Base }

func (d Filebase) Put(ctx context.Context, c cid.Cid, carPath string) error {
	roots, err := retry(ctx, d.Wait, func() ([]kubo.ImportedRoot, error) { return d.K.DagImport(ctx, carPath) })
	if err != nil {
		return err
	}
	for _, r := range roots {
		rc, err := cid.Decode(r.CID)
		if err != nil || !sameContent(rc, c) {
			return fmt.Errorf("Filebase reported the imported root as %q, not %s", r.CID, c)
		}
		if r.PinError != "" {
			return fmt.Errorf("Filebase took the file but could not pin it: %s", r.PinError)
		}
	}
	// An answer without a root line is not taken as a failure or as a pin:
	// Check asks Filebase's pin list and reads every block back.
	return nil
}

// sameContent reports whether two CIDs name the same block: the same codec
// and multihash, whatever the CID version.
func sameContent(a, b cid.Cid) bool {
	return a.Type() == b.Type() && string(a.Hash()) == string(b.Hash())
}

func (d Filebase) Check(ctx context.Context, c cid.Cid, tmpDir string, limit int64) (carfile.Stats, error) {
	ok, err := d.Pinned(ctx, c)
	if err != nil {
		return carfile.Stats{}, err
	}
	if !ok {
		return carfile.Stats{}, errors.New("Filebase does not list it as pinned")
	}
	st, err := carfile.NewSpool(tmpDir)
	if err != nil {
		return carfile.Stats{}, err
	}
	defer st.Close()
	st.SetLimit(limit)
	return carfile.Walk(c, &remoteBlocks{ctx: ctx, d: d, st: st}, nil)
}

// remoteBlocks reads blocks from Filebase, verifying each one as it is
// stored in the spool.
type remoteBlocks struct {
	ctx context.Context
	d   Filebase
	st  *carfile.Store
}

func (r *remoteBlocks) Get(c cid.Cid) ([]byte, error) {
	if r.st.Has(c) {
		return r.st.Get(c)
	}
	data, err := retry(r.ctx, r.d.Wait, func() ([]byte, error) {
		return r.d.K.BlockGet(r.ctx, c.String(), carfile.MaxBlockSize)
	})
	if err != nil {
		return nil, err
	}
	if err := r.st.Put(c, data); err != nil {
		return nil, fmt.Errorf("block %s read back from Filebase: %w", c, err)
	}
	return data, nil
}

// Pinned asks Filebase's pin list about c. Filebase answers pin/ls with 200
// for a pin and 400 for any other CID (seen on 2026-12-05), so an HTTP 5xx
// that outlasts the retries says the service is in trouble, not something
// about c: it is ErrServiceTrouble, which stops the run rather than
// recording c as failed, or as lost when an earlier run pinned it.
func (d Filebase) Pinned(ctx context.Context, c cid.Cid) (bool, error) {
	ok, err := retry(ctx, d.Wait, func() (bool, error) { return d.K.PinCheck(ctx, c.String()) })
	var ke *kubo.Error
	if errors.As(err, &ke) && ke.Status >= 500 {
		return false, fmt.Errorf("%w: %w", ErrServiceTrouble, err)
	}
	return ok, err
}

// ErrServiceTrouble wraps an error a service gave in answer to a call that
// does not depend on any one CID.
var ErrServiceTrouble = errors.New("the service is not working properly")

// ProbeTimeout covers a probe whose call is retried while Filebase is busy.
func (d Filebase) ProbeTimeout() time.Duration { return time.Minute }

// Probe checks that Filebase answers and accepts the token. Filebase
// answers version with HTTP 200 to a wrong token and to none (seen on
// 2026-12-05), so the check asks pin/ls, which needs the bucket's token,
// about a CID nobody pins: a good token gets "not pinned", a wrong one
// HTTP 401.
func (d Filebase) Probe(ctx context.Context) error {
	_, err := d.Pinned(ctx, tokenCheckCID)
	return err
}

// tokenCheckCID names a block nobody has, for Probe.
var tokenCheckCID = func() cid.Cid {
	h, err := multihash.Sum([]byte("repinit: a token check, never pinned"), multihash.SHA2_256, -1)
	if err != nil {
		panic(err)
	}
	return cid.NewCidV0(h)
}()

// Fatal is true when Filebase cannot be reached, refuses the token, or
// is still limiting requests, unavailable or failing its pin list after
// the retries: every further CID would fail the same way, and recording
// each one as failed would say something about the CID that is only true
// of the service.
func (d Filebase) Fatal(err error) bool {
	if errors.Is(err, kubo.ErrUnreachable) || errors.Is(err, ErrServiceTrouble) {
		return true
	}
	return TokenRefused(err) || ServiceBusy(err)
}

// ServiceBusy reports whether a service answered that it is limiting
// requests or is unavailable for now.
func ServiceBusy(err error) bool {
	var ke *kubo.Error
	return errors.As(err, &ke) && ke.Service != "" &&
		(ke.Status == http.StatusTooManyRequests || ke.Status == http.StatusServiceUnavailable)
}

// TokenRefused reports whether a service refused the token.
func TokenRefused(err error) bool {
	var ke *kubo.Error
	return errors.As(err, &ke) && ke.Service != "" &&
		(ke.Status == http.StatusUnauthorized || ke.Status == http.StatusForbidden)
}

// retryAttempts is how many times a call is made when the connection fails
// or the service keeps asking to slow down or is briefly unavailable.
const retryAttempts = 4

// maxRetryAfter caps how long a Retry-After answer can make a call wait.
const maxRetryAfter = time.Minute

// retry calls fn again, after a pause, while it fails with an answer that
// means "try again shortly". A Retry-After in the answer lengthens the
// pause, up to maxRetryAfter.
func retry[T any](ctx context.Context, wait func(int) time.Duration, fn func() (T, error)) (T, error) {
	if wait == nil {
		wait = func(attempt int) time.Duration { return time.Duration(1<<attempt) * time.Second }
	}
	return retryWith(ctx, retryAttempts, wait, retryable, fn)
}

// retryWith is retry with the number of attempts, the pauses and the
// answers worth trying again given.
func retryWith[T any](ctx context.Context, attempts int, wait func(int) time.Duration, again func(error) bool, fn func() (T, error)) (T, error) {
	for attempt := 1; ; attempt++ {
		v, err := fn()
		if err == nil || !again(err) || attempt == attempts {
			return v, err
		}
		pause := wait(attempt)
		if ra := retryAfter(err); ra > pause {
			pause = min(ra, maxRetryAfter)
		}
		t := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			t.Stop()
			return v, err
		case <-t.C:
		}
	}
}

// retryable reports whether a call is worth making again: the connection
// failed, which over the internet is often brief, or the answer said to
// slow down or that the service is briefly unavailable. Sending a CAR
// again is safe, because Filebase accepts the same import twice; sending a
// file to Pinata again is too, because Pinata answers the same bytes again
// with the file it already holds.
func retryable(err error) bool {
	if errors.Is(err, kubo.ErrUnreachable) || errors.Is(err, pinata.ErrUnreachable) {
		return true
	}
	if pinata.Busy(err) {
		return true
	}
	var ke *kubo.Error
	if !errors.As(err, &ke) {
		return false
	}
	switch ke.Status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// retryAfter is how long an answer asked to wait before trying again, or
// zero if it did not say.
func retryAfter(err error) time.Duration {
	var ke *kubo.Error
	if errors.As(err, &ke) {
		return ke.RetryAfter
	}
	var pe *pinata.Error
	if errors.As(err, &pe) {
		return pe.RetryAfter
	}
	return 0
}

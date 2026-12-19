package restore

import (
	"context"
	"errors"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/pinata"
)

// SetForcedProfile makes d upload with the named cid_version whatever
// reproduces the CID, so a test can make Pinata answer with another CID.
func SetForcedProfile(d *Pinata, name string) { d.force = name }

// ResumeProfiles lets d send with every profile again, as a new run would.
func ResumeProfiles(d *Pinata) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped = map[string]string{}
}

// AccountCount returns the files d counts in the account, and those
// reserved by uploads that have not settled.
func AccountCount(d *Pinata) (files, reserved int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.files, d.resFiles
}

// AnswerFailure is an upload refusal about one CID, as Pinata's
// destination returns it, for tests of how a run records such answers.
func AnswerFailure(msg string) error {
	return &answerFailure{kind: failUpload, answer: msg, err: errors.New(msg)}
}

// DeleteUpload deletes a file an upload made outside Put, under the same
// checks deleteAllowed makes for an upload answered with another CID. It
// reports whether the file was deleted, and why not if the checks
// refused.
func DeleteUpload(ctx context.Context, d *Pinata, up pinata.Uploaded, sentName string, began, answered time.Time) (bool, string, error) {
	got, perr := cid.Decode(up.CID)
	if ok, why := d.deleteAllowed(up, got, perr, sentName, began, answered); !ok {
		return false, why, nil
	}
	if err := d.deleteUpload(ctx, up); err != nil {
		return false, "", err
	}
	return true, "", nil
}

// Package manifest is the record of a migration, one entry per CID, kept as
// JSON in the working folder. Every stage reads it, skips what is done and
// saves it after each CID, so an interrupted run continues where it stopped.
//
// It holds no secrets: no project ID, token or key is ever stored here.
package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/crypto2099/repinit/internal/fsutil"
)

// FileName is the manifest's name inside the working folder.
const FileName = "manifest.json"

// CARDir is the folder inside the working folder that holds the backups.
const CARDir = "cars"

// currentVersion 2 added the restore records. A version 1 program would
// drop them when it saved, so it must refuse a version 2 file.
//
// Version 3 added the Pinata destination and the not_sent restore status
// with its reason. A version 2 program would describe a Pinata destination
// as an IPFS node in its report and would not know the new status, so it
// must refuse a version 3 file.
const currentVersion = 3

// Manifest is the whole record. Its methods are safe for concurrent use;
// read or change pins only inside Update or View.
type Manifest struct {
	Version   int        `json:"version"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	Inventory *Inventory `json:"inventory,omitempty"`
	// Source records what the folder backs up. Folders written before it
	// existed have none.
	Source *Source `json:"source,omitempty"`
	// Destinations are the places the backups have been pinned.
	Destinations []*Destination `json:"destinations,omitempty"`
	Pins         []*Pin         `json:"pins"`

	mu    sync.Mutex
	dir   string
	byCID map[string]*Pin
}

// Inventory records the last complete listing of Blockfrost's pins.
type Inventory struct {
	CompletedAt time.Time `json:"completed_at"`
	Count       int       `json:"count"`
}

// Source kinds.
const (
	SourceBlockfrost = "blockfrost"
	SourceWallet     = "wallet"
	SourcePolicy     = "policy"
)

// Source is what a working folder backs up. A wallet's address is public but
// identifies the wallet, so it is kept here and in no other file.
type Source struct {
	Kind string `json:"kind"`
	// Address is the address a wallet scan sends: the wallet's stake
	// address, or the one address that names no stake key. Policy is the
	// policy ID of a policy backup.
	Address string `json:"address,omitempty"`
	Policy  string `json:"policy,omitempty"`
	// ScannedAt and Assets say when the last complete scan ended and how
	// many tokens it found. A record with no ScannedAt has no complete scan.
	ScannedAt time.Time `json:"scanned_at,omitzero"`
	Assets    int       `json:"assets,omitempty"`
}

// Pin is one CID from Blockfrost's pin list and what has happened to it.
type Pin struct {
	CID         string    `json:"cid"`
	State       string    `json:"state"`
	Size        int64     `json:"size"`
	TimeCreated int64     `json:"time_created"`
	TimePinned  int64     `json:"time_pinned"`
	Filecoin    bool      `json:"filecoin"`
	FirstSeen   time.Time `json:"first_seen"`
	// Gone is set when a later listing no longer included this CID.
	Gone   bool    `json:"gone,omitempty"`
	Backup *Backup `json:"backup,omitempty"`
	// Restores records, by destination ID, the outcome of pinning this
	// CID's backup there.
	Restores map[string]*Restore `json:"restores,omitempty"`
}

// Destination kinds.
const (
	KindKubo     = "kubo"
	KindFilebase = "filebase"
	KindPinata   = "pinata"
)

// Hosted reports whether a destination kind is a pinning service, which
// keeps files online whether or not the user's computer is on.
func Hosted(kind string) bool {
	return kind == KindFilebase || kind == KindPinata
}

// Destination is somewhere the backups are pinned. It holds no credentials.
type Destination struct {
	// ID is stable across runs: for a Kubo node, "kubo:" and its peer ID,
	// so the same node reached at a new address is still the same place;
	// for Filebase, "filebase"; for Pinata, "pinata".
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Address is where it was last reached, such as a node's API URL.
	Address   string    `json:"address,omitempty"`
	FirstUsed time.Time `json:"first_used"`
	LastUsed  time.Time `json:"last_used"`
}

// Restore statuses.
const (
	RestoreOK     = "ok"
	RestoreFailed = "failed"
	// RestoreNotSent means nothing was sent: the destination cannot take
	// the CID by any route this version offers, or the user chose to keep
	// it out. It is not a failure. Reason says which, and Error says it in
	// plain words. A later run looks at the CID again.
	RestoreNotSent = "not_sent"
)

// Reasons a CID was not sent to a destination.
const (
	// NotSentNotFile is a folder, or anything else that is not one UnixFS
	// file.
	NotSentNotFile = "not_a_file"
	// NotSentNoProfile is a file none of the destination's upload settings
	// reproduces under its original CID.
	NotSentNoProfile = "no_profile"
	// NotSentLarge is a file over 100 MB.
	NotSentLarge = "over_100mb"
	// NotSentNoRoom is a file the account's plan has no room left for.
	NotSentNoRoom = "no_room"
	// NotSentUserChoice is a file the user chose to keep out.
	NotSentUserChoice = "user_choice"
	// NotSentProfileStopped is a file that needs an upload setting which,
	// earlier in the same run, gave another file a different CID than its
	// original, so the run sent no more files with that setting.
	NotSentProfileStopped = "profile_stopped"
)

// ReasonLost marks a failed restore written when a destination no longer
// confirmed a pin an earlier run made there. A later run pins such CIDs
// again after the ones never tried, and before those whose own attempt
// failed.
const ReasonLost = "lost"

// Restore is the outcome of pinning one CID at one destination. Status is
// ok only once the destination reported the pin and the content was read
// back from it and verified.
type Restore struct {
	Status string `json:"status"`
	// Reason is one of the NotSent codes, for status not_sent, or
	// ReasonLost, for status failed.
	Reason     string    `json:"reason,omitempty"`
	Error      string    `json:"error,omitempty"`
	Blocks     int       `json:"blocks,omitempty"`
	VerifiedAt time.Time `json:"verified_at,omitzero"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// Backup statuses.
const (
	BackupOK     = "ok"
	BackupFailed = "failed"
)

// Backup is the outcome of the backup stage for one CID.
type Backup struct {
	Status string `json:"status"`
	// Source names where the verified blocks came from.
	Source string `json:"source,omitempty"`
	// CAR is the backup's path relative to the working folder.
	CAR    string `json:"car,omitempty"`
	Blocks int    `json:"blocks,omitempty"`
	// CARSize is the backup file's size on disk. A later run that finds a
	// different size verifies the file again instead of trusting it.
	CARSize    int64     `json:"car_size,omitempty"`
	Bytes      int64     `json:"bytes,omitempty"`
	VerifiedAt time.Time `json:"verified_at,omitzero"`
	// Attempts lists the sources tried in the latest run and why each
	// failed.
	Attempts  []Attempt `json:"attempts,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Attempt is one source's failure for one CID.
type Attempt struct {
	Source string `json:"source"`
	Error  string `json:"error"`
}

// CARPath is the backup file a CID is stored under, relative to the working
// folder. It uses forward slashes so the manifest reads the same on every
// system; AbsPath converts it.
func CARPath(c string) string {
	return CARDir + "/" + c + ".car"
}

// AbsPath turns a path stored in the manifest into one on this system.
func (m *Manifest) AbsPath(rel string) string {
	return filepath.Join(m.dir, filepath.FromSlash(rel))
}

// Open loads the manifest in dir, or returns a new empty one if there is
// none yet.
func Open(dir string) (*Manifest, error) {
	m := &Manifest{dir: dir}
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	switch {
	case errors.Is(err, os.ErrNotExist):
		now := time.Now().UTC()
		m.Version = currentVersion
		m.CreatedAt = now
		m.UpdatedAt = now
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(b, m); err != nil {
			return nil, fmt.Errorf("the record of the earlier run (%s) is damaged: %w", FileName, err)
		}
		if m.Version > currentVersion {
			return nil, fmt.Errorf("%s was written by a newer version of this program", FileName)
		}
	}
	m.byCID = map[string]*Pin{}
	for _, p := range m.Pins {
		m.byCID[p.CID] = p
	}
	return m, nil
}

// Exists reports whether dir already holds a manifest.
func Exists(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, FileName))
	return err == nil
}

// Dir is the working folder.
func (m *Manifest) Dir() string { return m.dir }

// Update runs fn with the manifest locked, then saves it.
func (m *Manifest) Update(fn func(m *Manifest) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := fn(m); err != nil {
		return err
	}
	return m.saveLocked()
}

// View runs fn with the manifest locked, without saving.
func (m *Manifest) View(fn func(m *Manifest)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn(m)
}

// Get returns the pin for a CID, or nil. Call only inside Update or View.
func (m *Manifest) Get(c string) *Pin { return m.byCID[c] }

// Destination returns the destination with the given ID, or nil. Call only
// inside Update or View.
func (m *Manifest) Destination(id string) *Destination {
	for _, d := range m.Destinations {
		if d.ID == id {
			return d
		}
	}
	return nil
}

// UseDestination records that d is being used now, adding it if it is new.
// Call only inside Update.
func (m *Manifest) UseDestination(id, kind, address string) *Destination {
	now := time.Now().UTC()
	d := m.Destination(id)
	if d == nil {
		d = &Destination{ID: id, Kind: kind, FirstUsed: now}
		m.Destinations = append(m.Destinations, d)
	}
	d.Address = address
	d.LastUsed = now
	return d
}

// Add appends a new pin. Call only inside Update.
func (m *Manifest) Add(p *Pin) {
	m.Pins = append(m.Pins, p)
	m.byCID[p.CID] = p
}

// saveLocked writes the manifest atomically: to a temporary file that is
// synced and then renamed over the old one, so a crash leaves either the old
// or the new version, never a mix.
func (m *Manifest) saveLocked() error {
	m.Version = currentVersion
	m.UpdatedAt = time.Now().UTC()
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(m.dir, FileName)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return fsutil.Rename(tmp, path)
}

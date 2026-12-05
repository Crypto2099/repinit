package report

import (
	"strings"
	"testing"
	"time"

	"github.com/crypto2099/repinit/internal/manifest"
)

func TestCategoriesAndOrder(t *testing.T) {
	m, _ := manifest.Open(t.TempDir())
	failed := func() *manifest.Backup {
		return &manifest.Backup{Status: manifest.BackupFailed, Attempts: []manifest.Attempt{{Source: "s", Error: "e"}}}
	}
	m.Update(func(m *manifest.Manifest) error {
		// Backed up, then listed as unpinned: still backed up.
		m.Add(&manifest.Pin{CID: "QmSaved", State: "unpinned", Backup: &manifest.Backup{Status: manifest.BackupOK, CAR: "cars/QmSaved.car", Source: "x"}})
		// Queued at Blockfrost and backed up.
		m.Add(&manifest.Pin{CID: "QmQueuedSaved", State: "queued", Backup: &manifest.Backup{Status: manifest.BackupOK, CAR: "cars/QmQueuedSaved.car", Source: "x"}})
		// Pinned, dropped from the list, never tried.
		m.Add(&manifest.Pin{CID: "QmDropped", State: "pinned", Gone: true})
		// Pinned and failed: at risk.
		m.Add(&manifest.Pin{CID: "QmAtRisk", State: "pinned", Backup: failed()})
		// Not pinned and not found.
		m.Add(&manifest.Pin{CID: "QmNowhere", State: "failed", Backup: failed()})
		return nil
	})
	c := Tally(m)
	want := Counts{Listed: 4, All: 5, Pinned: 2, BackedUp: 2, AtRisk: 1, NotFound: 1, NotTried: 1, Gone: 1}
	if c != want {
		t.Fatalf("tally %+v, want %+v", c, want)
	}
	text := Build(m, time.Now(), "")
	order := []string{"AT RISK: PINNED", "NOT TRIED YET (1)", "NOT PINNED AT BLOCKFROST, AND NOT FOUND (1)", "BACKED UP AND CHECKED (2)"}
	last := -1
	for _, h := range order {
		i := strings.Index(text, h)
		if i < 0 || i < last {
			t.Fatalf("section %q missing or out of order:\n%s", h, text)
		}
		last = i
	}
	for _, s := range []string{
		"QmDropped  (no longer in your Blockfrost list)",
		"QmQueuedSaved  (Blockfrost state: queued)",
		"QmSaved  (Blockfrost state: unpinned)",
	} {
		if !strings.Contains(text, s) {
			t.Errorf("missing %q:\n%s", s, text)
		}
	}
}

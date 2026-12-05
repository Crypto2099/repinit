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
	order := []string{"AT RISK: PINNED", "NOT TRIED YET (1)", "NOT PINNED AT BLOCKFROST, AND NOT BACKED UP (1)", "BACKED UP AND CHECKED (2)"}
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

func TestNodeSection(t *testing.T) {
	m, _ := manifest.Open(t.TempDir())
	ok := func() *manifest.Backup {
		return &manifest.Backup{Status: manifest.BackupOK, CAR: "cars/x.car", Source: "x"}
	}
	m.Update(func(m *manifest.Manifest) error {
		d := m.UseDestination("kubo:12D3KooWAbcdefXyZ123", manifest.KindKubo, "http://127.0.0.1:5001")
		m.Add(&manifest.Pin{CID: "QmOnNode", State: "pinned", Backup: ok(), Restores: map[string]*manifest.Restore{d.ID: {Status: manifest.RestoreOK}}})
		m.Add(&manifest.Pin{CID: "QmNodeFailed", State: "pinned", Backup: ok(), Restores: map[string]*manifest.Restore{d.ID: {Status: manifest.RestoreFailed, Error: "the IPFS node does not list it as pinned"}}})
		m.Add(&manifest.Pin{CID: "QmNotYet", State: "queued", Backup: ok()})
		// Not backed up, so not counted for the node.
		m.Add(&manifest.Pin{CID: "QmLost", State: "pinned", Backup: &manifest.Backup{Status: manifest.BackupFailed}})
		return nil
	})
	dc := Destinations(m)
	if len(dc) != 1 || dc[0].OK != 1 || dc[0].Failed != 1 || dc[0].NotTried != 1 || dc[0].BackedUp != 3 || dc[0].Label != "your IPFS node" {
		t.Fatalf("counts %+v", dc)
	}
	text := Build(m, time.Now(), "")
	for _, s := range []string{
		"Pinned on your IPFS node:     1 of 3 backed up",
		"PINNED ON YOUR IPFS NODE (1 of 3)",
		"Node ID: 12D3KooWAbcdefXyZ123",
		"Not pinned there yet: 1.",
		"QmNodeFailed\n    the IPFS node does not list it as pinned",
		"only while it is running and can be reached from the internet",
	} {
		if !strings.Contains(text, s) {
			t.Errorf("missing %q:\n%s", s, text)
		}
	}
	if strings.Contains(text, "These copies are on this computer only") {
		t.Errorf("says the copies are only on this computer when a node holds some:\n%s", text)
	}

	// A second node is told apart by the end of its ID.
	m.Update(func(m *manifest.Manifest) error {
		m.UseDestination("kubo:12D3KooWOtherNode456789", manifest.KindKubo, "http://nas:5001")
		return nil
	})
	if dc := Destinations(m); dc[1].Label != "your IPFS node ending 456789" {
		t.Fatalf("label %q", dc[1].Label)
	}
}

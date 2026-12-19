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

func TestFilebaseSection(t *testing.T) {
	m, _ := manifest.Open(t.TempDir())
	ok := func() *manifest.Backup {
		return &manifest.Backup{Status: manifest.BackupOK, CAR: "cars/x.car", Source: "x"}
	}
	m.Update(func(m *manifest.Manifest) error {
		node := m.UseDestination("kubo:12D3KooWAbcdefXyZ123", manifest.KindKubo, "http://127.0.0.1:5001")
		fb := m.UseDestination(manifest.KindFilebase, manifest.KindFilebase, "https://rpc.filebase.io")
		m.Add(&manifest.Pin{CID: "QmBoth", State: "pinned", Backup: ok(), Restores: map[string]*manifest.Restore{
			node.ID: {Status: manifest.RestoreOK}, fb.ID: {Status: manifest.RestoreOK}}})
		m.Add(&manifest.Pin{CID: "QmFilebaseFailed", State: "pinned", Backup: ok(), Restores: map[string]*manifest.Restore{
			fb.ID: {Status: manifest.RestoreFailed, Error: "Filebase does not list it as pinned"}}})
		m.Add(&manifest.Pin{CID: "QmNotYet", State: "queued", Backup: ok()})
		return nil
	})
	dc := Destinations(m)
	if len(dc) != 2 || dc[1].Label != "Filebase" || dc[1].OK != 1 || dc[1].Failed != 1 || dc[1].NotTried != 1 {
		t.Fatalf("counts %+v", dc)
	}
	text := Build(m, time.Now(), "")
	for _, s := range []string{
		"Pinned on Filebase:           1 of 3 backed up",
		"PINNED ON FILEBASE (1 of 3)",
		"pinned in your Filebase bucket, then read",
		"enter your\n  Filebase token to pin them.",
		"QmFilebaseFailed\n    Filebase does not list it as pinned",
		"Filebase keeps these files online",
	} {
		if !strings.Contains(text, s) {
			t.Errorf("missing %q:\n%s", s, text)
		}
	}
	// With Filebase holding only some, the node section still suggests a
	// service; nothing says one comes later.
	if !strings.Contains(text, "answer yes when it offers\n  Filebase") || strings.Contains(text, "later version") {
		t.Errorf("node advice:\n%s", text)
	}
	// Once Filebase holds every backed-up CID, the node section does not
	// send the user to a service.
	m.Update(func(m *manifest.Manifest) error {
		for _, c := range []string{"QmFilebaseFailed", "QmNotYet"} {
			p := m.Get(c)
			if p.Restores == nil {
				p.Restores = map[string]*manifest.Restore{}
			}
			p.Restores[manifest.KindFilebase] = &manifest.Restore{Status: manifest.RestoreOK}
		}
		return nil
	})
	if text := Build(m, time.Now(), ""); strings.Contains(text, "answer yes when it offers\n  Filebase") {
		t.Errorf("node section still sends the user to a service:\n%s", text)
	}
}

func TestPinataSectionAndNotSentGroups(t *testing.T) {
	m, _ := manifest.Open(t.TempDir())
	ok := func() *manifest.Backup {
		return &manifest.Backup{Status: manifest.BackupOK, CAR: "cars/x.car", Source: "x"}
	}
	notSent := func(why string) *manifest.Restore {
		return &manifest.Restore{Status: manifest.RestoreNotSent, Reason: why, Error: "not sent: " + why}
	}
	m.Update(func(m *manifest.Manifest) error {
		node := m.UseDestination("kubo:12D3KooWAbcdefXyZ123", manifest.KindKubo, "http://127.0.0.1:5001")
		fb := m.UseDestination(manifest.KindFilebase, manifest.KindFilebase, "https://rpc.filebase.io")
		pn := m.UseDestination(manifest.KindPinata, manifest.KindPinata, "https://api.pinata.cloud")
		m.Add(&manifest.Pin{CID: "QmOnPinata", State: "pinned", Backup: ok(), Restores: map[string]*manifest.Restore{
			pn.ID: {Status: manifest.RestoreOK}}})
		m.Add(&manifest.Pin{CID: "QmFolder", State: "pinned", Backup: ok(), Restores: map[string]*manifest.Restore{
			pn.ID: notSent(manifest.NotSentNotFile), fb.ID: {Status: manifest.RestoreOK}}})
		m.Add(&manifest.Pin{CID: "QmOddFile", State: "queued", Backup: ok(), Restores: map[string]*manifest.Restore{
			pn.ID: notSent(manifest.NotSentNoProfile), node.ID: {Status: manifest.RestoreOK}}})
		m.Add(&manifest.Pin{CID: "QmBig", State: "pinned", Backup: ok(), Restores: map[string]*manifest.Restore{
			pn.ID: notSent(manifest.NotSentLarge), fb.ID: notSent(manifest.NotSentUserChoice)}})
		m.Add(&manifest.Pin{CID: "QmNoRoom", State: "queued", Backup: ok(), Restores: map[string]*manifest.Restore{
			pn.ID: notSent(manifest.NotSentNoRoom)}})
		return nil
	})
	dc := Destinations(m)
	if len(dc) != 3 || dc[2].Label != "Pinata" || dc[2].OK != 1 || dc[2].NotSent != 4 || dc[2].Failed != 0 || dc[2].NotTried != 0 ||
		dc[1].NotSent != 1 || dc[1].NotTried != 3 {
		t.Fatalf("counts %+v", dc)
	}
	text := Build(m, time.Now(), "")
	for _, s := range []string{
		"Pinned on Pinata:             1 of 5 backed up (4 not sent there)",
		"On a pinning service:         2 of 5 backed up",
		"PINNED ON PINATA (1 of 5)",
		"is in your Pinata account under its original\n  CID, whether this program uploaded it or it was there already, and\n  was read back through your Pinata gateway and checked.",
		"Not sent there (4).",
		"none of them counts\n  as failed",
		"No room left on the free plan (1)",
		"$20 a month for 1 TB",
		"read 9 December 2026",
		"Files over 100 MB (1)",
		"Folders, and other content that is not a single file (1)",
		"which needs a paid",
		"    QmFolder  (pinned on Filebase)",
		"Files made with settings the upload does not offer (1)",
		"Files over 100 MB you chose to keep out (1)",
		"Pinata keeps these files online",
		"ON NO PINNING SERVICE (3)",
		"QmOddFile  (Blockfrost state: queued)  (on your IPFS node)",
		"QmBig  (on disk only)",
		"QmNoRoom  (Blockfrost state: queued)  (on disk only)",
	} {
		// Advice paragraphs are wrapped to the page, so a phrase in one may
		// break across lines.
		if !strings.Contains(text, s) && !strings.Contains(strings.Join(strings.Fields(text), " "), strings.Join(strings.Fields(s), " ")) {
			t.Errorf("missing %q:\n%s", s, text)
		}
	}
	// Not sent is not failed: nothing tells the user to retry them as
	// failures.
	if strings.Contains(text, "Could not be pinned there") {
		t.Errorf("not-sent CIDs reported as failures:\n%s", text)
	}
	// The groups come in a fixed order.
	last := -1
	for _, h := range []string{"No room left", "Files over 100 MB (1)", "Folders, and other", "Files made with settings"} {
		i := strings.Index(text, h)
		if i < last {
			t.Errorf("%q out of order", h)
		}
		last = i
	}
	// With the node advice, the node section still sends the user to a
	// service, since some CIDs are on none.
	if !strings.Contains(text, "answer yes when it offers\n  Filebase") {
		t.Errorf("node advice:\n%s", text)
	}
}

func TestEveryCIDOnSomeServiceCountsAsHosted(t *testing.T) {
	m, _ := manifest.Open(t.TempDir())
	ok := func() *manifest.Backup {
		return &manifest.Backup{Status: manifest.BackupOK, CAR: "cars/x.car", Source: "x"}
	}
	m.Update(func(m *manifest.Manifest) error {
		node := m.UseDestination("kubo:12D3KooWAbcdefXyZ123", manifest.KindKubo, "http://127.0.0.1:5001")
		fb := m.UseDestination(manifest.KindFilebase, manifest.KindFilebase, "https://rpc.filebase.io")
		pn := m.UseDestination(manifest.KindPinata, manifest.KindPinata, "https://api.pinata.cloud")
		m.Add(&manifest.Pin{CID: "QmA", State: "pinned", Backup: ok(), Restores: map[string]*manifest.Restore{
			node.ID: {Status: manifest.RestoreOK}, pn.ID: {Status: manifest.RestoreOK}}})
		m.Add(&manifest.Pin{CID: "QmB", State: "pinned", Backup: ok(), Restores: map[string]*manifest.Restore{
			node.ID: {Status: manifest.RestoreOK}, fb.ID: {Status: manifest.RestoreOK},
			pn.ID: {Status: manifest.RestoreNotSent, Reason: manifest.NotSentNotFile}}})
		return nil
	})
	text := Build(m, time.Now(), "")
	if strings.Contains(text, "ON NO PINNING SERVICE") || strings.Contains(text, "answer yes when it offers\n  Filebase") ||
		!strings.Contains(text, "On a pinning service:         2 of 2 backed up") {
		t.Errorf("every CID is on a service:\n%s", text)
	}
}

func TestFilesHeldBackAfterAWrongCIDAreGroupedWithAdvice(t *testing.T) {
	m, _ := manifest.Open(t.TempDir())
	m.Update(func(m *manifest.Manifest) error {
		pn := m.UseDestination(manifest.KindPinata, manifest.KindPinata, "https://api.pinata.cloud")
		ok := &manifest.Backup{Status: manifest.BackupOK, CAR: "cars/x.car", Source: "x"}
		m.Add(&manifest.Pin{CID: "QmWrong", State: "pinned", Backup: ok, Restores: map[string]*manifest.Restore{
			pn.ID: {Status: manifest.RestoreFailed, Error: "stored under another CID: Pinata answered the upload with \"bafy\" instead of the original CID"}}})
		m.Add(&manifest.Pin{CID: "QmHeldBack", State: "pinned", Backup: ok, Restores: map[string]*manifest.Restore{
			pn.ID: {Status: manifest.RestoreNotSent, Reason: manifest.NotSentProfileStopped, Error: "not sent: held back"}}})
		return nil
	})
	text := Build(m, time.Now(), "")
	for _, s := range []string{
		"Files held back after an upload came back under another CID (1)",
		"Running the program again sends these again.",
		"QmHeldBack",
	} {
		if !strings.Contains(strings.Join(strings.Fields(text), " "), strings.Join(strings.Fields(s), " ")) {
			t.Errorf("missing %q:\n%s", s, text)
		}
	}
	if strings.Contains(text, "Other reasons") {
		t.Errorf("the group fell under other reasons:\n%s", text)
	}
}

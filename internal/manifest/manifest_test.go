package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveAndReopen(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if Exists(dir) {
		t.Fatal("manifest exists before the first save")
	}
	err = m.Update(func(m *Manifest) error {
		m.Add(&Pin{CID: "QmA", State: "pinned", Size: 10})
		m.Add(&Pin{CID: "QmB", State: "failed"})
		m.Get("QmA").Backup = &Backup{Status: BackupOK, CAR: CARPath("QmA")}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName+".tmp")); !os.IsNotExist(err) {
		t.Fatal("temporary file left behind")
	}

	m2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	m2.View(func(m *Manifest) {
		if len(m.Pins) != 2 || m.Get("QmA").Backup.Status != BackupOK || m.Get("QmB") == nil {
			t.Fatalf("reopened manifest: %+v", m.Pins)
		}
	})
}

func TestDamagedManifestIsReported(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, FileName), []byte("{not json"), 0o644)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("err = %v", err)
	}
}

// A version 1 file opens and is saved as the current version, which a
// version 1 program refuses instead of dropping the restore records.
func TestVersionOneOpensAndNewerIsRefused(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, FileName), []byte(`{"version":1,"pins":[{"cid":"QmA","state":"pinned"}]}`), 0o644)
	m, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	err = m.Update(func(m *Manifest) error {
		d := m.UseDestination("kubo:peer", KindKubo, "http://127.0.0.1:5001")
		m.Get("QmA").Restores = map[string]*Restore{d.ID: {Status: RestoreOK}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	m2.View(func(m *Manifest) {
		if m.Version != 3 || m.Destination("kubo:peer") == nil || m.Get("QmA").Restores["kubo:peer"].Status != RestoreOK {
			t.Fatalf("reopened: version %d, %+v", m.Version, m.Destinations)
		}
	})
	os.WriteFile(filepath.Join(dir, FileName), []byte(`{"version":4,"pins":[]}`), 0o644)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "newer version") {
		t.Fatalf("err = %v", err)
	}
}

// A version 2 file, with a Filebase destination and its restore records,
// opens with everything kept and is saved as version 3, with a Pinata
// destination and a not_sent record beside the old ones.
func TestVersionTwoOpensAndSavesAsThree(t *testing.T) {
	dir := t.TempDir()
	v2 := `{"version":2,"destinations":[{"id":"filebase","kind":"filebase","address":"https://rpc.filebase.io"}],` +
		`"pins":[{"cid":"QmA","state":"pinned","backup":{"status":"ok","car":"cars/QmA.car"},` +
		`"restores":{"filebase":{"status":"ok","blocks":3}}}]}`
	os.WriteFile(filepath.Join(dir, FileName), []byte(v2), 0o644)
	m, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	err = m.Update(func(m *Manifest) error {
		d := m.UseDestination(KindPinata, KindPinata, "https://api.pinata.cloud")
		m.Get("QmA").Restores[d.ID] = &Restore{Status: RestoreNotSent, Reason: NotSentNotFile, Error: "a folder"}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, FileName))
	if !strings.Contains(string(b), `"version": 3`) || !strings.Contains(string(b), `"reason": "not_a_file"`) {
		t.Fatalf("saved:\n%s", b)
	}
	m2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	m2.View(func(m *Manifest) {
		p := m.Get("QmA")
		if m.Version != 3 || p.Restores["filebase"].Status != RestoreOK || p.Restores["filebase"].Blocks != 3 ||
			p.Restores[KindPinata].Status != RestoreNotSent || p.Restores[KindPinata].Reason != NotSentNotFile ||
			m.Destination("filebase") == nil || m.Destination(KindPinata).Kind != KindPinata {
			t.Fatalf("reopened: version %d, %+v, %+v", m.Version, p.Restores, m.Destinations)
		}
	})
	if !Hosted(KindPinata) || !Hosted(KindFilebase) || Hosted(KindKubo) {
		t.Fatal("Hosted")
	}
}

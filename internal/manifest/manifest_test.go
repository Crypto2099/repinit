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

// A version 1 file opens and is saved as version 2, which a version 1
// program refuses instead of dropping the restore records.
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
		if m.Version != 2 || m.Destination("kubo:peer") == nil || m.Get("QmA").Restores["kubo:peer"].Status != RestoreOK {
			t.Fatalf("reopened: version %d, %+v", m.Version, m.Destinations)
		}
	})
	os.WriteFile(filepath.Join(dir, FileName), []byte(`{"version":3,"pins":[]}`), 0o644)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "newer version") {
		t.Fatalf("err = %v", err)
	}
}

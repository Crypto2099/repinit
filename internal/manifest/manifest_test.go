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

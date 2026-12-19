package wallet

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/testutil"
)

// A namer writing into a full disk stops, writes nothing more and marks no
// row as unreadable; the next run writes the rest.
func TestTheNamerStopsOnAFullDisk(t *testing.T) {
	noPace(t)
	dag := testutil.NewMemDAG()
	var cs []cid.Cid
	for i := range 3 {
		cs = append(cs, testutil.ImportFile(t, dag, pngBytes(int64(40+i), 400), testutil.KuboDefault))
	}
	gw, rt, _ := testutil.NewFakeIPFS(t, dag, nil)
	dir := filepath.Join(t.TempDir(), "work")
	in := targetsOf(t, cs)
	var calls atomic.Int64
	old := createTemp
	createTemp = func(dir, pattern string) (tempFile, error) {
		calls.Add(1)
		return fullFile{name: filepath.Join(dir, "never-written")}, nil
	}
	out, code := runBk(t, dir, "-in", in, "-gateways", gw, "-router", rt)
	createTemp = old
	if code == 0 || !strings.Contains(out, fsutil.ErrDiskFull.Error()) {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("%d files started after the disk filled, want 1", n)
	}
	for _, name := range []string{indexName, reportName} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			t.Errorf("%s was written", name)
		}
	}
	// The next run, with room, names everything.
	if out, code := runBk(t, dir, "-in", in, "-gateways", gw, "-router", rt); code != 0 {
		t.Fatal(out)
	}
	for _, r := range readCSV(t, filepath.Join(dir, indexName)) {
		if r["status"] != stSaved {
			t.Errorf("row %v", r)
		}
	}
}

type fullFile struct{ name string }

func (f fullFile) Write([]byte) (int, error) {
	return 0, &os.PathError{Op: "write", Path: f.name, Err: syscall.ENOSPC}
}
func (f fullFile) Close() error { return nil }
func (f fullFile) Name() string { return f.name }

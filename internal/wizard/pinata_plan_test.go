package wizard

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/restore"
	"github.com/crypto2099/repinit/internal/testutil"
)

// The plan sorts each file as the upload would: files no Pinata setting
// reproduces are not counted as uploads, and nothing is promised that is
// not sent.
func TestPinataPlanCountsOnlyWhatTheUploadTakes(t *testing.T) {
	d := testutil.NewMemDAG()
	files := map[string][]byte{}
	var pins []map[string]any
	for i := range 2 {
		data := testutil.RandomBytes(int64(70+i), 600_000)
		// CIDv1 without raw leaves: none of Pinata's settings makes it.
		c := testutil.ImportFile(t, d, data, testutil.Params{CIDv1: true, ChunkSize: 256 << 10, MaxLinks: 174}).String()
		files[c] = data
		pins = append(pins, map[string]any{"ipfs_hash": c, "size": strconv.Itoa(len(data)), "state": "pinned", "time_created": 1, "time_pinned": 2, "filecoin": false})
	}
	bf := fakeBlockfrost(t, pins, files)
	fp := testutil.NewFakePinata(t, pinataJWT)
	out := runNew(t, pinataOpts(t.TempDir(), bf.URL, fp), secretID+"\ny\n"+pinataJWT+"\n\n\n")
	for _, s := range []string{
		"Looking through 2 backed-up files to see which Pinata's upload can take...",
		"2 were made with settings Pinata's upload does not offer",
		"0 files, 0 bytes in all, can be uploaded.",
		"Go on? Nothing is uploaded, and the report lists why each file was not sent.",
		"not sent    ",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, "Upload 2 files") || fp.CallCount("upload") != 0 {
		t.Errorf("%d uploads:\n%s", fp.CallCount("upload"), out)
	}
}

// When the free plan cannot take every file, files go one at a time, so
// they go strictly in order; otherwise the usual number of workers runs.
func TestPinataPlanUsesOneWorkerWhenNotEverythingFits(t *testing.T) {
	opt := Options{Concurrency: 4}
	for _, tc := range []struct {
		free      bool
		send, fit int
		want      int
	}{
		{true, 10, 5, 1},
		{true, 10, 10, 4},
		{false, 10, 5, 4},
	} {
		p := &pinataPlan{free: tc.free, send: tc.send, fit: tc.fit, opt: opt}
		if got := p.workers(); got != tc.want {
			t.Errorf("%+v: %d workers", tc, got)
		}
	}
}

// addLargeFolder backs up a folder holding over 100 MB, made of zeros so
// its blocks repeat and the backup stays small.
func addLargeFolder(t *testing.T, dir string) string {
	d := testutil.NewMemDAG()
	root := testutil.ImportDir(t, d, map[string][]byte{"big.bin": make([]byte, restore.LargeFile+1)})
	c := root.String()
	m, err := manifest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rel := manifest.CARPath(c)
	car := testutil.CAR(t, d, root)
	if err := os.WriteFile(m.AbsPath(rel), car, 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := carfile.VerifyFile(m.AbsPath(rel), root)
	if err != nil {
		t.Fatal(err)
	}
	m.Update(func(m *manifest.Manifest) error {
		m.Add(&manifest.Pin{CID: c, State: "pinned", Backup: &manifest.Backup{
			Status: manifest.BackupOK, CAR: rel, CARSize: int64(len(car)), Blocks: st.Blocks, Bytes: st.Bytes, Source: "test", VerifiedAt: time.Now()}})
		return nil
	})
	return c
}

// recordPinned records c as pinned at a destination by an earlier run.
func recordPinned(t *testing.T, dir, c, dest string) {
	m, err := manifest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	m.Update(func(m *manifest.Manifest) error {
		p := m.Get(c)
		if p.Restores == nil {
			p.Restores = map[string]*manifest.Restore{}
		}
		p.Restores[dest] = &manifest.Restore{Status: manifest.RestoreOK, VerifiedAt: time.Now(), UpdatedAt: time.Now()}
		return nil
	})
}

func restoreOf(t *testing.T, dir, c, dest string) *manifest.Restore {
	m, err := manifest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var r *manifest.Restore
	m.View(func(m *manifest.Manifest) { r = m.Get(c).Restores[dest] })
	return r
}

// A folder over 100 MB is listed as a folder, and the answer no says that
// what an earlier run pinned on Filebase stays pinned there.
func TestLargeFilesQuestionNamesFoldersAndEarlierPins(t *testing.T) {
	bf := twoFiles(t)
	fb := fakeFilebase(t)
	dir := t.TempDir()
	backedUpFolder(t, dir, bf)
	big := addLargeBackup(t, dir)
	folder := addLargeFolder(t, dir)
	recordPinned(t, dir, big, manifest.KindFilebase)
	// Enter for the saved list; Enter (no) to the large files on Filebase;
	// yes to Filebase; the token; Enter to pin.
	opt := Options{Dir: dir, Kubo: "none", Pinata: "none", BlockfrostURL: bf.URL, FilebaseURL: fb.URL()}
	out := run(t, opt, "\n\ny\n"+fbToken+"\n\n")
	for _, s := range []string{
		"2 of your backed-up files or folders are over 100 MB:",
		folder + "  100.0 MB  (folder)",
		"The 1 an earlier run pinned on Filebase stay pinned there and are only",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	r := restoreOf(t, dir, folder, manifest.KindFilebase)
	if r == nil || r.Status != manifest.RestoreNotSent || !strings.Contains(r.Error, "keep this folder") {
		t.Errorf("folder recorded %+v", r)
	}
}

// With -reverify, a large file left out of Filebase that an earlier run
// pinned there is still asked about, and recorded as lost when Filebase
// no longer has it.
func TestReverifyStillAsksAboutAPinLeftOut(t *testing.T) {
	bf := twoFiles(t)
	fb := fakeFilebase(t)
	dir := t.TempDir()
	backedUpFolder(t, dir, bf)
	big := addLargeBackup(t, dir)
	recordPinned(t, dir, big, manifest.KindFilebase)
	opt := Options{Dir: dir, Kubo: "none", Pinata: "none", BlockfrostURL: bf.URL, FilebaseURL: fb.URL(), Reverify: true}
	// The project ID, for the backups checked again; Enter (no) to the
	// large file on Filebase; yes to Filebase; the token; Enter to pin.
	out := run(t, opt, secretID+"\n\ny\n"+fbToken+"\n\n")
	for _, s := range []string{
		"Checking that the 1 files pinned on Filebase by an earlier run are still there.",
		"1 is no longer pinned there.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	if r := restoreOf(t, dir, big, manifest.KindFilebase); r == nil || r.Status == manifest.RestoreOK {
		t.Errorf("still recorded as pinned after a -reverify run, though Filebase no longer has it: %+v", r)
	}
	fb.Mu.Lock()
	defer fb.Mu.Unlock()
	if len(fb.Imports) != 2 {
		t.Errorf("%d imports; the large file is not sent", len(fb.Imports))
	}
}

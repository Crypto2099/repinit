package wizard

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/report"
	"github.com/crypto2099/repinit/internal/restore"
	"github.com/crypto2099/repinit/internal/testutil"
)

// pinataJWT is shaped like a Pinata key's JWT.
var pinataJWT = func() string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		enc([]byte(`{"userInformation":{"id":"wizard-test-user-id-12345678","email":"wizard@example.com"}}`)) + "." +
		enc([]byte("a wizard test signature, not a real one"))
}()

// noPinataSecret fails if the JWT or any part of it is in out or in a file
// under dir.
func noPinataSecret(t *testing.T, dir, out string) {
	t.Helper()
	for _, s := range append(strings.Split(pinataJWT, "."), pinataJWT, "wizard@example.com", "wizard-test-user-id-12345678") {
		if strings.Contains(out, s) {
			t.Errorf("the screen shows %q", s)
		}
		noSecretIn(t, dir, s)
	}
}

func pinataOpts(dir string, bf string, fp *testutil.FakePinata) Options {
	return Options{Dir: dir, Kubo: "none", Filebase: "none", BlockfrostURL: bf, PinataURL: fp.URL()}
}

func TestWizardPinsOnPinata(t *testing.T) {
	bf := twoFiles(t)
	fp := testutil.NewFakePinata(t, pinataJWT)
	dir := t.TempDir()
	// The project ID; yes to Pinata; the JWT; Enter for the free plan;
	// Enter to upload.
	out := runNew(t, pinataOpts(dir, bf.URL, fp), secretID+"\ny\n"+pinataJWT+"\n\n\n")
	for _, s := range []string{
		"Step 7 of 7: pinning on Pinata (optional)",
		pinataConsole,
		"Files, read\n     and write; Gateways, read.",
		"Pinata accepted the key.",
		"Files are read back through your gateway at " + fp.URL(),
		"Is your Pinata account on the free plan? [Y/n]",
		"Your Pinata account holds 0 files, 0 bytes, now.",
		"2 files, ",
		"All of them fit in the free plan's 500 files and 1 GB.",
		"monthly gateway bandwidth and requests",
		"Upload 2 files to Pinata and check them? [Y/n]",
		"pinned      ",
		"Pinned on Pinata and checked: 2 of 2.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	if fp.CallCount("upload") != 2 || fp.CallCount("gateway") != 2 {
		t.Errorf("%d uploads, %d reads", fp.CallCount("upload"), fp.CallCount("gateway"))
	}
	fp.Mu.Lock()
	if fp.JWTAtGateway {
		t.Error("the JWT went to the gateway")
	}
	fp.Mu.Unlock()
	rep, _ := os.ReadFile(filepath.Join(dir, report.FileName))
	if !strings.Contains(string(rep), "PINNED ON PINATA (2 of 2)") {
		t.Errorf("report:\n%s", rep)
	}
	noPinataSecret(t, dir, out)

	// A later run offers Pinata by default, checks the earlier pins and
	// sends nothing again.
	out = run(t, pinataOpts(dir, bf.URL, fp), "\n\n"+pinataJWT+"\n\n")
	for _, s := range []string{
		"An earlier run pinned your backed-up files on Pinata.",
		"Pin your backups on Pinata? [Y/n]",
		"Checking that the 2 files pinned on Pinata by an earlier run are still there.",
		"All 2 are still pinned on Pinata.",
		"Pinned on Pinata and checked: 2 of 2.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("second run: missing %q:\n%s", s, out)
		}
	}
	if fp.CallCount("upload") != 2 {
		t.Errorf("%d uploads; the second run should send nothing", fp.CallCount("upload"))
	}
	noPinataSecret(t, dir, out)
}

func TestWizardPinataCanBeSkipped(t *testing.T) {
	bf := twoFiles(t)
	fp := testutil.NewFakePinata(t, pinataJWT)
	// No to Pinata.
	out := runNew(t, pinataOpts(t.TempDir(), bf.URL, fp), secretID+"\nn\n")
	if !strings.Contains(out, "Pin your backups on Pinata? [y/N]") || !strings.Contains(out, "Not using Pinata.") {
		t.Errorf("output:\n%s", out)
	}
	// Yes, then Enter at the key.
	out = runNew(t, pinataOpts(t.TempDir(), bf.URL, fp), secretID+"\ny\n\n")
	if !strings.Contains(out, "Pinata JWT (or press Enter to skip)") || !strings.Contains(out, "Not using Pinata.") {
		t.Errorf("output:\n%s", out)
	}
	// -pinata none.
	opt := pinataOpts(t.TempDir(), bf.URL, fp)
	opt.Pinata = "none"
	out = runNew(t, opt, secretID+"\n")
	if !strings.Contains(out, "Not using Pinata.") || strings.Contains(out, "Pin your backups on Pinata?") {
		t.Errorf("output:\n%s", out)
	}
	if n := len(fp.Calls); n != 0 {
		t.Errorf("%d requests to Pinata", n)
	}
}

func TestWizardPinataRefusesPastesThatAreNotItsKey(t *testing.T) {
	bf := twoFiles(t)
	fp := testutil.NewFakePinata(t, pinataJWT)
	dir := t.TempDir()
	apiKey := "0123456789abcdef0123"
	// The project ID again by mistake; an API key instead of the JWT; a
	// made-up JWT that Pinata refuses.
	out := runNew(t, pinataOpts(dir, bf.URL, fp), secretID+"\ny\n"+secretID+"\n"+apiKey+"\nabc.def.ghi\n")
	for _, s := range []string{
		"That looks like your Blockfrost project ID, not a Pinata key, so it was\nnot sent anywhere.",
		"That looks like the API key Pinata shows beside the JWT, so it was not\nsent anywhere.",
		"Pinata did not accept that key.",
		"Pinata said: not authenticated",
		"Not using Pinata.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	// Only the made-up JWT reached Pinata.
	if n := len(fp.Calls); n != 1 {
		t.Errorf("%d requests to Pinata", n)
	}
	noSecretIn(t, dir, secretID)
	noSecretIn(t, dir, apiKey)
	if strings.Contains(out, apiKey) {
		t.Error("the pasted key reached the screen")
	}
}

func TestWizardPinataKeyWithoutGatewayReadAsksForAnother(t *testing.T) {
	bf := twoFiles(t)
	fp := testutil.NewFakePinata(t, pinataJWT)
	fp.NoGatewayScope = true
	// The JWT; then Enter at the key prompt to skip.
	out := runNew(t, pinataOpts(t.TempDir(), bf.URL, fp), secretID+"\ny\n"+pinataJWT+"\n\n")
	if !strings.Contains(out, "That key cannot read your Pinata gateways.") || !strings.Contains(out, "Not using Pinata.") ||
		fp.CallCount("upload") != 0 {
		t.Errorf("output:\n%s", out)
	}
}

func TestWizardPinataWithNoGatewayLooksAgain(t *testing.T) {
	bf := twoFiles(t)
	fp := testutil.NewFakePinata(t, pinataJWT)
	fp.Domains = nil
	in := &steps{lines: []string{"1", secretID, "y", pinataJWT, "y", "", ""}, before: map[int]func(){
		// The user makes a gateway before looking again.
		4: func() { fp.Mu.Lock(); fp.Domains = []string{"made-just-now-42"}; fp.Mu.Unlock() },
	}}
	out := runFrom(t, pinataOpts(t.TempDir(), bf.URL, fp), in)
	for _, s := range []string{
		"Your Pinata account has no dedicated gateway.",
		"Look again? [Y/n]",
		"Pinned on Pinata and checked: 2 of 2.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}

	// Answering no skips Pinata.
	fp2 := testutil.NewFakePinata(t, pinataJWT)
	fp2.Domains = nil
	out = runNew(t, pinataOpts(t.TempDir(), bf.URL, fp2), secretID+"\ny\n"+pinataJWT+"\nn\n")
	if !strings.Contains(out, "Not using Pinata.") || fp2.CallCount("upload") != 0 {
		t.Errorf("output:\n%s", out)
	}
}

func TestWizardPinataFreePlanSendsOnlyWhatFits(t *testing.T) {
	bf := twoFiles(t)
	fp := testutil.NewFakePinata(t, pinataJWT)
	fp.Mu.Lock()
	for i := range restore.PinataFreeFiles - 1 {
		fp.Files = append(fp.Files, testutil.PinataFile{ID: fmt.Sprintf("0000aaaa-%08d", i), Name: "old", Size: 100})
	}
	fp.Mu.Unlock()
	dir := t.TempDir()
	out := runNew(t, pinataOpts(dir, bf.URL, fp), secretID+"\ny\n"+pinataJWT+"\n\n\n")
	for _, s := range []string{
		"Your Pinata account holds 499 files, 49.9 kB, now.",
		"Only 1 of them",
		"Only what fits is sent, files\nBlockfrost lists as pinned first.",
		"Picnic is $20 a month for 1 TB and 5 million\nfiles (Pinata's pricing page, read 9 December 2026).",
		"Upload 1 file to Pinata and check it? [Y/n]",
		"not sent    ",
		"Pinned on Pinata and checked: 1 of 2.",
		"Not sent there: 1.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, "NOT PINNED") {
		t.Errorf("a file not sent is shown as a failure:\n%s", out)
	}
	rep, _ := os.ReadFile(filepath.Join(dir, report.FileName))
	if !strings.Contains(string(rep), "No room left on the free plan (1)") {
		t.Errorf("report:\n%s", rep)
	}
	fp.Mu.Lock()
	defer fp.Mu.Unlock()
	if len(fp.Files) != restore.PinataFreeFiles {
		t.Errorf("the account holds %d files", len(fp.Files))
	}
}

func TestWizardPaidPinataNamesWhatThePlanIncludes(t *testing.T) {
	bf := twoFiles(t)
	fp := testutil.NewFakePinata(t, pinataJWT)
	// No to the free plan.
	out := runNew(t, pinataOpts(t.TempDir(), bf.URL, fp), secretID+"\ny\n"+pinataJWT+"\nn\n\n")
	for _, s := range []string{
		"Picnic, Pinata's smallest paid plan, includes 1 TB of storage",
		"$0.07 per GB stored",
		"Pinned on Pinata and checked: 2 of 2.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, "Type yes to go ahead") {
		t.Errorf("asked for a typed yes for a small run:\n%s", out)
	}
}

// addLargeBackup adds a backed-up file of LargeFile+1 bytes to the folder.
func addLargeBackup(t *testing.T, dir string) string {
	d := testutil.NewMemDAG()
	root := testutil.ImportFile(t, d, make([]byte, restore.LargeFile+1), testutil.KuboDefault)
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
	err = m.Update(func(m *manifest.Manifest) error {
		m.Add(&manifest.Pin{CID: c, State: "pinned", Size: restore.LargeFile + 1, Backup: &manifest.Backup{
			Status: manifest.BackupOK, CAR: rel, CARSize: int64(len(car)), Blocks: st.Blocks, Bytes: st.Bytes, Source: "test", VerifiedAt: time.Now()}})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestWizardAsksAboutFilesOver100MB(t *testing.T) {
	bf := twoFiles(t)
	fb := fakeFilebase(t)
	fp := testutil.NewFakePinata(t, pinataJWT)
	dir := t.TempDir()
	backedUpFolder(t, dir, bf)
	big := addLargeBackup(t, dir)

	// Enter for the saved list; Enter (no) to the large file on Filebase;
	// yes to Filebase; the token; Enter to pin; then Pinata gets no
	// answer and is skipped.
	opt := Options{Dir: dir, Kubo: "none", BlockfrostURL: bf.URL, FilebaseURL: fb.URL(), PinataURL: fp.URL()}
	out := run(t, opt, "\n\ny\n"+fbToken+"\n\n")
	for _, s := range []string{
		"Files over 100 MB",
		"One of your backed-up files is over 100 MB:",
		big + "  100.0 MB",
		"recommendation is to keep them in the backup folder only",
		"This version of the program never sends files over 100 MB to Pinata.",
		"If you pin your files on Filebase, pin these there too? [y/N]",
		"They stay in the backup folder only",
		"Pin 2 backed-up files on Filebase? [Y/n]",
		"not sent    " + big,
		"Pinned on Filebase and checked: 2 of 3.",
		"Not sent there: 1.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	// The list comes once, before the first pinning service.
	if strings.Count(out, big+"  100.0 MB") != 1 || strings.Index(out, "Files over 100 MB") > strings.Index(out, "Step 6 of 7") {
		t.Errorf("large files listed out of place:\n%s", out)
	}
	fb.Mu.Lock()
	imports := len(fb.Imports)
	fb.Mu.Unlock()
	if imports != 2 {
		t.Errorf("%d imports", imports)
	}
	rep, _ := os.ReadFile(filepath.Join(dir, report.FileName))
	if !strings.Contains(string(rep), "Files over 100 MB you chose to keep out (1)") {
		t.Errorf("report:\n%s", rep)
	}
}

func TestWizardDoesNotAskAboutLargeFilesWithoutServices(t *testing.T) {
	bf := twoFiles(t)
	dir := t.TempDir()
	backedUpFolder(t, dir, bf)
	addLargeBackup(t, dir)
	out := run(t, Options{Dir: dir, Kubo: "none", Filebase: "none", Pinata: "none", BlockfrostURL: bf.URL}, "1\n\n")
	if strings.Contains(out, "Files over 100 MB") {
		t.Errorf("output:\n%s", out)
	}
}

func TestPinataPaidPlanPastPicnicAsksForATypedYes(t *testing.T) {
	bf := twoFiles(t)
	dir := t.TempDir()
	backedUpFolder(t, dir, bf)
	m, err := manifest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		answer string
		ok     bool
	}{{"y\n", false}, {"\n", false}, {"yes\n", true}, {"YES\n", true}} {
		var out strings.Builder
		u := NewTestUI(strings.NewReader(tc.answer), &out)
		p := &pinataPlan{ctx: context.Background(), dest: restore.NewPinata(nil, ""), acct: restore.PinataAccount{Files: picnicFiles, Complete: true}}
		ok, _ := p.room(u, m)
		if ok != tc.ok || !strings.Contains(out.String(), "past what Picnic includes") || !strings.Contains(out.String(), "Type yes to go ahead") {
			t.Errorf("%q: %v\n%s", tc.answer, ok, out.String())
		}
	}
}

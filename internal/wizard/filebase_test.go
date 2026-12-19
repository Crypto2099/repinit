package wizard

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/crypto2099/repinit/internal/report"
	"github.com/crypto2099/repinit/internal/testutil"
)

const fbToken = "RmlsZWJhc2VXaXphcmRUZXN0VG9rZW4="

func fakeFilebase(t *testing.T) *testutil.FakeKubo {
	n := testutil.NewFakeKubo(t)
	n.Filebase = true
	n.Password = fbToken
	return n
}

// noSecretIn fails the test if any file under dir holds s.
func noSecretIn(t *testing.T, dir, s string) {
	t.Helper()
	filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		if b, _ := os.ReadFile(p); bytes.Contains(b, []byte(s)) {
			t.Errorf("%s contains a secret", p)
		}
		return nil
	})
}

func TestWizardPinsOnFilebase(t *testing.T) {
	bf := twoFiles(t)
	fb := fakeFilebase(t)
	dir := t.TempDir()
	// The project ID; yes to Filebase; a wrong token, the right one; Enter
	// to pin.
	in := secretID + "\ny\nnot-the-token\n" + fbToken + "\n\n"
	out := runNew(t, Options{Dir: dir, Kubo: "none", BlockfrostURL: bf.URL, FilebaseURL: fb.URL()}, in)
	for _, s := range []string{
		"Step 6 of 7: pinning on Filebase (optional)",
		filebaseConsole,
		"Filebase did not accept that token.",
		"Filebase said: api key does not exist",
		"Filebase accepted the token.",
		"Pin 2 backed-up files on Filebase? [Y/n]",
		"pinned      ",
		"Pinned on Filebase and checked: 2 of 2.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	fb.Mu.Lock()
	if len(fb.Imports) != 2 || fb.BlockGets == 0 {
		t.Errorf("%d imports, %d block reads", len(fb.Imports), fb.BlockGets)
	}
	fb.Mu.Unlock()
	rep, _ := os.ReadFile(filepath.Join(dir, report.FileName))
	if !strings.Contains(string(rep), "PINNED ON FILEBASE (2 of 2)") {
		t.Errorf("report:\n%s", rep)
	}
	if strings.Contains(out, fbToken) {
		t.Error("the token reached the screen")
	}
	noSecretIn(t, dir, fbToken)

	// A later run offers Filebase by default, checks the earlier pins and
	// sends nothing again: Enter for the saved list, Enter for Filebase.
	out = run(t, Options{Dir: dir, Kubo: "none", BlockfrostURL: bf.URL, FilebaseURL: fb.URL()}, "\n\n"+fbToken+"\n")
	for _, s := range []string{
		"An earlier run pinned your backed-up files on Filebase.",
		"Pin your backups on Filebase? [Y/n]",
		"Checking that the 2 files pinned on Filebase by an earlier run are still there.",
		"All 2 are still pinned on Filebase.",
		"Pinned on Filebase and checked: 2 of 2.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("second run: missing %q:\n%s", s, out)
		}
	}
	fb.Mu.Lock()
	if len(fb.Imports) != 2 {
		t.Errorf("%d imports; the second run should send nothing", len(fb.Imports))
	}
	fb.Mu.Unlock()
}

func TestWizardFilebaseRefusesAProjectIDAsAToken(t *testing.T) {
	bf := twoFiles(t)
	fb := fakeFilebase(t)
	dir := t.TempDir()
	// The project ID; yes to Filebase; the project ID again by mistake;
	// Enter to skip.
	out := runNew(t, Options{Dir: dir, Kubo: "none", BlockfrostURL: bf.URL, FilebaseURL: fb.URL()}, secretID+"\ny\n"+secretID+"\n\n")
	if !strings.Contains(out, "That looks like your Blockfrost project ID, not a Filebase token") ||
		!strings.Contains(out, "Not using Filebase.") {
		t.Errorf("output:\n%s", out)
	}
	if strings.Contains(out, "Pinned on Filebase") {
		t.Errorf("reports Filebase pins:\n%s", out)
	}
	fb.Mu.Lock()
	if len(fb.Imports) != 0 {
		t.Errorf("%d imports", len(fb.Imports))
	}
	fb.Mu.Unlock()
	noSecretIn(t, dir, secretID)
}

func TestWizardFilebaseNoneSkipsTheStep(t *testing.T) {
	bf := twoFiles(t)
	out := runNew(t, Options{Dir: t.TempDir(), Kubo: "none", Filebase: "none", BlockfrostURL: bf.URL}, secretID+"\n")
	if !strings.Contains(out, "Not using Filebase.") || strings.Contains(out, "Pin your backups on Filebase?") {
		t.Errorf("output:\n%s", out)
	}
}

func TestWizardFilebaseUnreachableLeavesANote(t *testing.T) {
	bf := twoFiles(t)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	dir := t.TempDir()
	out := runNew(t, Options{Dir: dir, Kubo: "none", BlockfrostURL: bf.URL, FilebaseURL: gone.URL}, secretID+"\ny\n"+fbToken+"\n")
	for _, s := range []string{
		"Could not use Filebase: cannot connect to Filebase at " + gone.URL,
		"Nothing was pinned on Filebase: cannot connect to Filebase",
		"Run the program again to pin your files there.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	rep, _ := os.ReadFile(filepath.Join(dir, report.FileName))
	if !strings.Contains(string(rep), "THE RUN STOPPED EARLY") {
		t.Errorf("report:\n%s", rep)
	}
	noSecretIn(t, dir, fbToken)
}

func TestFilebaseRoomWarnsPastTheFreePlan(t *testing.T) {
	var out bytes.Buffer
	u := NewTestUI(strings.NewReader("n\n"), &out)
	if ok, err := filebaseRoom(u, counts{todo: 91, todoBytes: 8_000_000}); !ok || err != nil || out.Len() != 0 {
		t.Fatalf("warned for a small project: %v %v %q", ok, err, out.String())
	}
	if ok, _ := filebaseRoom(u, counts{todo: 450, pinned: 51, todoBytes: 1000}); ok {
		t.Fatal("went ahead after the user said no")
	}
	if !strings.Contains(out.String(), "free plan holds up to 500 files and 5 GB") ||
		!strings.Contains(out.String(), "With the 51 files pinned there already, this makes 501 files") {
		t.Errorf("output %q", out.String())
	}
	// Bytes already pinned count toward the limit.
	out.Reset()
	u = NewTestUI(strings.NewReader("\n"), &out)
	if ok, _ := filebaseRoom(u, counts{todo: 10, pinned: 10, todoBytes: 2_000_000_000, pinnedBytes: 4_000_000_000}); !ok || !strings.Contains(out.String(), "5 GB") {
		t.Errorf("size warning: %v %q", ok, out.String())
	}
}

// Interrupting step 5 ends the run: step 6 is not offered, and the report
// says the run was interrupted.
func TestWizardInterruptInStepFiveEndsTheRun(t *testing.T) {
	bf := twoFiles(t)
	dir := t.TempDir()
	backedUpFolder(t, dir, bf)
	node := testutil.NewFakeKubo(t)
	fb := fakeFilebase(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	node.Hook = func(path string) {
		if path == "/api/v0/dag/import" {
			cancel()
		}
	}
	var out bytes.Buffer
	// Enter for the saved list, Enter to pin on the node, then yes and the
	// token in case step 6 were wrongly offered.
	in := strings.NewReader("\n\ny\n" + fbToken + "\n\n")
	err := Run(ctx, NewTestUI(in, &out), Options{Dir: dir, Kubo: node.URL(), Gateways: []string{}, Concurrency: 1,
		BlockfrostURL: bf.URL, FilebaseURL: fb.URL(), Version: "test"})
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "Step 6 of 7") || !strings.Contains(out.String(), "The run was interrupted") {
		t.Errorf("output:\n%s", out.String())
	}
	fb.Mu.Lock()
	if len(fb.Imports) != 0 {
		t.Errorf("%d imports on Filebase after an interrupt", len(fb.Imports))
	}
	fb.Mu.Unlock()
}

// Something other than an IPFS project ID pasted at step 2, such as a
// Filebase token, is never sent to Blockfrost.
func TestWizardSendsOnlyAnIPFSProjectIDToBlockfrost(t *testing.T) {
	bf := twoFiles(t)
	inner := bf.Config.Handler
	var mu sync.Mutex
	var seen []string
	bf.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("project_id"))
		mu.Unlock()
		inner.ServeHTTP(w, r)
	})
	out := runNew(t, Options{Dir: t.TempDir(), Kubo: "none", Filebase: "none", BlockfrostURL: bf.URL}, fbToken+"\n"+secretID+"\n")
	if !strings.Contains(out, "That is not a Blockfrost IPFS project ID") || !strings.Contains(out, "Backed up and checked: 2 of 2") {
		t.Errorf("output:\n%s", out)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, id := range seen {
		if id == fbToken {
			t.Fatal("the Filebase token was sent to Blockfrost")
		}
	}
}

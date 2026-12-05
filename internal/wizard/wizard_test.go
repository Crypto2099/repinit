package wizard

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/report"
	"github.com/crypto2099/repinit/internal/testutil"
)

const secretID = "ipfsSECRETsecretSECRETsecret01234567"

// fakeBlockfrost serves a pin list and file bytes.
func fakeBlockfrost(t *testing.T, pins []map[string]any, files map[string][]byte) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("project_id") != secretID {
			w.WriteHeader(403)
			w.Write([]byte(`{"status_code":403,"error":"Forbidden","message":"Invalid project token."}`))
			return
		}
		switch {
		case r.URL.Path == "/ipfs/pin/list":
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			out := []map[string]any{}
			if page == 1 {
				out = pins
			}
			json.NewEncoder(w).Encode(out)
		case strings.HasPrefix(r.URL.Path, "/ipfs/gateway/"):
			b, ok := files[strings.TrimPrefix(r.URL.Path, "/ipfs/gateway/")]
			if !ok {
				w.WriteHeader(404)
				return
			}
			w.Write(b)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestWizardBacksUpAndNeverWritesTheProjectID(t *testing.T) {
	d := testutil.NewMemDAG()
	files := map[string][]byte{}
	var pins []map[string]any
	for i, size := range []int{100, 500_000} {
		data := testutil.RandomBytes(int64(i), size)
		c := testutil.ImportFile(t, d, data, testutil.KuboDefault).String()
		files[c] = data
		pins = append(pins, map[string]any{"ipfs_hash": c, "size": strconv.Itoa(size), "state": "pinned", "time_created": 1, "time_pinned": 2, "filecoin": false})
	}
	pins = append(pins, map[string]any{"ipfs_hash": "QmFailedPinFailedPinFailedPinFailedPinFailedPi", "size": "0", "state": "failed", "time_created": 1, "time_pinned": 0, "filecoin": false})
	bf := fakeBlockfrost(t, pins, files)

	dir := t.TempDir()
	var out bytes.Buffer
	// A wrong ID first, then the right one.
	in := strings.NewReader("ipfsWRONGwrongWRONGwrong0123456789ab\n" + secretID + "\n")
	err := Run(context.Background(), NewTestUI(in, &out), Options{
		Dir: dir, Kubo: "none", Gateways: []string{}, Concurrency: 2,
		BlockfrostURL: bf.URL, Version: "test",
	})
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if testing.Verbose() {
		t.Log("\n" + out.String())
	}
	if !strings.Contains(out.String(), "did not accept that project ID") {
		t.Errorf("wrong ID not reported:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Backed up and checked: 2 of 3") {
		t.Errorf("summary missing:\n%s", out.String())
	}

	rep, err := os.ReadFile(filepath.Join(dir, report.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rep), "NOT PINNED AT BLOCKFROST, AND NOT BACKED UP (1)") {
		t.Errorf("report does not account for the failed pin:\n%s", rep)
	}
	if strings.Contains(string(rep), "AT RISK") {
		t.Errorf("a pin Blockfrost never pinned was reported at risk:\n%s", rep)
	}

	// Invariant: no secret in any file in the working folder.
	filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, _ := os.ReadFile(p)
		if bytes.Contains(b, []byte(secretID)) || bytes.Contains(b, []byte("ipfsWRONG")) {
			t.Errorf("%s contains the project ID", p)
		}
		return nil
	})
	if strings.Contains(out.String(), secretID) {
		t.Error("the project ID was echoed to the screen")
	}

	m, _ := manifest.Open(dir)
	c := report.Tally(m)
	if c.BackedUp != 2 || c.NotFound != 1 || c.AtRisk != 0 {
		t.Errorf("tally %+v", c)
	}
}

// twoFiles is a Blockfrost project with two pinned files.
func twoFiles(t *testing.T) *httptest.Server {
	d := testutil.NewMemDAG()
	files := map[string][]byte{}
	var pins []map[string]any
	for i, size := range []int{100, 500_000} {
		data := testutil.RandomBytes(int64(10+i), size)
		c := testutil.ImportFile(t, d, data, testutil.KuboDefault).String()
		files[c] = data
		pins = append(pins, map[string]any{"ipfs_hash": c, "size": strconv.Itoa(size), "state": "pinned", "time_created": 1, "time_pinned": 2, "filecoin": false})
	}
	return fakeBlockfrost(t, pins, files)
}

func run(t *testing.T, opt Options, input string) string {
	t.Helper()
	var out bytes.Buffer
	if opt.Version == "" {
		opt.Version = "test"
	}
	if opt.Concurrency == 0 {
		opt.Concurrency = 2
	}
	if opt.Gateways == nil {
		opt.Gateways = []string{}
	}
	err := Run(context.Background(), NewTestUI(strings.NewReader(input), &out), opt)
	if testing.Verbose() {
		t.Log("\n" + out.String())
	}
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	return out.String()
}

func TestWizardPinsBackupsOnTheNodeGiven(t *testing.T) {
	bf := twoFiles(t)
	node := testutil.NewFakeKubo(t)
	dir := t.TempDir()
	// The project ID, then Enter to pin.
	out := run(t, Options{Dir: dir, Kubo: node.URL(), BlockfrostURL: bf.URL}, secretID+"\n\n")
	for _, s := range []string{
		"Connected to IPFS node at " + node.URL(),
		"Pin 2 backed-up files on this node?",
		"only while it is running and can be reached from the internet",
		"Pinned on your IPFS node and checked: 2 of 2.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	node.Mu.Lock()
	if len(node.Imports) != 2 || node.Offline != 2 {
		t.Errorf("%d imports, %d offline exports", len(node.Imports), node.Offline)
	}
	node.Mu.Unlock()
	rep, _ := os.ReadFile(filepath.Join(dir, report.FileName))
	if !strings.Contains(string(rep), "PINNED ON YOUR IPFS NODE (2 of 2)") {
		t.Errorf("report:\n%s", rep)
	}
}

// After Blockfrost closes, a folder with a finished backup must still be
// usable: Enter skips the project ID, and the node found on this computer
// gets the files from the backup folder.
func TestWizardSkipsBlockfrostAndFindsTheLocalNode(t *testing.T) {
	bf := twoFiles(t)
	dir := t.TempDir()
	run(t, Options{Dir: dir, Kubo: "none", BlockfrostURL: bf.URL}, secretID+"\n")
	bf.Close()

	node := testutil.NewFakeKubo(t)
	// Enter for the project ID, Enter to use the node, Enter to pin.
	out := run(t, Options{Dir: dir, LocalNode: node.URL(), BlockfrostURL: bf.URL}, "\n\n\n")
	for _, s := range []string{
		"press Enter without typing anything",
		"Using the list saved on",
		"The saved list has 2 pins.",
		"Found an IPFS node on this computer (Kubo 0.34.1).",
		"Everything there is to back up is already backed up and checked.",
		"Pinned on your IPFS node and checked: 2 of 2.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}

	// A third run finds nothing left to do.
	out = run(t, Options{Dir: dir, LocalNode: node.URL(), BlockfrostURL: bf.URL}, "\n\n")
	if !strings.Contains(out, "Checking that the 2 files pinned on this node by an earlier run are still there.") ||
		!strings.Contains(out, "All 2 are still pinned on the node.") {
		t.Errorf("third run:\n%s", out)
	}
	node.Mu.Lock()
	if len(node.Imports) != 2 {
		t.Errorf("%d imports; the third run should import nothing", len(node.Imports))
	}
	node.Mu.Unlock()
}

func TestWizardWithNoNodeRecommendsKubo(t *testing.T) {
	bf := twoFiles(t)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	// The project ID, then Enter for "no" to a node on another machine.
	out := run(t, Options{Dir: t.TempDir(), LocalNode: gone.URL, BlockfrostURL: bf.URL}, secretID+"\n\n")
	for _, s := range []string{
		"No IPFS node is running on this computer.",
		"No IPFS node is connected, so nothing is pinned in this step.",
		kuboInstallURL,
		desktopInstallURL,
		"Backed up and checked: 2 of 2",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, "Pinned on") {
		t.Errorf("reports a pin with no node:\n%s", out)
	}
}

// backedUpFolder runs the wizard once with no node, so that dir holds a
// finished backup of two files, and returns the two CAR paths.
func backedUpFolder(t *testing.T, dir string, bf *httptest.Server) []string {
	t.Helper()
	run(t, Options{Dir: dir, Kubo: "none", BlockfrostURL: bf.URL}, secretID+"\n")
	cars, _ := filepath.Glob(filepath.Join(dir, manifest.CARDir, "*.car"))
	if len(cars) != 2 {
		t.Fatalf("%d CARs", len(cars))
	}
	return cars
}

var beforeDeadline = func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }

// A backup file deleted after a finished run is noticed from the disk, not
// trusted from the record. Before Blockfrost closes, pressing Enter with a
// file still missing asks first, because the Blockfrost rebuild would be
// skipped; the default goes back to the project ID.
func TestWizardRepairsAMissingBackupAndAsksBeforeSkippingBlockfrost(t *testing.T) {
	bf := twoFiles(t)
	dir := t.TempDir()
	cars := backedUpFolder(t, dir, bf)
	os.Remove(cars[0])

	// Enter (no ID), Enter (do not continue without Blockfrost), the ID.
	out := run(t, Options{Dir: dir, Kubo: "none", BlockfrostURL: bf.URL, Now: beforeDeadline}, "\n\n"+secretID+"\n")
	for _, s := range []string{
		"1 file in the saved list is not backed up yet.",
		"Continue without Blockfrost? [y/N]",
		"Paste the project ID and press Enter.",
		"Found 2 pins at Blockfrost.",
		"Backed up and checked: 2 of 2 CIDs.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	if _, err := os.Stat(cars[0]); err != nil {
		t.Errorf("the missing backup was not made again: %v", err)
	}
}

// After Blockfrost has closed, Enter goes straight on with the saved list,
// and a missing file with nowhere to fetch it from is reported at risk, not
// counted as backed up.
func TestWizardAfterTheShutdownReportsAMissingBackup(t *testing.T) {
	bf := twoFiles(t)
	dir := t.TempDir()
	cars := backedUpFolder(t, dir, bf)
	os.Remove(cars[0])
	bf.Close()

	after := func() time.Time { return time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC) }
	out := run(t, Options{Dir: dir, Kubo: "none", BlockfrostURL: bf.URL, Now: after}, "\n")
	for _, s := range []string{
		"Blockfrost has closed",
		"There is nowhere to fetch the remaining files from",
		"Backed up and checked: 1 of 2 CIDs.",
		"Pinned at Blockfrost but could not be backed up: 1.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
}

func TestWizardDecliningTheLocalNodeIsNotToldToInstallOne(t *testing.T) {
	bf := twoFiles(t)
	node := testutil.NewFakeKubo(t)
	out := run(t, Options{Dir: t.TempDir(), LocalNode: node.URL(), BlockfrostURL: bf.URL}, secretID+"\nn\n")
	if !strings.Contains(out, "You chose not to use the IPFS node on this computer") {
		t.Errorf("output:\n%s", out)
	}
	if strings.Contains(out, kuboInstallURL) {
		t.Errorf("told to install Kubo after declining a running node:\n%s", out)
	}
}

// A project ID pasted at the node address prompt is refused before it is
// looked up or logged.
func TestWizardRefusesAProjectIDAsANodeAddress(t *testing.T) {
	bf := twoFiles(t)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	dir := t.TempDir()
	// The ID; yes to a node elsewhere; the ID again by mistake; a real
	// address that does not answer; no to trying another.
	out := run(t, Options{Dir: dir, LocalNode: gone.URL, BlockfrostURL: bf.URL}, secretID+"\ny\n"+secretID+"\n"+gone.URL+"\nn\n")
	if !strings.Contains(out, "That looks like a Blockfrost project ID, not a node address") {
		t.Errorf("output:\n%s", out)
	}
	if strings.Contains(out, secretID) {
		t.Error("the project ID reached the screen")
	}
	filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		if b, _ := os.ReadFile(p); bytes.Contains(b, []byte(secretID)) {
			t.Errorf("%s contains the project ID", p)
		}
		return nil
	})
}

// Earlier pins are checked with the node even when the user says no to
// pinning the rest, and a lost one stops counting at once.
func TestWizardChecksEarlierPinsEvenWhenNothingNewIsPinned(t *testing.T) {
	bf := twoFiles(t)
	node := testutil.NewFakeKubo(t)
	dir := t.TempDir()
	run(t, Options{Dir: dir, Kubo: node.URL(), BlockfrostURL: bf.URL}, secretID+"\n\n")
	node.Mu.Lock()
	lost := node.Imports[0]
	delete(node.Pinned, lost)
	node.Mu.Unlock()

	// Enter for the saved list, then no to pinning.
	out := run(t, Options{Dir: dir, Kubo: node.URL(), BlockfrostURL: bf.URL}, "\nn\n")
	for _, s := range []string{
		"Checking that the 2 files pinned on this node by an earlier run are still there.",
		"1 is still pinned on the node.",
		"1 is no longer pinned there.",
		"Pin the 1 backed-up file not pinned on this node? [Y/n]",
		"Nothing was pinned.",
		"Pinned on your IPFS node and checked: 1 of 2.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	rep, _ := os.ReadFile(filepath.Join(dir, report.FileName))
	if !strings.Contains(string(rep), lost+"\n    pinned here by an earlier run, but no longer pinned on the node") {
		t.Errorf("report:\n%s", rep)
	}
}

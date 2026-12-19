package wizard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crypto2099/repinit/internal/backup"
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
	in := strings.NewReader("1\nipfsWRONGwrongWRONGwrong0123456789ab\n" + secretID + "\n")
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

// runNew runs the wizard on a folder that holds nothing yet, which asks the
// mode question first: it is answered with 1, the Blockfrost pins.
func runNew(t *testing.T, opt Options, input string) string {
	t.Helper()
	out := run(t, opt, "1\n"+input)
	if !strings.Contains(out, "What do you want to back up?") {
		t.Error("the mode question was not asked")
	}
	return out
}

func run(t *testing.T, opt Options, input string) string {
	t.Helper()
	return runFrom(t, opt, strings.NewReader(input))
}

// steps is test input handed over one line per Read, so a test can change a
// fake between two answers: before[i], if set, runs just before line i is
// read.
type steps struct {
	lines  []string
	before map[int]func()
	n      int
}

func (s *steps) Read(p []byte) (int, error) {
	if s.n >= len(s.lines) {
		return 0, io.EOF
	}
	if f := s.before[s.n]; f != nil {
		f()
	}
	k := copy(p, s.lines[s.n]+"\n")
	s.n++
	return k, nil
}

func runFrom(t *testing.T, opt Options, in io.Reader) string {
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
	if opt.FilebaseRetryWait == nil {
		opt.FilebaseRetryWait = func(int) time.Duration { return time.Millisecond }
	}
	if opt.PinataRetryWait == nil {
		opt.PinataRetryWait = func(int) time.Duration { return time.Millisecond }
	}
	if opt.PinataPace == 0 {
		opt.PinataPace = time.Microsecond
	}
	err := Run(context.Background(), NewTestUI(in, &out), opt)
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
	out := runNew(t, Options{Dir: dir, Kubo: node.URL(), BlockfrostURL: bf.URL}, secretID+"\n\n")
	for _, s := range []string{
		"Connected to IPFS node at " + node.URL(),
		"Pin 2 backed-up files on this node?",
		"switched on, connected to the internet, and",
		nodeSafetyURL,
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
	runNew(t, Options{Dir: dir, Kubo: "none", BlockfrostURL: bf.URL}, secretID+"\n")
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
		!strings.Contains(out, "All 2 are still pinned on this node.") {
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
	// The project ID, Enter for "no" to a node on another machine, and
	// Enter for "no" to looking for a node in step 5.
	out := runNew(t, Options{Dir: t.TempDir(), LocalNode: gone.URL, BlockfrostURL: bf.URL}, secretID+"\n\n\n")
	for _, s := range []string{
		"No IPFS node is running on this computer.",
		"No IPFS node is connected, so nothing is pinned yet.",
		"switched on, connected to the internet, and",
		nodeSafetyURL,
		kuboInstallURL,
		desktopInstallURL,
		"Look for an IPFS node on this computer? [y/N]",
		"Not using an IPFS node. To pin your files on one later",
		"Step 6 of 7",
		"Backed up and checked: 2 of 2",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, "Looking for an IPFS node") {
		t.Errorf("looked for a node after the user said no:\n%s", out)
	}
	if strings.Contains(out, "Pinned on") {
		t.Errorf("reports a pin with no node:\n%s", out)
	}
}

// A node the user starts while step 5 waits is found when they ask, even
// after a first look that found nothing, and the backups are pinned on it
// in the same run.
func TestWizardFindsANodeStartedDuringStep5(t *testing.T) {
	bf := twoFiles(t)
	node := testutil.NewFakeKubo(t)
	dead := func(d bool) func() {
		return func() {
			node.Mu.Lock()
			node.Dead = d
			node.Mu.Unlock()
		}
	}
	dead(true)()
	in := &steps{
		// The mode; the project ID; no to a node elsewhere; look (nothing yet); look
		// again once the node is up; Enter to pin.
		lines:  []string{"1", secretID, "", "y", "y", ""},
		before: map[int]func(){4: dead(false)},
	}
	dir := t.TempDir()
	out := runFrom(t, Options{Dir: dir, LocalNode: node.URL(), BlockfrostURL: bf.URL, NodeWait: time.Millisecond}, in)
	for _, s := range []string{
		"No IPFS node is running on this computer.",
		"Look for an IPFS node on this computer? [y/N]",
		"No IPFS node answered on this computer.",
		"Connected to IPFS node at " + node.URL(),
		"Pin 2 backed-up files on this node?",
		"Pinned on your IPFS node and checked: 2 of 2.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q:\n%s", s, out)
		}
	}
	// The caveats are said once, before the node is set up, and again once
	// it is connected.
	if n := strings.Count(out, nodeSafetyURL); n != 2 {
		t.Errorf("safety link shown %d times:\n%s", n, out)
	}
	node.Mu.Lock()
	if len(node.Imports) != 2 {
		t.Errorf("%d imports", len(node.Imports))
	}
	node.Mu.Unlock()
}

// With -kubo none, step 5 asks nothing but says how to pin on a node later.
func TestWizardWithNoNodeFlagSaysHowToPinOnANodeLater(t *testing.T) {
	bf := twoFiles(t)
	out := runNew(t, Options{Dir: t.TempDir(), Kubo: "none", BlockfrostURL: bf.URL}, secretID+"\n")
	if !strings.Contains(out, "run the program again without -kubo none") {
		t.Errorf("output:\n%s", out)
	}
	if strings.Contains(out, "Look for an IPFS node") {
		t.Errorf("asked to look for a node with -kubo none:\n%s", out)
	}
}

// backedUpFolder runs the wizard once with no node, so that dir holds a
// finished backup of two files, and returns the two CAR paths.
func backedUpFolder(t *testing.T, dir string, bf *httptest.Server) []string {
	t.Helper()
	runNew(t, Options{Dir: dir, Kubo: "none", BlockfrostURL: bf.URL}, secretID+"\n")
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
	out := runNew(t, Options{Dir: t.TempDir(), LocalNode: node.URL(), BlockfrostURL: bf.URL}, secretID+"\nn\n")
	if !strings.Contains(out, "You chose not to use the IPFS node on this computer") {
		t.Errorf("output:\n%s", out)
	}
	if strings.Contains(out, kuboInstallURL) || strings.Contains(out, "Look for an IPFS node") {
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
	out := runNew(t, Options{Dir: dir, LocalNode: gone.URL, BlockfrostURL: bf.URL}, secretID+"\ny\n"+secretID+"\n"+gone.URL+"\nn\n")
	if !strings.Contains(out, "That looks like your Blockfrost project ID, not a node address") {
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
	runNew(t, Options{Dir: dir, Kubo: node.URL(), BlockfrostURL: bf.URL}, secretID+"\n\n")
	node.Mu.Lock()
	lost := node.Imports[0]
	delete(node.Pinned, lost)
	node.Mu.Unlock()

	// Enter for the saved list, then no to pinning.
	out := run(t, Options{Dir: dir, Kubo: node.URL(), BlockfrostURL: bf.URL}, "\nn\n")
	for _, s := range []string{
		"Checking that the 2 files pinned on this node by an earlier run are still there.",
		"1 is still pinned on this node.",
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
	if !strings.Contains(string(rep), lost+"\n    an earlier run pinned it, but it is no longer pinned there") {
		t.Errorf("report:\n%s", rep)
	}
}

// recordIDs wraps a fake Blockfrost so a test can see every project ID
// that reached it.
func recordIDs(srv *httptest.Server) func() []string {
	inner := srv.Config.Handler
	var mu sync.Mutex
	var seen []string
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("project_id"))
		mu.Unlock()
		inner.ServeHTTP(w, r)
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// A Cardano project ID pasted at step 2 is named as one and never sent to
// Blockfrost, and the IPFS ID entered next is used.
func TestWizardRefusesACardanoProjectID(t *testing.T) {
	const cardanoID = "mainnetAbCdEfGhIjKlMnOpQrStUvWxYz012345"
	bf := twoFiles(t)
	seen := recordIDs(bf)
	out := runNew(t, Options{Dir: t.TempDir(), Kubo: "none", Filebase: "none", BlockfrostURL: bf.URL}, cardanoID+"\n"+secretID+"\n")
	for _, want := range []string{
		"That looks like a Cardano mainnet project ID, so it was not sent.",
		"needs the ID of an IPFS project, which starts with \"ipfs\"",
		"Backed up and checked: 2 of 2",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, id := range seen() {
		if id != secretID {
			t.Fatalf("Blockfrost was sent %q", id)
		}
	}
}

// Three entries that are not IPFS project IDs end the run before anything
// reaches Blockfrost.
func TestWizardStopsAfterThreeIDsThatAreNotIPFS(t *testing.T) {
	bf := twoFiles(t)
	seen := recordIDs(bf)
	var out bytes.Buffer
	input := "1\npreprodAbCdEfGhIjKlMnOpQrStUvWxYz012345\npreviewAbCdEfGhIjKlMnOpQrStUvWxYz012345\nnot-an-id\n"
	err := Run(context.Background(), NewTestUI(strings.NewReader(input), &out),
		Options{Version: "test", Concurrency: 2, Gateways: []string{}, Dir: t.TempDir(), Kubo: "none", Filebase: "none", BlockfrostURL: bf.URL})
	if err == nil {
		t.Fatalf("Run went on after three IDs that are not IPFS project IDs:\n%s", out.String())
	}
	for _, want := range []string{
		"That looks like a Cardano preprod project ID, so it was not sent.",
		"That looks like a Cardano preview project ID, so it was not sent.",
		"That is not a Blockfrost IPFS project ID",
		"Check the ID on your Blockfrost dashboard and run the program again.",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if ids := seen(); len(ids) != 0 {
		t.Errorf("Blockfrost got %d requests", len(ids))
	}
}

// With nothing backed up, step 5 says so and does not walk the user through
// setting up a node.
func TestWizardStep5WithNothingBackedUpOffersNoNode(t *testing.T) {
	c := testutil.ImportFile(t, testutil.NewMemDAG(), testutil.RandomBytes(3, 100), testutil.KuboDefault).String()
	bf := fakeBlockfrost(t, []map[string]any{{"ipfs_hash": c, "size": "100", "state": "pinned", "time_created": 1, "time_pinned": 2, "filecoin": false}}, map[string][]byte{})
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	// The mode; the project ID; no to a node elsewhere.
	out := runNew(t, Options{Dir: t.TempDir(), LocalNode: gone.URL, BlockfrostURL: bf.URL, Filebase: "none", NodeWait: time.Millisecond}, secretID+"\n\n")
	if !strings.Contains(out, "Nothing is backed up yet, so there is nothing to pin.") || strings.Contains(out, "Look for an IPFS node") {
		t.Errorf("step 5 with nothing backed up:\n%s", out)
	}
}

func TestWaitWords(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                       "1 second",
		400 * time.Millisecond:  "1 second",
		time.Second:             "1 second",
		1001 * time.Millisecond: "2 seconds",
		5 * time.Second:         "5 seconds",
		time.Minute:             "60 seconds",
		119 * time.Second:       "119 seconds",
		2 * time.Minute:         "2 minutes",
		121 * time.Second:       "3 minutes",
		10 * time.Minute:        "10 minutes",
	} {
		if got := waitWords(d); got != want {
			t.Errorf("waitWords(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestNotesAboutSourcesThatLimitOrFail(t *testing.T) {
	var out bytes.Buffer
	u := NewTestUI(strings.NewReader(""), &out)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	notes := &slowNotes{now: func() time.Time { return clock }}
	slowed := func(source string, wait time.Duration) {
		showEvent(u, backup.Event{Kind: backup.EvSlowed, Source: source, Wait: wait}, logger, notes)
	}

	slowed("gateway a.example", 5*time.Second)
	if got := out.String(); !strings.Contains(got, "Note: gateway a.example is limiting how many requests it accepts.") ||
		!strings.Contains(got, "Leaving it alone for 5 seconds, then asking again.") {
		t.Fatalf("note:\n%s", got)
	}
	// Within a minute the same source is not noted again; another one is.
	clock = clock.Add(30 * time.Second)
	slowed("gateway a.example", 10*time.Second)
	slowed("gateway b.example", 20*time.Second)
	if got := out.String(); strings.Count(got, "a.example") != 1 || strings.Count(got, "b.example") != 1 ||
		!strings.Contains(got, "for 20 seconds") || strings.Contains(got, "10 seconds") {
		t.Fatalf("notes:\n%s", got)
	}
	clock = clock.Add(31 * time.Second)
	slowed("gateway a.example", 10*time.Second)
	if got := out.String(); strings.Count(got, "a.example") != 2 || !strings.Contains(got, "for 10 seconds") {
		t.Fatalf("notes:\n%s", got)
	}

	out.Reset()
	showEvent(u, backup.Event{Kind: backup.EvSetAside, Source: "gateway a.example"}, logger, notes)
	showEvent(u, backup.Event{Kind: backup.EvRetrying, Total: 3}, logger, notes)
	got := out.String()
	for _, want := range []string{
		"Note: gateway a.example failed several files in a row, so it is being skipped for now.",
		"The program comes back to it before the backup finishes, for the files",
		"that nothing else can provide and that it has not answered for.",
		"Asking again for 3 files, at the sources that have not answered for them yet",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	// A file that some source has not answered for is not reported as lost
	// while it still has that source to ask.
	out.Reset()
	failed := backup.Event{Kind: backup.EvFailed, CID: "QmExample", Err: errors.New("no luck"), Done: 2, Total: 5}
	showEvent(u, failed, logger, notes)
	failed.Again = true
	showEvent(u, failed, logger, notes)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "NOT SAVED  QmExample") ||
		strings.Contains(lines[1], "NOT SAVED") || !strings.Contains(lines[1], "not yet    QmExample") {
		t.Fatalf("lines:\n%s", out.String())
	}
}

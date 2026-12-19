package wizard

import (
	"bytes"
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crypto2099/repinit/internal/bech32"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/testutil"
	"github.com/crypto2099/repinit/internal/wallet"
)

// cancelling wraps a fake Koios and cancels the run on the first request.
func cancelling(t *testing.T, f *testutil.FakeKoios, cancel context.CancelFunc) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// An interrupt during the scan ends the run: no summary, no reading of an
// earlier scan, no step after it, and the record of the last scan stays.
func TestInterruptDuringTheScanEndsTheRun(t *testing.T) {
	f := testutil.NewWallet(t)
	dir := t.TempDir()
	opt := tokenOptions(t, dir, f)

	// A first scan: nothing to read afterwards.
	ctx, cancel := context.WithCancel(context.Background())
	first := opt
	first.KoiosURL = cancelling(t, f, cancel)
	var out bytes.Buffer
	err := Run(ctx, NewTestUI(strings.NewReader("2\n"+walletBase+"\ny\n"), &out), first)
	if err != errInterrupted {
		t.Fatalf("Run = %v\n%s", err, out.String())
	}
	for _, bad := range []string{"give -in", "Cannot read the scan", "Found ", "not part of this version"} {
		if strings.Contains(out.String(), bad) {
			t.Errorf("a first scan went on (%q):\n%s", bad, out.String())
		}
	}
	if m, _ := manifest.Open(dir); m.Source == nil || !m.Source.ScannedAt.IsZero() {
		t.Errorf("record %+v", m.Source)
	}

	// A new scan of a folder that holds one.
	run(t, opt, "\n\ny\n")
	before, _ := manifest.Open(dir)
	ctx, cancel = context.WithCancel(context.Background())
	again := opt
	again.KoiosURL = cancelling(t, f, cancel)
	out.Reset()
	err = Run(ctx, NewTestUI(strings.NewReader("\ny\ny\n"), &out), again)
	if err != errInterrupted {
		t.Fatalf("Run = %v\n%s", err, out.String())
	}
	for _, bad := range []string{"Found ", "not part of this version"} {
		if strings.Contains(out.String(), bad) {
			t.Errorf("a new scan went on (%q):\n%s", bad, out.String())
		}
	}
	after, _ := manifest.Open(dir)
	if !after.Source.ScannedAt.Equal(before.Source.ScannedAt) || after.Source.Assets != before.Source.Assets {
		t.Errorf("the earlier scan's record changed: %+v", after.Source)
	}
}

// Mode 3 with an address saves the wallet in the policy folder; the next run
// offers that folder and continues it with no request.
func TestDefaultFolderFollowsWhatTheFolderHolds(t *testing.T) {
	home := setHome(t)
	f := testutil.NewWallet(t)
	opt := tokenOptions(t, "", f)
	run(t, opt, "3\n\n"+walletBase+"\ny\n")
	if _, err := os.Stat(filepath.Join(home, "repinit-policy-backup", manifest.FileName)); err != nil {
		t.Fatal(err)
	}
	n := koiosRequests(f)
	out := run(t, opt, "\n\n\n\n")
	if !strings.Contains(out, "Choose 1, 2 or 3 [2]") || !strings.Contains(out, "Folder ["+filepath.Join(home, "repinit-policy-backup")+"]") {
		t.Errorf("output:\n%s", out)
	}
	if koiosRequests(f) != n || strings.Contains(out, "Address or policy ID") {
		t.Errorf("the wallet was scanned or asked for again:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(home, "repinit-wallet-backup")); err == nil {
		t.Error("a second folder was made")
	}
}

// Koios's own words, and any address in them, never reach the screen, the log
// or the error the run ends with.
func TestKoiosTroubleIsToldInTheWizardsWords(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"limit", 429, "slow down", "is limiting requests"},
		{"too large", 413, "too big", "too large"},
		{"slow", 504, "gateway", "took too long"},
		{"error", 500, "boom", "answered with an error (HTTP 500)"},
		{"echo", 400, `{"message":"invalid address ` + testutil.Stake1 + `"}`, "answered with an error (HTTP 400)"},
		{"refused", 403, "KOIOSTEXT", "Koios refused the request"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(c.status)
				w.Write([]byte(c.body))
			}))
			defer srv.Close()
			dir := t.TempDir()
			opt := Options{Dir: dir, Kubo: "none", Gateways: []string{}, Router: "none", KoiosURL: srv.URL, Version: "test"}
			var out bytes.Buffer
			err := Run(context.Background(), NewTestUI(strings.NewReader("2\n"+walletBase+"\ny\n"), &out), opt)
			if err == nil {
				t.Fatal("no error")
			}
			if !strings.Contains(out.String(), c.want) {
				t.Errorf("output lacks %q:\n%s", c.want, out.String())
			}
			all := out.String() + err.Error()
			for _, bad := range []string{"Koios token", "HTTP 429)", c.body} {
				if strings.Contains(all, bad) {
					t.Errorf("Koios's own text %q reached the user:\n%s", bad, all)
				}
			}
			if got := filesHolding(t, dir, testutil.Stake1, walletBase); len(got) != 1 || got[0] != manifest.FileName || strings.Contains(all, testutil.Stake1) {
				t.Errorf("the address reached %v or the screen", got)
			}
		})
	}
	// No network at all.
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	var out bytes.Buffer
	opt := Options{Dir: t.TempDir(), Kubo: "none", Gateways: []string{}, Router: "none", KoiosURL: url, Version: "test", KoiosBackoff: time.Millisecond}
	err := Run(context.Background(), NewTestUI(strings.NewReader("2\n"+walletBase+"\ny\n"), &out), opt)
	if err == nil || !strings.Contains(out.String(), "could not be reached") || strings.Contains(err.Error(), "dial") {
		t.Errorf("%v\n%s", err, out.String())
	}
}

// A wallet address, a policy ID or a recovery phrase typed as the folder is
// refused and never becomes a folder; one that names an existing folder, or
// an ordinary name, is used.
func TestFolderPromptRefusesAddressesPoliciesAndPhrases(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	phrase := "witch collapse practice feed shame open despair creek road again ice least"
	for _, bad := range []string{walletBase, testutil.Stake1, testutil.PolA, phrase} {
		var out bytes.Buffer
		good := filepath.Join(cwd, "good")
		got, err := chooseDirAt(NewTestUI(strings.NewReader(bad+"\n"+good+"\n"), &out), "", filepath.Join(cwd, "def"))
		if err != nil || got != good {
			t.Fatalf("%q: %v", bad, err)
		}
		if strings.Contains(out.String(), bad) {
			t.Errorf("the line was repeated:\n%s", out.String())
		}
		if _, err := os.Stat(filepath.Join(cwd, bad)); err == nil {
			t.Errorf("%q became a folder", bad)
		}
		out.Reset()
		if _, err := chooseDirAt(NewTestUI(strings.NewReader(""), &out), bad, ""); err == nil || strings.Contains(err.Error(), bad) {
			t.Errorf("-dir %q: %v", bad, err)
		}
		if _, err := os.Stat(filepath.Join(cwd, bad)); err == nil {
			t.Errorf("-dir %q became a folder", bad)
		}
	}
	// A folder of that name that exists already is a folder.
	os.Mkdir(filepath.Join(cwd, testutil.PolA), 0o755)
	if got, err := chooseDirAt(NewTestUI(strings.NewReader(""), &bytes.Buffer{}), testutil.PolA, ""); err != nil || filepath.Base(got) != testutil.PolA {
		t.Errorf("existing folder: %q, %v", got, err)
	}
}

// An address or policy ID at the Blockfrost prompt is not sent, and the user
// is told how to back up a wallet.
func TestBlockfrostPromptPointsAWalletHolderToModesTwoAndThree(t *testing.T) {
	for _, pasted := range []string{walletBase, testutil.PolA} {
		bf := twoFiles(t)
		seen := recordIDs(bf)
		dir := t.TempDir()
		var out bytes.Buffer
		err := Run(context.Background(), NewTestUI(strings.NewReader("1\n"+pasted+"\n"), &out), Options{Dir: dir, Kubo: "none", Gateways: []string{}, BlockfrostURL: bf.URL, Version: "test"})
		if err == nil || !strings.Contains(out.String(), "choose 2 or 3") {
			t.Errorf("%v\n%s", err, out.String())
		}
		if strings.Contains(out.String(), pasted) || len(seen()) != 0 {
			t.Error("the paste was shown or sent")
		}
		if got := filesHolding(t, dir, pasted); len(got) != 0 {
			t.Errorf("the paste reached %v", got)
		}
	}
}

func TestConsentNamesAKoiosToken(t *testing.T) {
	f := testutil.NewWallet(t)
	opt := tokenOptions(t, t.TempDir(), f)
	opt.KoiosToken = "tok"
	var buf bytes.Buffer
	Run(context.Background(), NewTestUI(strings.NewReader("2\n"+walletBase+"\nn\n"), &buf), opt)
	out := buf.String()
	if !strings.Contains(out, "A Koios token is in use.") || strings.Contains(out, "never the address, are sent: .") {
		t.Errorf("output:\n%s", out)
	}
	if got := (&tokenRun{opt: Options{Gateways: []string{}, Router: "none"}}).sentTo(); got != "" {
		t.Errorf("sentTo = %q", got)
	}
}

// A line that is a path is a folder even when its words would be a recovery
// phrase; the same words with no separator are refused.
func TestAFolderNamedWithNineWordsIsNotTakenForARecoveryPhrase(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	named := filepath.Join(cwd, "My NFT project backup files from the old laptop drive")
	if folderRefused(named) {
		t.Errorf("%q refused", named)
	}
	var out bytes.Buffer
	if refuseFolder(NewTestUI(strings.NewReader(""), &out), named, "Choose another.") {
		t.Errorf("refused at the prompt:\n%s", out.String())
	}
	if !folderRefused("My NFT project backup files from the old laptop drive") {
		t.Error("nine plain words with no path were not refused")
	}
	if !folderRefused(`C:\witch collapse practice feed shame open despair creek road xprv1abcdefghijklmnopqrstuvwxyz0123456789`) {
		t.Error("a key in a path was not refused")
	}
}

// scrub takes the address out of remote text whole, cut short, in capitals
// and as the hex of its key hash.
func TestScrubTakesEveryFormOfTheAddress(t *testing.T) {
	in, err := wallet.ParseInput(testutil.Stake1)
	if err != nil {
		t.Fatal(err)
	}
	_, data, _ := bech32.Decode(testutil.Stake1)
	for name, text := range map[string]string{
		"whole":   "bad address " + testutil.Stake1 + " here",
		"capital": "bad address " + strings.ToUpper(testutil.Stake1),
		"cut":     "bad address " + testutil.Stake1[:30] + "...",
		"hex":     "credential " + hex.EncodeToString(data[1:]),
		"hexfull": "header+credential " + strings.ToUpper(hex.EncodeToString(data)),
	} {
		got := scrub(text, in)
		for _, bad := range []string{testutil.Stake1[:24], strings.ToUpper(testutil.Stake1[:24]), hex.EncodeToString(data[1:]), strings.ToUpper(hex.EncodeToString(data[1:]))} {
			if strings.Contains(got, bad) {
				t.Errorf("%s: %q still holds %q", name, got, bad)
			}
		}
	}
}

// The consent names the routing service and every gateway the CIDs go to.
func TestConsentNamesWhereTheCIDsGo(t *testing.T) {
	var out bytes.Buffer
	tr := &tokenRun{u: NewTestUI(strings.NewReader("n\n"), &out),
		opt: Options{Router: "https://router.example/x", Gateways: []string{"https://gw1.example", "https://gw2.example/"}, KoiosURL: "https://koios.example/api"}}
	in, _ := wallet.ParseInput(testutil.Stake1)
	tr.consent(in)
	need(t, out.String(), "to router.example, which says which IPFS nodes announce each file", "to the public gateways gw1.example and gw2.example", "never the address")
}

// A scan that cannot be written to the folder is not described as a network
// problem.
func TestAScanThatCannotBeSavedIsNotANetworkProblem(t *testing.T) {
	f := testutil.NewWallet(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "scan.jsonl.new"), 0o755); err != nil {
		t.Fatal(err)
	}
	opt := tokenOptions(t, dir, f)
	var out bytes.Buffer
	err := Run(context.Background(), NewTestUI(strings.NewReader(consent), &out), opt)
	if err == nil {
		t.Fatalf("no error\n%s", out.String())
	}
	need(t, out.String(), "could not be saved in the backup folder")
	if strings.Contains(out.String(), "internet connection") {
		t.Errorf("a local problem was described as a network one:\n%s", out.String())
	}
}

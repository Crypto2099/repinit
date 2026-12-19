package wizard

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/testutil"
)

// A payment address of the wallet whose stake address is testutil.Stake1
// (CIP-19 test vector).
const walletBase = "addr1qx2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer3n0d3vllmyqwsx5wktcd8cc3sq835lu7drv2xwl2wywfgse35a3x"

// tokenOptions points the wizard at a fake Koios and no gateways.
func tokenOptions(t *testing.T, dir string, f *testutil.FakeKoios) Options {
	t.Helper()
	srv := newFakeServer(t, f)
	return Options{Dir: dir, Kubo: "none", Gateways: []string{}, Router: "none", KoiosURL: srv, Version: "test", Concurrency: 2}
}

func koiosRequests(f *testutil.FakeKoios) int {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return len(f.Paths)
}

// filesHolding returns the files under dir whose bytes contain any of s.
func filesHolding(t *testing.T, dir string, s ...string) []string {
	t.Helper()
	var out []string
	filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return nil
		}
		b, _ := os.ReadFile(p)
		for _, x := range s {
			if bytes.Contains(b, []byte(x)) {
				out = append(out, filepath.Base(p))
				break
			}
		}
		return nil
	})
	return out
}

func TestWalletModeScansAndRecordsTheFolder(t *testing.T) {
	f := testutil.NewWallet(t)
	dir := t.TempDir()
	opt := tokenOptions(t, dir, f)
	opt.Now = func() time.Time { return time.Date(2026, 12, 20, 15, 4, 0, 0, time.UTC) }
	out := run(t, opt, "2\n"+walletBase+"\ny\n")
	for _, want := range []string{
		"Wallet: stake1uyehkck0...h6ffgw.",
		"one address of this wallet, so the whole wallet is",
		"Go ahead? [y/n]",
		"Found 11 tokens from 3 policies.",
		"Tokens with files on IPFS: 8 (2 different files)",
		"Looking for the files and saving them is not part",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	m, err := manifest.Open(dir)
	if err != nil || m.Source == nil {
		t.Fatalf("manifest: %v %+v", err, m.Source)
	}
	s := m.Source
	if s.Kind != manifest.SourceWallet || s.Address != testutil.Stake1 || s.Assets != 11 || !s.ScannedAt.Equal(time.Date(2026, 12, 20, 15, 4, 0, 0, time.UTC)) {
		t.Errorf("source %+v", s)
	}
	// Neither address is in any file but the manifest, on screen or in the log.
	if got := filesHolding(t, dir, walletBase, testutil.Stake1); len(got) != 1 || got[0] != manifest.FileName {
		t.Errorf("addresses found in %v", got)
	}
	if strings.Contains(out, walletBase) || strings.Contains(out, testutil.Stake1) {
		t.Errorf("the address was shown:\n%s", out)
	}
	// Koios is told the wallet's stake address, never the payment address,
	// and who is asking.
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for i, b := range f.Bodies {
		if strings.Contains(b, walletBase) {
			t.Errorf("the payment address was sent to %s", f.Paths[i])
		}
	}
	for _, a := range f.Agents {
		if a != "repinit/test" {
			t.Errorf("User-Agent %q", a)
		}
	}
}

// An empty line, such as the Enter that ends a paste, never answers the
// question about sending the address.
func TestWalletModeConsentHasNoDefault(t *testing.T) {
	f := testutil.NewWallet(t)
	dir := t.TempDir()
	var out bytes.Buffer
	in := "2\n" + walletBase + "\n\n\nmaybe\nn\n"
	err := Run(context.Background(), NewTestUI(strings.NewReader(in), &out), tokenOptions(t, dir, f))
	if err != errNoConsent {
		t.Fatalf("Run = %v\n%s", err, out.String())
	}
	if n := koiosRequests(f); n != 0 {
		t.Errorf("%d requests were sent without consent", n)
	}
	if strings.Count(out.String(), "Please type y for yes or n for no.") != 3 {
		t.Errorf("an empty line did not ask again:\n%s", out.String())
	}
	if m, _ := manifest.Open(dir); m.Source != nil {
		t.Errorf("a record was written without consent: %+v", m.Source)
	}
	if !strings.Contains(out.String(), "Nothing was sent.") {
		t.Errorf("output:\n%s", out.String())
	}
}

// Nothing that is not an address or a policy ID is shown, sent or kept, and
// three refused tries end the run.
func TestWalletModeRefusesWhatIsNotAnAddress(t *testing.T) {
	phrase := "witch collapse practice feed shame open despair creek road again ice least"
	cases := map[string]string{
		"recovery phrase": phrase,
		"private key":     "xprv1abcdefghijklmnopqrstuvwxyz0123456789",
		"public key":      "xpub1abcdefghijklmnopqrstuvwxyz0123456789",
		"project ID":      secretID,
		"fingerprint":     "asset1rjklcrnsdzqp65wjgrg55sy9723kw09mlgvlc3",
		"handle":          "$somehandle",
		"asset ID":        testutil.PolA + testutil.Hx("Bud1"),
		"testnet":         "addr_test1vz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzerspjrlsz",
		"nonsense":        "hello",
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			f := testutil.NewWallet(t)
			dir := t.TempDir()
			var out bytes.Buffer
			in := "2\n" + bad + "\n" + bad + "\n" + bad + "\n"
			err := Run(context.Background(), NewTestUI(strings.NewReader(in), &out), tokenOptions(t, dir, f))
			if err == nil {
				t.Fatalf("three refused pastes did not stop the run:\n%s", out.String())
			}
			if strings.Contains(out.String(), bad) || strings.Contains(err.Error(), bad) {
				t.Errorf("the pasted text was echoed:\n%s", out.String())
			}
			if n := koiosRequests(f); n != 0 {
				t.Errorf("%d requests were sent", n)
			}
			if got := filesHolding(t, dir, bad); len(got) != 0 {
				t.Errorf("the pasted text reached %v", got)
			}
			if strings.Contains(out.String(), "Go ahead?") {
				t.Errorf("the consent was asked:\n%s", out.String())
			}
		})
	}
}

func TestPolicyModeScansAPolicy(t *testing.T) {
	f := testutil.NewWallet(t)
	dir := t.TempDir()
	out := run(t, tokenOptions(t, dir, f), "3\n"+strings.ToUpper(testutil.PolA)+"\ny\n")
	for _, want := range []string{"Policy: " + testutil.PolA + ".", "The policy ID is sent to Koios", "never the policy ID", "Found 3 tokens from 1 policy."} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	m, _ := manifest.Open(dir)
	if m.Source == nil || m.Source.Kind != manifest.SourcePolicy || m.Source.Policy != testutil.PolA || m.Source.Assets != 3 {
		t.Errorf("source %+v", m.Source)
	}
	if !strings.Contains(out, "repinit-policy-backup") && !strings.Contains(out, dir) {
		t.Errorf("output:\n%s", out)
	}
}

func TestPolicyWithNoTokensAsksForACheck(t *testing.T) {
	f := testutil.NewWallet(t)
	out := run(t, tokenOptions(t, t.TempDir(), f), "3\n"+strings.Repeat("e5", 28)+"\ny\n")
	if !strings.Contains(out, "No tokens were found under this ID. Check that it is a policy ID.") {
		t.Errorf("output:\n%s", out)
	}
}

// An address that names no stake key is read on its own, and says so.
func TestAddressWithNoStakeKeyIsReadAlone(t *testing.T) {
	f := testutil.NewWallet(t)
	out := run(t, tokenOptions(t, t.TempDir(), f), "2\n"+testutil.Enter+"\ny\n")
	if !strings.Contains(out, "does not name its wallet's stake key, so only the tokens at") {
		t.Errorf("output:\n%s", out)
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if len(f.Paths) == 0 || f.Paths[0] != "/address_assets" {
		t.Errorf("paths %v", f.Paths)
	}
}

// A second run in the folder continues it: the folder names its wallet, no
// address is asked for, and nothing is sent unless the user asks for a new
// scan.
func TestWalletModeRunAgainUsesTheRecord(t *testing.T) {
	f := testutil.NewWallet(t)
	dir := t.TempDir()
	opt := tokenOptions(t, dir, f)
	run(t, opt, "2\n"+walletBase+"\ny\n")
	first := koiosRequests(f)

	// -dir names a folder that holds a backup: the mode is not asked.
	out := run(t, opt, "\n\n")
	if strings.Contains(out, "What do you want to back up?") || strings.Contains(out, "Address or policy ID") {
		t.Errorf("a continued folder was asked what it holds:\n%s", out)
	}
	for _, want := range []string{"already holds a backup of a wallet's tokens", "This folder holds the backup of the tokens of wallet stake1uyehkck0...h6ffgw, scanned on", ": 11 tokens.", "Continue with it? [Y/n]", "Scan the wallet again, to pick up tokens added or removed since", "nothing is sent to Koios", "Found 11 tokens"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if n := koiosRequests(f); n != first {
		t.Errorf("%d requests went to Koios on a continued run", n-first)
	}

	// Yes to a new scan uses the recorded address and asks for consent.
	out = run(t, opt, "\ny\ny\n")
	if strings.Contains(out, "Address or policy ID") || !strings.Contains(out, "Go ahead? [y/n]") {
		t.Errorf("output:\n%s", out)
	}
	if koiosRequests(f) == first {
		t.Error("no request went to Koios for a new scan")
	}
}

// A folder whose scan never finished is scanned again without the question,
// from the address its record names.
func TestWalletModeUnfinishedScanIsRedone(t *testing.T) {
	f := testutil.NewWallet(t)
	dir := t.TempDir()
	m, _ := manifest.Open(dir)
	m.Update(func(m *manifest.Manifest) error {
		m.Source = &manifest.Source{Kind: manifest.SourceWallet, Address: testutil.Stake1}
		return nil
	})
	out := run(t, tokenOptions(t, dir, f), "\ny\n")
	if strings.Contains(out, "Scan the wallet again") || strings.Contains(out, "Address or policy ID") {
		t.Errorf("output:\n%s", out)
	}
	if !strings.Contains(out, "whose scan was not finished") || !strings.Contains(out, "Found 11 tokens") {
		t.Errorf("output:\n%s", out)
	}
	if m, _ := manifest.Open(dir); m.Source.ScannedAt.IsZero() {
		t.Error("the scan was not recorded")
	}
}

// The folder of one wallet is not used for another: No leads to a new folder
// with the next free name offered.
func TestWalletModeTurnedDownFolderOffersTheNextFreeName(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	f := testutil.NewWallet(t)
	opt := tokenOptions(t, "", f)
	run(t, opt, "2\n\n"+walletBase+"\ny\n")
	first := filepath.Join(home, "repinit-wallet-backup")
	if _, err := os.Stat(filepath.Join(first, manifest.FileName)); err != nil {
		t.Fatal(err)
	}
	// Mode defaults to the folder that holds a backup: wallet.
	out := run(t, opt, "\n\nn\n\n"+testutil.Enter+"\ny\n")
	second := filepath.Join(home, "repinit-wallet-backup-2")
	for _, want := range []string{"Choose 1, 2 or 3 [2]", "Each wallet or policy needs a folder of its own.", "Folder [" + second + "]", "Using " + second} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(first, manifest.FileName)); strings.Contains(string(b), testutil.Enter) {
		t.Error("the first folder was changed")
	}
	if m, _ := manifest.Open(second); m.Source == nil || m.Source.Address != testutil.Enter {
		t.Errorf("second folder: %+v", m.Source)
	}
}

// Each kind of backup has a folder of its own, and a refused folder is left
// as it was, with no log line.
func TestEachKindOfBackupNeedsItsOwnFolder(t *testing.T) {
	f := testutil.NewWallet(t)
	bf := twoFiles(t)
	// A Blockfrost folder, given to the wallet mode by asking, is turned down.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	bfDir := filepath.Join(home, "repinit-wallet-backup")
	runNew(t, Options{Dir: bfDir, Kubo: "none", Filebase: "none", Pinata: "none", BlockfrostURL: bf.URL}, secretID+"\n")
	logBefore, _ := os.ReadFile(filepath.Join(bfDir, LogFileName))
	manBefore, _ := os.ReadFile(filepath.Join(bfDir, manifest.FileName))

	out := run(t, tokenOptions(t, "", f), "2\n\n\n"+walletBase+"\ny\n")
	if !strings.Contains(out, "This folder holds a backup of Blockfrost IPFS pins. Each kind of backup needs a folder of its own.") || !strings.Contains(out, "repinit-wallet-backup-2") {
		t.Errorf("output:\n%s", out)
	}
	logAfter, _ := os.ReadFile(filepath.Join(bfDir, LogFileName))
	manAfter, _ := os.ReadFile(filepath.Join(bfDir, manifest.FileName))
	if !bytes.Equal(logBefore, logAfter) || !bytes.Equal(manBefore, manAfter) {
		t.Error("the refused folder was changed")
	}
	// And the other way round: a wallet folder given to the Blockfrost mode.
	wDir := filepath.Join(home, "blockfrost-ipfs-backup")
	run(t, tokenOptions(t, wDir, f), "2\n"+walletBase+"\ny\n")
	var buf bytes.Buffer
	in := "1\n\n" + secretID + "\n"
	opt := Options{Kubo: "none", Filebase: "none", Pinata: "none", BlockfrostURL: bf.URL, Gateways: []string{}, Version: "test"}
	if err := Run(context.Background(), NewTestUI(strings.NewReader(in), &buf), opt); err != nil && !strings.Contains(buf.String(), "Each kind of backup") {
		t.Fatalf("%v\n%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), "This folder holds a backup of a wallet's tokens. Each kind of backup needs a folder of its own.") {
		t.Errorf("output:\n%s", buf.String())
	}
}

// Koios's refusal is told in the wizard's words, not Koios's, and the log
// has the error.
func TestKoiosRefusalIsToldInPlainWords(t *testing.T) {
	f := testutil.NewWallet(t)
	f.Refuse = 429
	dir := t.TempDir()
	var out bytes.Buffer
	err := Run(context.Background(), NewTestUI(strings.NewReader("2\n"+walletBase+"\ny\n"), &out), tokenOptions(t, dir, f))
	if err == nil {
		t.Fatal("a refused scan ended well")
	}
	if !strings.Contains(out.String(), "is limiting requests from") || strings.Contains(out.String(), "Koios token") {
		t.Errorf("output:\n%s", out.String())
	}
	// The folder keeps its record, with no completed scan.
	m, _ := manifest.Open(dir)
	if m.Source == nil || m.Source.Address != testutil.Stake1 || !m.Source.ScannedAt.IsZero() {
		t.Errorf("source %+v", m.Source)
	}
	if got := filesHolding(t, dir, walletBase, testutil.Stake1); len(got) != 1 {
		t.Errorf("addresses found in %v", got)
	}
}

func newFakeServer(t *testing.T, f *testutil.FakeKoios) string {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv.URL
}

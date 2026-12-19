package wizard

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/testutil"
	"github.com/crypto2099/repinit/internal/wallet"
)

// customWallet is a wallet whose tokens' metadata the test writes; build is
// given the files' CIDs by name.
func customWallet(t *testing.T, files map[string]cid.Cid, dag *testutil.MemDAG, metas map[string]string) *flowWallet {
	t.Helper()
	w := &flowWallet{dag: dag, c: files}
	f := &testutil.FakeKoios{}
	for _, name := range []string{"T1", "T2", "T3", "T4"} {
		meta, ok := metas[name]
		if !ok {
			continue
		}
		h := testutil.Holding(testutil.PolA, testutil.Hx(name))
		f.Holdings = append(f.Holdings, h)
		f.Infos = append(f.Infos, map[string]any{
			"policy_id": h["policy_id"], "asset_name": h["asset_name"], "fingerprint": h["fingerprint"],
			"mint_cnt": 1, "minting_tx_hash": "tx-" + name,
			"minting_tx_metadata": json.RawMessage(`{"721":{"` + testutil.PolA + `":{"` + name + `":` + meta + `}}}`),
		})
	}
	w.koios = f
	w.gw, w.rt, w.ipfs = testutil.NewFakeIPFS(t, w.dag, nil)
	return w
}

// Only references outside image, files and logo are over 100 MB: the
// question about them is asked, and a yes saves them.
func TestWalletFlowOffersADownloadOver100MBWhenNothingElseIsLarge(t *testing.T) {
	for _, yes := range []bool{false, true} {
		d := testutil.NewMemDAG()
		c := map[string]cid.Cid{
			"p":   testutil.ImportFile(t, d, png(1, 2000), testutil.KuboDefault),
			"big": declaredFile(t, d, 150_000_000),
		}
		w := customWallet(t, c, d, map[string]string{
			"T1": fmt.Sprintf(`{"name":"T1","image":"ipfs://%s","animation_url":"ipfs://%s"}`, c["p"], c["big"]),
		})
		answer := "n\n"
		want := "To save: 1 file,"
		if yes {
			answer = "y\n"
			want = "To save: 2 files,"
		}
		out, _ := runFlow(t, w.options(t, t.TempDir()), consent+answer)
		need(t, out, "1 file is named by something other than a token's image, files or logo,", "The 1 file over 100 MB is 150.0 MB.", "Save it too? [y/N]", want)
		if strings.Contains(out, "Save them too?") {
			t.Errorf("the question about large images was asked:\n%s", out)
		}
	}
}

// The two size answers each decide one cap: the first the images, files and
// logos, the second the downloads, with a follow-up when the first was no.
func TestWalletFlowMapsEachAnswerToItsOwnCap(t *testing.T) {
	for _, tc := range []struct {
		name, answers, want string
	}{
		{"nothing", "n\nn\n", "To save: 1 file,"},
		{"downloads, not those over 100 MB", "n\ny\nn\n", "To save: 2 files,"},
		{"downloads, and those over 100 MB", "n\ny\ny\n", "To save: 3 files,"},
		{"large images only", "y\nn\n", "To save: 2 files,"},
		{"everything", "y\ny\n", "To save: 4 files,"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testutil.NewMemDAG()
			c := map[string]cid.Cid{
				"p":   testutil.ImportFile(t, d, png(1, 2000), testutil.KuboDefault),
				"zip": testutil.ImportFile(t, d, append([]byte("PK\x03\x04"), testutil.RandomBytes(4, 3000)...), testutil.KuboDefault),
				"a":   declaredFile(t, d, 150_000_000),
				"b":   declaredFile(t, d, 150_000_001),
			}
			w := customWallet(t, c, d, map[string]string{
				"T1": fmt.Sprintf(`{"name":"T1","image":"ipfs://%s","animation_url":"ipfs://%s"}`, c["p"], c["zip"]),
				"T2": fmt.Sprintf(`{"name":"T2","image":"ipfs://%s"}`, c["a"]),
				"T3": fmt.Sprintf(`{"name":"T3","image":"ipfs://%s","animation_url":"ipfs://%s"}`, c["p"], c["b"]),
			})
			out, _ := runFlow(t, w.options(t, t.TempDir()), consent+tc.answers)
			need(t, out, tc.want)
		})
	}
}

// Web and Arweave files, and a path into a folder that lacks the name, are
// counted on the screen and in the advice, and a file nobody has says to look
// for it again.
func TestWalletFlowReportsWebArweaveAndPathsNotFollowed(t *testing.T) {
	d := testutil.NewMemDAG()
	c := map[string]cid.Cid{
		"p":   testutil.ImportFile(t, d, png(1, 2000), testutil.KuboDefault),
		"dir": testutil.ImportDir(t, d, map[string][]byte{"here.png": png(7, 500)}),
	}
	w := customWallet(t, c, d, map[string]string{
		"T1": fmt.Sprintf(`{"name":"T1","image":"ipfs://%s"}`, c["p"]),
		"T2": `{"name":"T2","image":"https://example.com/a.png"}`,
		"T3": `{"name":"T3","image":"ar://abcDEF123"}`,
		"T4": fmt.Sprintf(`{"name":"T4","image":"ipfs://%s/missing.png"}`, c["dir"]),
	})
	dir := t.TempDir()
	out, err := runFlow(t, w.options(t, dir), consent)
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out)
	}
	need(t, out,
		"On the web or on Arweave, not saved: 2 files",
		"Pointing into a folder that has no file of the name the token gives: 1 file",
	)
	rep, _ := os.ReadFile(filepath.Join(dir, "report.txt"))
	head := string(rep)
	if i := strings.Index(head, "DETAILS"); i > 0 {
		head = head[:i]
	}
	need(t, head,
		"On the web or on Arweave, not saved: 2 files",
		"Pointing into a folder that has no file of the name the token gives: 1 file",
	)
}

// A file nobody has: the advice names the question that looks again.
func TestWalletFlowNotFoundAdviceNamesTheQuestion(t *testing.T) {
	w := newFlowWallet(t, 0)
	dir := t.TempDir()
	out, err := runFlow(t, w.options(t, dir), consent+"y\n")
	if err != nil {
		t.Fatal(err)
	}
	need(t, out, `"Look for them again?"`)
	rep, _ := os.ReadFile(filepath.Join(dir, "report.txt"))
	need(t, string(rep), `"Look for them again?"`)
}

// A report left by an earlier complete run is named when a later run stops.
func TestWalletFlowStoppedRunNamesTheReportItLeftAlone(t *testing.T) {
	w := newFlowWallet(t, 0)
	dir := t.TempDir()
	if out, err := runFlow(t, w.options(t, dir), consent+"y\n"); err != nil {
		t.Fatalf("first run: %v\n%s", err, out)
	}
	opt := w.options(t, dir)
	opt.Other = "none"
	opt.sessionHook = func(s *wallet.Session) flowSession { return failing{flowSession: s, naming: true} }
	out, _ := runFlow(t, opt, "\n\nn\n\ny\n")
	need(t, out, "report.txt is as the last complete run left it")
	if strings.Contains(out, "No report was written yet") {
		t.Errorf("said no report existed:\n%s", out)
	}
}

// Ctrl-C while the named files are written stops the run as an interruption,
// not as a failure.
func TestWalletFlowInterruptedWhileNamingTheFiles(t *testing.T) {
	w := newFlowWallet(t, 0)
	dir := t.TempDir()
	opt := w.options(t, dir)
	opt.sessionHook = func(s *wallet.Session) flowSession {
		return failing{flowSession: s, namingErr: fmt.Errorf("naming: %w", context.Canceled)}
	}
	out, err := runFlow(t, opt, consent+"y\n")
	if err != errInterrupted {
		t.Fatalf("Run = %v\n%s", err, out)
	}
	need(t, out, "The run was interrupted.", "No report was written yet")
}

// A re-run that answers no, or presses Enter, to every question still counts
// what an earlier run saved: the files are on disk.
func TestWalletFlowRerunCountsWhatTheFirstRunSaved(t *testing.T) {
	w := newFlowWallet(t, 0)
	dir := t.TempDir()
	if out, err := runFlow(t, w.options(t, dir), consent+"y\n"); err != nil {
		t.Fatalf("first run: %v\n%s", err, out)
	}
	out, err := runFlow(t, w.options(t, dir), strings.Repeat("\n", 12))
	if err != nil {
		t.Fatalf("second run: %v\n%s", err, out)
	}
	if strings.Contains(out, "Listed but not saved") {
		t.Errorf("saved files were called listed:\n%s", out)
	}
	need(t, out, "Saved: 4 files")
	rep, _ := os.ReadFile(filepath.Join(dir, "report.txt"))
	idx, _ := os.ReadFile(filepath.Join(dir, "index.csv"))
	if strings.Contains(string(rep), "Named by something other than") || strings.Contains(string(idx), "listed for you to decide") {
		t.Errorf("report or index.csv list saved files as undecided:\n%s\n%s", rep, idx)
	}
}

// -other answers only whether the references outside image, files and logo
// are saved; the ones over 100 MB are still asked about.
func TestWalletFlowOtherFlagStillAsksAboutFilesOver100MB(t *testing.T) {
	for _, tc := range []struct{ answer, want string }{{"n\n", "To save: 1 file,"}, {"y\n", "To save: 2 files,"}} {
		d := testutil.NewMemDAG()
		c := map[string]cid.Cid{
			"p":   testutil.ImportFile(t, d, png(1, 2000), testutil.KuboDefault),
			"big": declaredFile(t, d, 150_000_000),
		}
		w := customWallet(t, c, d, map[string]string{
			"T1": fmt.Sprintf(`{"name":"T1","image":"ipfs://%s","animation_url":"ipfs://%s"}`, c["p"], c["big"]),
		})
		opt := w.options(t, t.TempDir())
		opt.Other = "all"
		out, _ := runFlow(t, opt, consent+tc.answer)
		need(t, out, "The 1 file over 100 MB is 150.0 MB.", "Save it too? [y/N]", tc.want)
	}
}

// A file over 100 MB that a run saved after a yes stays saved on a re-run
// that answers Enter everywhere: it is counted, and not asked for again.
func TestWalletFlowRerunKeepsALargeFileTheFirstRunSaved(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 101 MB file")
	}
	d := testutil.NewMemDAG()
	c := map[string]cid.Cid{"big": testutil.ImportFile(t, d, png(9, 101_000_000), testutil.KuboDefault)}
	w := customWallet(t, c, d, map[string]string{
		"T1": fmt.Sprintf(`{"name":"T1","image":"ipfs://%s"}`, c["big"]),
	})
	dir := t.TempDir()
	out, err := runFlow(t, w.options(t, dir), consent+"y\n")
	if err != nil {
		t.Fatalf("first run: %v\n%s", err, out)
	}
	need(t, out, "Saved: 1 file")
	raw1, car1 := w.ipfs.Count()
	out, err = runFlow(t, w.options(t, dir), strings.Repeat("\n", 12))
	if err != nil {
		t.Fatalf("second run: %v\n%s", err, out)
	}
	need(t, out, "Saved: 1 file")
	if strings.Contains(out, "Left out") {
		t.Errorf("a saved file was called left out:\n%s", out)
	}
	rep, _ := os.ReadFile(filepath.Join(dir, "report.txt"))
	idx, _ := os.ReadFile(filepath.Join(dir, "index.csv"))
	if strings.Contains(string(rep), "Left out because") || strings.Contains(string(idx), "left out") {
		t.Errorf("report or index.csv call it left out:\n%s\n%s", rep, idx)
	}
	if raw2, car2 := w.ipfs.Count(); raw2 != raw1 || car2 != car1 {
		t.Errorf("the second run asked the gateway: %d,%d then %d,%d", raw1, car1, raw2, car2)
	}
}

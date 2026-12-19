package wizard

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs"
	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"

	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/testutil"
)

// flowWallet is a wallet whose tokens' files are in a fake IPFS network.
type flowWallet struct {
	koios *testutil.FakeKoios
	dag   *testutil.MemDAG
	gw    string
	rt    string
	ipfs  *testutil.FakeIPFS
	// c is each file's CID by name.
	c map[string]cid.Cid
}

// declaredFile is a file whose root block declares size bytes of content
// though only a small leaf is behind it, which is all the check reads.
func declaredFile(t *testing.T, d *testutil.MemDAG, size uint64) cid.Cid {
	t.Helper()
	leaf := merkledag.NewRawNode([]byte("x"))
	if err := d.Add(context.Background(), leaf); err != nil {
		t.Fatal(err)
	}
	fsn := unixfs.NewFSNode(unixfs.TFile)
	fsn.AddBlockSize(size)
	data, err := fsn.GetBytes()
	if err != nil {
		t.Fatal(err)
	}
	pn := merkledag.NodeWithData(data)
	if err := pn.AddRawLink("", &ipld.Link{Cid: leaf.Cid(), Size: size}); err != nil {
		t.Fatal(err)
	}
	if err := d.Add(context.Background(), pn); err != nil {
		t.Fatal(err)
	}
	return pn.Cid()
}

func png(seed int64, n int) []byte {
	return append([]byte("\x89PNG\r\n\x1a\n"), testutil.RandomBytes(seed, n)...)
}

// newFlowWallet builds five tokens: Alpha (an image and an HTML file), Beta
// (the same image and a logo), Gone (an image nobody has), Other (an image
// and a download outside image, files and logo) and, if huge is not 0, Huge
// (a file that declares huge bytes).
func newFlowWallet(t *testing.T, huge uint64) *flowWallet {
	t.Helper()
	w := &flowWallet{dag: testutil.NewMemDAG(), c: map[string]cid.Cid{}}
	w.c["img"] = testutil.ImportFile(t, w.dag, png(1, 600_000), testutil.KuboDefault)
	w.c["html"] = testutil.ImportFile(t, w.dag, []byte("<html><body><script>1</script></body></html>"), testutil.KuboDefault)
	w.c["logo"] = testutil.ImportFile(t, w.dag, png(3, 300), testutil.KuboDefault)
	w.c["zip"] = testutil.ImportFile(t, w.dag, append([]byte("PK\x03\x04"), testutil.RandomBytes(4, 5000)...), testutil.KuboDefault)
	scratch := testutil.NewMemDAG()
	w.c["gone"] = testutil.ImportFile(t, scratch, png(5, 700), testutil.KuboDefault)
	if huge > 0 {
		w.c["huge"] = declaredFile(t, w.dag, huge)
	}
	type tok struct{ name, meta string }
	toks := []tok{
		{"Alpha", fmt.Sprintf(`{"name":"Alpha","image":"ipfs://%s","files":[{"src":"ipfs://%s","mediaType":"text/html"}]}`, w.c["img"], w.c["html"])},
		{"Beta", fmt.Sprintf(`{"name":"Beta","image":"ipfs://%s","logo":"ipfs://%s"}`, w.c["img"], w.c["logo"])},
		{"Gone", fmt.Sprintf(`{"name":"Gone","image":"ipfs://%s"}`, w.c["gone"])},
		{"Other", fmt.Sprintf(`{"name":"Other","image":"ipfs://%s","animation_url":"ipfs://%s"}`, w.c["logo"], w.c["zip"])},
	}
	if huge > 0 {
		toks = append(toks, tok{"Huge", fmt.Sprintf(`{"name":"Huge","image":"ipfs://%s"}`, w.c["huge"])})
	}
	f := &testutil.FakeKoios{}
	for _, tk := range toks {
		h := testutil.Holding(testutil.PolA, testutil.Hx(tk.name))
		f.Holdings = append(f.Holdings, h)
		f.Infos = append(f.Infos, map[string]any{
			"policy_id": h["policy_id"], "asset_name": h["asset_name"], "fingerprint": h["fingerprint"],
			"mint_cnt": 1, "minting_tx_hash": "tx-" + tk.name,
			"minting_tx_metadata": json.RawMessage(`{"721":{"` + testutil.PolA + `":{"` + tk.name + `":` + tk.meta + `}}}`),
		})
	}
	w.koios = f
	w.gw, w.rt, w.ipfs = testutil.NewFakeIPFS(t, w.dag, nil)
	return w
}

func (w *flowWallet) options(t *testing.T, dir string) Options {
	t.Helper()
	opt := tokenOptions(t, dir, w.koios)
	opt.Gateways = []string{w.gw}
	opt.Router = w.rt
	opt.FastGateways = true
	opt.CheckIdle = 2 * time.Second
	opt.KoiosBackoff = time.Millisecond
	return opt
}

// consent is the input that answers the mode, the address and the consent.
var consent = "2\n" + walletBase + "\ny\n"

func runFlow(t *testing.T, opt Options, in string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := Run(context.Background(), NewTestUI(strings.NewReader(in), &out), opt)
	if testing.Verbose() {
		t.Log("\n" + out.String())
	}
	return out.String(), err
}

func need(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// The whole flow, from the address to the report, and then a second run in
// the same folder that sends nothing to Koios.
func TestWalletFlowFromTheAddressToTheReportAndAgain(t *testing.T) {
	w := newFlowWallet(t, 150_000_000)
	dir := t.TempDir()
	opt := w.options(t, dir)
	// Questions: not saving the 150 MB file, saving the download.
	out, err := runFlow(t, opt, consent+"\ny\n")
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out)
	}
	need(t, out,
		"Step 4 of 7: your own IPFS node (optional)",
		"Step 5 of 7: finding the files",
		"Checking 6 files",
		"Read the metadata of 5 of 5 tokens",
		"Checked 6 files:",
		"found: 5",
		"not found anywhere (nobody announces them and no gateway has them): 1",
		"Step 6 of 7: what to save",
		"1 file or folder is over 100 MB, 150.0 MB in all. The largest:",
		"Huge",
		"Save them too? [y/N]",
		"1 more file is named by something other than",
		"Save them? [y/N]",
		"To save: 4 files",
		"Step 7 of 7: saving the files",
		"Writing the named files into",
		"Report",
		"can run script when you open them",
		"Not found anywhere: 1 file",
		"Left out for their size: 1 file",
		"report.txt",
	)
	for _, s := range []string{"check 1/", "NOT FOUND", "To back up:"} {
		if strings.Contains(out, s) {
			t.Errorf("a technical line reached the screen (%q):\n%s", s, out)
		}
	}
	media := listDir(t, filepath.Join(dir, "media"))
	if len(media) < 5 {
		t.Errorf("media holds %v", media)
	}
	rep, err := os.ReadFile(filepath.Join(dir, "report.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(rep), "Wallet backup report") || strings.Index(string(rep), "WHAT YOU CAN DO") > strings.Index(string(rep), "DETAILS") {
		t.Errorf("report:\n%.600s", rep)
	}
	for _, want := range []string{"Not found anywhere on the IPFS network: 1 file", "that can run script when you open them", "Left out because of their size: 1 file", "Ask the people behind the project"} {
		if !strings.Contains(string(rep), want) {
			t.Errorf("report lacks %q:\n%s", want, rep)
		}
	}
	for _, f := range []string{"index.csv", "others.csv", "scan.jsonl", "check.jsonl", "report.txt"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	// The address is in manifest.json and nowhere else, and never on screen.
	if got := filesHolding(t, dir, walletBase, testutil.Stake1); len(got) != 1 || got[0] != manifest.FileName {
		t.Errorf("addresses found in %v", got)
	}
	if strings.Contains(out, walletBase) || strings.Contains(out, testutil.Stake1) {
		t.Errorf("the address was shown")
	}
	asked := koiosRequests(w.koios)

	// A second run: the folder is continued, the scan is kept, the one file
	// nobody has is not looked for again, and nothing goes to Koios.
	raw1, car1 := w.ipfs.Count()
	out, err = runFlow(t, w.options(t, dir), "\n\nn\n\ny\n")
	if err != nil {
		t.Fatalf("second run: %v\n%s", err, out)
	}
	need(t, out, "Continue with it? [Y/n]", "Scan the wallet again", "Last time 1 file was not found anywhere. Look for it again?", "All 6 files were checked on an earlier run.", "are already saved on this computer", "Report")
	if n := koiosRequests(w.koios); n != asked {
		t.Errorf("the second run sent %d requests to Koios", n-asked)
	}
	if raw2, car2 := w.ipfs.Count(); raw2 != raw1 || car2 != car1 {
		t.Errorf("the second run asked the gateway again: %d,%d then %d,%d", raw1, car1, raw2, car2)
	}
}

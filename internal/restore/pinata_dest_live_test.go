//go:build live

package restore_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/netutil"
	"github.com/crypto2099/repinit/internal/pinata"
	"github.com/crypto2099/repinit/internal/restore"
	"github.com/crypto2099/repinit/internal/testutil"
)

// TestPinataDestLive drives restore.Pinata against the owner's own Pinata
// account, with the key in REPINIT_PINATA_TOKEN and backups read from the
// working folder in REPINIT_PINATA_CARS, which is only read. It probes the
// key, finds the dedicated gateway, lists the account, and pins up to three
// small backed-up files there through restore.Run in a scratch folder: two
// the account does not hold, which are uploaded and kept, and one it holds
// already, if any. Then it uploads one of them with a profile that gives
// another CID, through a test-only setting, so the wrong-CID path, its
// delete checks and the delete itself run against the real service. Then
// it uploads a small HTML page it makes itself, logs how the gateway
// answers for it, and deletes it under the same checks. It ends by
// comparing the account's file list with the one it started from, and
// lists anything the owner has to remove by hand.
func TestPinataDestLive(t *testing.T) {
	jwt := os.Getenv("REPINIT_PINATA_TOKEN")
	dir := os.Getenv("REPINIT_PINATA_CARS")
	if jwt == "" || dir == "" {
		t.Skip("set REPINIT_PINATA_TOKEN and REPINIT_PINATA_CARS")
	}
	dlRun(t, dlConfig{jwt: jwt, dir: dir, api: pinata.API, uploads: pinata.Uploads, pace: pinata.DefaultPace})
}

// TestPinataDestLiveFake runs the same flow offline against the shared
// fake Pinata.
func TestPinataDestLiveFake(t *testing.T) {
	fp := testutil.NewFakePinata(t, pnJWT)
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, manifest.CARDir), 0o755)
	for i, it := range []pnItem{
		pnFile(80, 1000, testutil.KuboDefault, ""),
		pnFile(81, 300_000, testutil.KuboDefault, ""),
		pnFile(82, 2000, testutil.KuboDefault, ""),
		pnFile(83, 1000, testutil.KuboCIDv1, ""),
	} {
		d := testutil.NewMemDAG()
		root := testutil.ImportFile(t, d, it.data, it.p)
		if err := os.WriteFile(filepath.Join(dir, manifest.CARPath(root.String())), testutil.CAR(t, d, root), 0o644); err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			// The account holds this one already.
			fp.Add(it.data, it.p)
		}
	}
	// A file someone else uploaded, which nothing may touch.
	fp.Add([]byte("not from this test"), testutil.KuboCIDv1)
	before := nFiles(fp)

	left := dlRun(t, dlConfig{jwt: pnJWT, dir: dir, api: fp.URL(), uploads: fp.URL(), gateway: fp.URL(), pace: time.Millisecond})
	fp.Mu.Lock()
	defer fp.Mu.Unlock()
	// Two deletes: the upload under another CID, and the HTML check's.
	if len(left) != 0 || len(fp.Deleted) != 2 || fp.JWTAtGateway {
		t.Fatalf("left %v, deleted %v, JWT at the gateway %v", left, fp.Deleted, fp.JWTAtGateway)
	}
	if len(fp.Files) != before+2 {
		t.Fatalf("%d files, from %d", len(fp.Files), before)
	}
}

type dlConfig struct {
	jwt, dir     string
	api, uploads string
	gateway      string // overrides the account's gateway, for the fake
	pace         time.Duration
}

// dlCAR is one backed-up file in the owner's folder.
type dlCAR struct {
	c    cid.Cid
	path string
	size int64
}

// dlRun is the flow. It returns what the owner has to remove by hand.
func dlRun(t *testing.T, cfg dlConfig) (byHand []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	defer func() {
		t.Log("For the owner to check in the Pinata console:")
		if len(byHand) == 0 {
			t.Log("  nothing")
		}
		for _, s := range byHand {
			t.Log("  " + s)
		}
	}()

	c := pinata.New(cfg.api, cfg.uploads, cfg.jwt, cfg.pace)
	c.GatewayBase = cfg.gateway
	gws, err := c.Gateways(ctx)
	if err != nil {
		t.Fatalf("gateway list: %v", err)
	}
	if len(gws) == 0 {
		t.Fatal("the account has no dedicated gateway")
	}
	base, err := c.GatewayBaseFor(gws[0].Domain)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("gateway: %s", base)
	d := restore.NewPinata(c, base)
	d.Free = true
	if err := d.Probe(ctx); err != nil {
		t.Fatalf("probe: %v", err)
	}
	t.Log("probe: the key is accepted and can read the file list")

	start, err := dlFiles(ctx, c)
	if err != nil {
		t.Fatalf("listing the account: %v", err)
	}
	acct, err := d.Walk(ctx)
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	t.Logf("walk: %d files, %d bytes, complete %v %s", acct.Files, acct.Bytes, acct.Complete, acct.Why)
	if !acct.Complete || acct.Files != int64(len(start)) {
		t.Fatalf("the walk found %d files, the listing %d", acct.Files, len(start))
	}

	// Up to two files the account does not hold, then one it does.
	cars := dlCARs(t, cfg.dir)
	var pick []dlCAR
	held := 0
	for _, x := range cars {
		if d.Holds(x.c) {
			continue
		}
		if len(pick) < 2 {
			pick = append(pick, x)
		}
	}
	for _, x := range cars {
		if d.Holds(x.c) && held == 0 {
			pick = append(pick, x)
			held++
		}
	}
	if len(pick) == 0 {
		t.Fatal("no small backed-up file to try")
	}
	for _, x := range pick {
		t.Logf("picked %s, %d bytes, held already: %v", x.c, x.size, d.Holds(x.c))
	}

	// Pin them through restore.Run in a scratch folder, so the owner's
	// folder is only read.
	work := t.TempDir()
	os.MkdirAll(filepath.Join(work, manifest.CARDir), 0o755)
	m, err := manifest.Open(work)
	if err != nil {
		t.Fatal(err)
	}
	m.Update(func(m *manifest.Manifest) error {
		for _, x := range pick {
			b, err := os.ReadFile(x.path)
			if err != nil {
				t.Fatal(err)
			}
			rel := manifest.CARPath(x.c.String())
			if err := os.WriteFile(m.AbsPath(rel), b, 0o644); err != nil {
				t.Fatal(err)
			}
			st, err := carfile.VerifyFile(m.AbsPath(rel), x.c)
			if err != nil {
				t.Fatal(err)
			}
			m.Add(&manifest.Pin{CID: x.c.String(), State: "pinned", Backup: &manifest.Backup{
				Status: manifest.BackupOK, CAR: rel, Blocks: st.Blocks, Bytes: st.Bytes, VerifiedAt: time.Now()}})
		}
		return nil
	})
	res, err := restore.Run(ctx, m, restore.Config{Dest: d, Concurrency: 1, OnEvent: func(e restore.Event) {
		what := map[restore.EventKind]string{restore.EvPinned: "pinned", restore.EvFailed: "FAILED", restore.EvNotSent: "not sent"}[e.Kind]
		t.Logf("[%d/%d] %s %s %v", e.Done, e.Total, what, e.CID, e.Err)
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("run: %+v", res)
	if res.Stopped != nil || res.Failed != 0 || res.Pinned+res.NotSent != len(pick) {
		t.Errorf("run: %+v", res)
	}
	keep := map[string]bool{}
	for _, x := range pick {
		checked := false
		if r := dlRestore(m, x.c.String()); r != nil && r.Status == manifest.RestoreOK {
			checked = true
			for _, f := range textFormsOf(x.c) {
				keep[f] = true
			}
		}
		ok, err := d.Pinned(ctx, x.c)
		t.Logf("Pinned(%s) = %v %v", x.c, ok, err)
		if checked && (err != nil || !ok) {
			t.Errorf("Pinned(%s) = %v %v for a CID the run pinned and checked", x.c, ok, err)
		}
		// A fresh destination asks the file list itself.
		ok, err = restore.NewPinata(c, base).Pinned(ctx, x.c)
		if checked && (err != nil || !ok) {
			t.Errorf("Pinned(%s) from the file list = %v %v for a CID the run pinned and checked", x.c, ok, err)
		}
	}

	// The wrong-CID path, on a CIDv0 file the account now holds.
	var wrong *dlCAR
	for i, x := range pick {
		if x.c.Version() == 0 && keep[x.c.String()] {
			wrong = &pick[i]
			break
		}
	}
	if wrong == nil {
		t.Error("no CIDv0 file was pinned, so the wrong-CID path was not tried")
	} else {
		d2 := restore.NewPinata(c, base)
		d2.Free = true
		restore.SetForcedProfile(d2, "v1")
		err := d2.Put(ctx, wrong.c, wrong.path)
		t.Logf("upload with another profile: %v", err)
		switch {
		case !errors.Is(err, restore.ErrWrongCID):
			t.Errorf("not the wrong-CID error: %v", err)
		case !strings.Contains(err.Error(), "so that upload was deleted"):
			t.Errorf("the upload was not deleted: %v", err)
		}
	}

	// What the gateway does with an HTML file. An observation only: this
	// step never fails the test.
	htmlText, note := dlHTML(ctx, t, c, d, base, cfg.pace)
	if note != "" {
		byHand = append(byHand, note)
	}

	// The account as found, apart from the files kept on purpose.
	end, err := dlFiles(ctx, c)
	if err != nil {
		t.Errorf("listing the account at the end: %v", err)
		return append(byHand, "the account could not be listed at the end; compare its files with the log")
	}
	for id, text := range start {
		if _, ok := end[id]; !ok {
			t.Errorf("file %s (%s) was there before and is gone", id, text)
		}
	}
	var kept []string
	for id, text := range end {
		if _, ok := start[id]; ok {
			continue
		}
		if keep[text] {
			kept = append(kept, text)
			continue
		}
		if text == htmlText && note != "" {
			// Listed for the owner already.
			continue
		}
		t.Errorf("new file %s (%s) is not one this test keeps", id, text)
		byHand = append(byHand, fmt.Sprintf("file id %s, CID %s: made by this test and not removed", id, text))
	}
	sort.Strings(kept)
	t.Logf("kept on purpose: %v", kept)
	return byHand
}

// dlHTML uploads one small HTML page made for this check, logs how the
// account's gateway answers for it, and deletes that upload under the
// checks the program makes before deleting anything. Pinata's docs say
// its gateway serves HTML only through a custom domain; nobody has seen
// what it answers. It returns the upload's CID text, and a line for the
// owner if the upload may still be in the account. It never fails the
// test.
func dlHTML(ctx context.Context, t *testing.T, c *pinata.Client, d *restore.Pinata, base string, pace time.Duration) (text, byHand string) {
	now := time.Now().UTC()
	name := fmt.Sprintf("repinit-live-check-delete-me-%s.html", now.Format("20060102-150405"))
	page := []byte(fmt.Sprintf("<!DOCTYPE html>\n<html><head><title>repinit live check</title></head>"+
		"<body><p>Made by a repinit live check at %s. Delete me.</p></body></html>\n", now.Format(time.RFC3339Nano)))
	began := time.Now()
	up, err := c.Upload(ctx, name, "v1", "text/html", bytes.NewReader(page), int64(len(page)))
	answered := time.Now()
	if err != nil {
		t.Logf("HTML observation: the upload failed: %v", err)
		var e *pinata.Error
		if errors.As(err, &e) && e.Status/100 == 4 {
			// Pinata said no, so nothing was made.
			return "", ""
		}
		return "", fmt.Sprintf("a file named %s may be in the account: its upload got no usable answer", name)
	}
	t.Logf("HTML observation: uploaded as id %s, CID %s, name %q, created %s", up.ID, up.CID, up.Name, up.Created.Format(time.RFC3339Nano))

	// Read back as the program reads files back, giving a new upload the
	// same time to appear as the program does.
	for attempt := 1; attempt <= 3; attempt++ {
		body, err := c.Read(ctx, base, up.CID)
		if err == nil {
			b, rerr := io.ReadAll(io.LimitReader(body, 1<<20))
			body.Close()
			t.Logf("HTML observation: read back through the client, %d bytes, the same as uploaded: %v, read error: %v", len(b), bytes.Equal(b, page), rerr)
			break
		}
		t.Logf("HTML observation: read back through the client, attempt %d: %v", attempt, err)
		if !pinata.NotInAccount(err) || attempt == 3 {
			break
		}
		time.Sleep(time.Duration(5*attempt) * time.Second)
	}

	// What the gateway itself answers, with no key and no redirect
	// followed.
	time.Sleep(pace)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/ipfs/"+url.PathEscape(up.CID), nil)
	if err == nil {
		hc := &http.Client{Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		if resp, err := hc.Do(req); err != nil {
			t.Logf("HTML observation: the gateway did not answer: %v", c.Scrub(err.Error(), 300))
		} else {
			head, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
			resp.Body.Close()
			t.Logf("HTML observation: the gateway answered HTTP %d, Content-Type %q, Location %q, body starting %q",
				resp.StatusCode, netutil.Clean(resp.Header.Get("Content-Type"), 100), netutil.Clean(resp.Header.Get("Location"), 200),
				c.Scrub(string(head), 300))
		}
	}

	deleted, why, err := restore.DeleteUpload(ctx, d, up, name, began, answered)
	switch {
	case deleted:
		t.Log("HTML observation: that upload was deleted")
		return up.CID, ""
	case err != nil:
		t.Logf("HTML observation: deleting that upload was not confirmed: %v", err)
	default:
		t.Logf("HTML observation: that upload was not deleted, because %s", why)
	}
	return up.CID, fmt.Sprintf("file id %s, CID %s, named %s: the HTML check's upload, not removed", up.ID, up.CID, name)
}

// dlFiles lists every file in the account by id, with its CID text.
func dlFiles(ctx context.Context, c *pinata.Client) (map[string]string, error) {
	out := map[string]string{}
	token := ""
	for page := 0; page < 200; page++ {
		files, next, err := c.ListPage(ctx, "", token)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			out[f.ID] = f.CID
		}
		if next == "" {
			return out, nil
		}
		token = next
	}
	return nil, errors.New("the list goes on past 200 pages")
}

// dlCARs lists the small single files in the owner's backup folder that
// verify, CIDv0 single-block ones first, then the rest by size.
func dlCARs(t *testing.T, dir string) []dlCAR {
	paths, _ := filepath.Glob(filepath.Join(dir, manifest.CARDir, "*.car"))
	var out []dlCAR
	for _, p := range paths {
		c, err := cid.Decode(strings.TrimSuffix(filepath.Base(p), ".car"))
		if err != nil {
			continue
		}
		size, file, err := restore.BackupSize(p, c)
		if err != nil || !file || size > 1_000_000 {
			continue
		}
		if _, err := carfile.VerifyFile(p, c); err != nil {
			continue
		}
		out = append(out, dlCAR{c: c, path: p, size: size})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].c.Version() == 0 && out[i].size <= 256<<10, out[j].c.Version() == 0 && out[j].size <= 256<<10
		if a != b {
			return a
		}
		return out[i].size < out[j].size
	})
	return out
}

func dlRestore(m *manifest.Manifest, c string) *manifest.Restore {
	var r *manifest.Restore
	m.View(func(m *manifest.Manifest) { r = m.Get(c).Restores[manifest.KindPinata] })
	return r
}

// textFormsOf lists the texts a CID's content can be listed under.
func textFormsOf(c cid.Cid) []string {
	out := []string{c.String(), cid.NewCidV1(c.Type(), c.Hash()).String()}
	if c.Type() == cid.DagProtobuf {
		out = append(out, cid.NewCidV0(c.Hash()).String())
	}
	return out
}

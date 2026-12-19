package wallet

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/testutil"
)

// fp makes a string shaped like a CIP-14 fingerprint.
func fp(n int) string { return fmt.Sprintf("asset1%s%d%d", strings.Repeat("q", 36), n+1, n+1) }

type fakeNet struct {
	t   *testing.T
	dag *testutil.MemDAG

	mu  sync.Mutex
	raw map[string]int // raw block requests by CID
	car map[string]int // CAR requests by CID
}

func (f *fakeNet) count() (raw, car int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, n := range f.raw {
		raw += n
	}
	for _, n := range f.car {
		car += n
	}
	return raw, car
}

func newFakeNet(t *testing.T, dag *testutil.MemDAG, pinata map[string]bool) (gw, router string, f *fakeNet) {
	f = &fakeNet{t: t, dag: dag, raw: map[string]int{}, car: map[string]int{}}
	g := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		c, err := cid.Decode(strings.TrimPrefix(r.URL.Path, "/ipfs/"))
		if err != nil {
			t.Errorf("gateway asked for %q", r.URL.Path)
			http.Error(rw, "bad", 400)
			return
		}
		data, err := dag.Get(c)
		switch r.URL.Query().Get("format") {
		case "raw":
			f.mu.Lock()
			f.raw[c.String()]++
			f.mu.Unlock()
			if err != nil {
				http.Error(rw, "not found", 404)
				return
			}
			rw.Header().Set("Content-Type", "application/vnd.ipld.raw")
			rw.Write(data)
		case "car":
			f.mu.Lock()
			f.car[c.String()]++
			f.mu.Unlock()
			if err != nil {
				http.Error(rw, "not found", 404)
				return
			}
			rw.Header().Set("Content-Type", "application/vnd.ipld.car; version=1")
			rw.Write(testutil.CAR(t, dag, c))
		default:
			t.Errorf("gateway request %q", r.URL.String())
		}
	}))
	t.Cleanup(g.Close)
	rt := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		c, _ := cid.Decode(strings.TrimPrefix(r.URL.Path, "/routing/v1/providers/"))
		if c.Defined() && pinata[canonical(c)] {
			rw.Write([]byte(`{"Providers":[{"Schema":"peer","ID":"12D3KooWp","Addrs":["/dnsaddr/bitswap.pinata.cloud"]}]}`))
			return
		}
		http.Error(rw, "", 404)
	}))
	t.Cleanup(rt.Close)
	return g.URL, rt.URL, f
}

func ipfsRef(field string, c cid.Cid, path, media string) refRecord {
	return refRecord{Field: field, Class: "ipfs", CID: c.String(), Path: path, MediaType: media, Value: "ipfs://" + c.String()}
}

func writeScan(t *testing.T, recs []record) string {
	t.Helper()
	var b bytes.Buffer
	for _, r := range recs {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(append(line, '\n'))
	}
	path := filepath.Join(t.TempDir(), "scan.jsonl")
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readCSV(t *testing.T, path string) []map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, r := range rows[1:] {
		m := map[string]string{}
		for i, h := range rows[0] {
			m[h] = r[i]
		}
		out = append(out, m)
	}
	return out
}

func findRow(t *testing.T, rows []map[string]string, fingerprint, field string) map[string]string {
	t.Helper()
	for _, r := range rows {
		if r["fingerprint"] == fingerprint && r["field"] == field {
			return r
		}
	}
	t.Fatalf("index.csv has no row for %s %s", fingerprint, field)
	return nil
}

func withHeader(head []byte, seed int64, n int) []byte {
	return append(append([]byte(nil), head...), testutil.RandomBytes(seed, n)...)
}

func TestBackupWallet(t *testing.T) {
	zero := time.Duration(0)
	testPace = &zero
	t.Cleanup(func() { testPace = nil })

	dag := testutil.NewMemDAG()
	pngA := withHeader([]byte("\x89PNG\r\n\x1a\n"), 1, 600_000)
	a := testutil.ImportFile(t, dag, pngA, testutil.KuboDefault)
	jpgB := withHeader([]byte("\xff\xd8\xff\xe0"), 2, 1000)
	b := testutil.ImportFile(t, dag, jpgB, testutil.KuboDefault)
	gif := withHeader([]byte("GIF89a"), 3, 900)
	folder := testutil.ImportDir(t, dag, map[string][]byte{"pic 1.png": gif, "readme.txt": []byte("hello")})
	html := []byte("<!DOCTYPE html><html><body><script>alert(1)</script></body></html>")
	shardFiles := map[string][]byte{}
	for i := range 20 {
		shardFiles[fmt.Sprintf("f%02d", i)] = testutil.RandomBytes(int64(100+i), 50)
	}
	shardFiles["page.html"] = html
	sharded := testutil.ImportShardedDir(t, dag, shardFiles, 8)
	missing := testutil.ImportFile(t, testutil.NewMemDAG(), testutil.RandomBytes(4, 500), testutil.KuboDefault)
	large := testutil.ImportFile(t, dag, testutil.RandomBytes(5, 3_000_000), testutil.KuboDefault)
	otherText := []byte("a text file only a top-level src names\n")
	other := testutil.ImportFile(t, dag, otherText, testutil.KuboDefault)
	extraPNG := withHeader([]byte("\x89PNG\r\n\x1a\n"), 6, 300)
	extra := testutil.ImportFile(t, dag, extraPNG, testutil.KuboDefault)
	aV1 := cid.NewCidV1(cid.DagProtobuf, a.Hash())

	svg := `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`
	dataSVG := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svg))

	recs := []record{
		{Fingerprint: fp(1), FingerprintMatches: true, PolicyID: "p1", AssetName: "01", Name: "One", References: []refRecord{
			ipfsRef("image", a, "", "image/png"),
			ipfsRef("files[0].src", b, "", "image/png"),
			ipfsRef("files[1].src", a, "", "image/png"),
		}},
		{Fingerprint: fp(2), FingerprintMatches: true, PolicyID: "p1", AssetName: "02", Name: "Two", References: []refRecord{
			ipfsRef("image", folder, "pic%201.png", ""),
			ipfsRef("files[0].src", sharded, "page.html", "text/html"),
			{Field: "extra.portal", Class: "ipfs", CID: extra.String(), DatumExtra: true, Value: "ipfs://" + extra.String()},
		}},
		{Fingerprint: fp(3), FingerprintMatches: true, PolicyID: "p1", AssetName: "03", Name: "Three", References: []refRecord{
			ipfsRef("image", missing, "", "image/png"),
			ipfsRef("files[0].src", large, "", "video/mp4"),
			ipfsRef("src", other, "", ""),
			ipfsRef("files[1].src", folder, "no such file", ""),
		}},
		{Fingerprint: fp(4), FingerprintMatches: true, PolicyID: "p1", AssetName: "04", Name: "Four", References: []refRecord{
			{Field: "image", Class: "data", DataType: "image/svg+xml", Value: dataSVG},
			{Field: "files[0].src", Class: "web", Value: "https://example.invalid/a.png"},
			{Field: "files[1].src", Class: "arweave", Value: "ar://abc"},
		}},
		{Fingerprint: fp(5), FingerprintMatches: false, PolicyID: "p1", AssetName: "05", Name: "Five", References: []refRecord{
			ipfsRef("image", b, "", ""),
		}},
		{Fingerprint: fp(6), FingerprintMatches: true, PolicyID: "p1", AssetName: "06", Name: `=HYPERLINK("http://x")`, References: []refRecord{
			ipfsRef("image", aV1, "", ""),
		}},
	}
	in := writeScan(t, recs)
	gw, rt, net := newFakeNet(t, dag, map[string]bool{canonical(a): true})
	dir := filepath.Join(t.TempDir(), "work")

	run := func(extra ...string) string {
		t.Helper()
		var out, errb bytes.Buffer
		args := append([]string{"backup", "-dir", dir, "-gateways", gw, "-router", rt, "-max-size", "2MB",
			"-check-workers", "3", "-concurrency", "2", "-web=false"}, extra...)
		if code := realMain(args, strings.NewReader(""), &out, &errb); code != 0 {
			t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errb.String())
		}
		return out.String()
	}
	out := run("-in", in)

	media := filepath.Join(dir, mediaDirName)
	mustContent := func(name string, want []byte) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(media, name))
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s holds other bytes than the content", name)
		}
	}
	mustContent(fp(1)+"_image.png", pngA)
	mustContent(fp(1)+"_file0.jpg", jpgB)
	mustContent(fp(2)+"_image.gif", gif)
	mustContent(fp(2)+"_file0.html", html)
	mustContent(fp(4)+"_image.svg", []byte(svg))
	mustContent(fp(6)+"_image.png", pngA)
	s1, _ := os.Stat(filepath.Join(media, fp(1)+"_image.png"))
	s6, _ := os.Stat(filepath.Join(media, fp(6)+"_image.png"))
	if !os.SameFile(s1, s6) {
		t.Error("the same content under two names is not a hard link")
	}
	entries, _ := os.ReadDir(media)
	if len(entries) != 6 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("media holds %v, want exactly the six named files", names)
	}

	rows := readCSV(t, filepath.Join(dir, indexName))
	check := func(fingerprint, field, wantPrefix string) map[string]string {
		t.Helper()
		r := findRow(t, rows, fingerprint, field)
		if !strings.HasPrefix(r["status"], wantPrefix) {
			t.Errorf("%s %s: status %q, want %q", fingerprint, field, r["status"], wantPrefix)
		}
		return r
	}
	if r := check(fp(1), "files[0].src", stSaved); !strings.Contains(r["type_note"], "another type than declared") {
		t.Errorf("a JPEG declared as PNG: type note %q", r["type_note"])
	}
	check(fp(1), "files[1].src", stSameAsImage)
	if r := check(fp(1), "image", stSaved); !strings.Contains(r["note"], "Pinata") {
		t.Errorf("announcement not noted: %q", r["note"])
	}
	if r := check(fp(2), "files[0].src", stSaved); r["can_run_script"] != "yes" {
		t.Error("HTML not marked as able to run script")
	}
	check(fp(2), "extra.portal", selListed)
	check(fp(3), "image", "not found")
	check(fp(3), "files[0].src", "left out")
	check(fp(3), "src", selListed)
	check(fp(3), "files[1].src", "path not followed")
	if r := check(fp(4), "image", stInline); r["can_run_script"] != "yes" {
		t.Error("SVG not marked as able to run script")
	}
	check(fp(4), "files[0].src", stWebOff)
	check(fp(4), "files[1].src", stArweave)
	check(fp(5), "image", stNoName)
	if r := findRow(t, rows, fp(6), "image"); !strings.HasPrefix(r["name"], "'=") {
		t.Errorf("a name that is a formula is written %q", r["name"])
	}

	others := readCSV(t, filepath.Join(dir, othersName))
	if len(others) != 2 {
		t.Fatalf("others.csv has %d rows, want 2", len(others))
	}
	for _, r := range others {
		if r["found"] != "yes" {
			t.Errorf("others.csv row %v not found", r)
		}
	}

	if _, err := os.Stat(blockPath(filepath.Join(dir, blocksDirName), folder)); err != nil {
		t.Error("the folder block on the path was not kept")
	}
	if _, err := os.Stat(filepath.Join(dir, "cars", large.String()+".car")); err == nil {
		t.Error("the file over the size limit was backed up")
	}
	net.mu.Lock()
	if net.car[b.String()] != 0 {
		t.Error("a single-block file was asked for again as a CAR")
	}
	if net.car[a.String()]+net.car[aV1.String()] != 1 {
		t.Errorf("the two forms of one CID were fetched %d times", net.car[a.String()]+net.car[aV1.String()])
	}
	net.mu.Unlock()

	rep, _ := os.ReadFile(filepath.Join(dir, reportName))
	t.Logf("first run's output:\n%s", out)
	for _, want := range []string{"NOT FOUND (1)", "LEFT OUT FOR SIZE (1)", "PATH INTO A FOLDER NOT FOLLOWED (1)", "announced by Pinata only"} {
		if !bytes.Contains(rep, []byte(want)) {
			t.Errorf("report lacks %q:\n%s", want, rep)
		}
	}

	// A second run asks nothing again and changes nothing.
	raw1, car1 := net.count()
	out = run()
	if raw2, car2 := net.count(); raw2 != raw1 || car2 != car1 {
		t.Errorf("a second run sent %d raw and %d CAR requests more", raw2-raw1, car2-car1)
	}
	if !strings.Contains(out, "Check: 0 of") {
		t.Errorf("second run checked again:\n%s", out)
	}

	// Asked for, the references outside image, files and logo are saved.
	run("-other", "all")
	mustContent(fp(3)+"_other1.txt", otherText)
	mustContent(fp(2)+"_other1.png", extraPNG)
}

func TestBackupOtherFromFile(t *testing.T) {
	c := cid.MustParse("QmXoypizjW3WknFiJnKLwHCnL72vedxjQkDDP1mXWo6uco")
	path := filepath.Join(t.TempDir(), "pick.csv")
	os.WriteFile(path, []byte("reference,found\nipfs://"+c.String()+"/a%20b.png,yes\n"), 0o600)
	choose, err := otherChoice(path)
	if err != nil {
		t.Fatal(err)
	}
	if !choose(targetKey(c, []string{"a b.png"})) || choose(targetKey(c, nil)) {
		t.Fatal("the file's reference was not read as written")
	}
	os.WriteFile(path, []byte("abandon ability able about above absent absorb abstract absurd abuse access accident\n"), 0o600)
	if _, err := otherChoice(path); err == nil || strings.Contains(err.Error(), "abandon") {
		t.Fatalf("err = %v, want a refusal that does not echo the line", err)
	}
}

func TestSplitPath(t *testing.T) {
	for in, want := range map[string]string{
		"a%20b.png":     "a b.png",
		"dir/x.png/":    "dir|x.png",
		"%2541":         "%41",
		"":              "",
		"a//b":          "a|b",
		"caf%C3%A9.png": "caf\u00e9.png",
	} {
		segs, err := splitPath(in)
		if err != nil || strings.Join(segs, "|") != want {
			t.Errorf("splitPath(%q) = %q, %v; want %q", in, segs, err, want)
		}
	}
	for _, bad := range []string{"..", "a/../b", "%zz", "a\u2026", "%00"} {
		if _, err := splitPath(bad); err == nil {
			t.Errorf("splitPath(%q) accepted", bad)
		}
	}
}

func TestRoleOf(t *testing.T) {
	for _, tc := range []struct {
		field string
		extra bool
		role  string
		n     int
	}{
		{"image", false, roleImage, 0},
		{"asset.ipfs", false, roleImage, 0},
		{"files[3].src", false, roleFile, 3},
		{"asset.gallery[2].ipfs", false, roleFile, 2},
		{"files.src", false, roleFile, 0},
		{"logo", false, roleLogo, 0},
		{"image", true, roleOther, 0},
		{"src", false, roleOther, 0},
		{"image#2", false, roleOther, 0},
		{"files[99999].src", false, roleOther, 0},
	} {
		role, n := roleOf(tc.field, tc.extra)
		if role != tc.role || n != tc.n {
			t.Errorf("roleOf(%q, %v) = %s %d, want %s %d", tc.field, tc.extra, role, n, tc.role, tc.n)
		}
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"100MB": 100_000_000, "1.5gb": 1_500_000_000, "2000": 2000, "0": 0, "10 KB": 10_000} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "-1MB", "lots", "1e20"} {
		if _, err := parseSize(bad); err == nil {
			t.Errorf("parseSize(%q) accepted", bad)
		}
	}
}

func TestDecodeDataURI(t *testing.T) {
	for _, tc := range []struct{ in, want, typ string }{
		{"data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte("<svg/>")), "<svg/>", "image/svg+xml"},
		{"data:image/svg+xml;base64," + base64.RawStdEncoding.EncodeToString([]byte("<svg />")), "<svg />", "image/svg+xml"},
		{"DATA:text/plain,hello%20world", "hello world", "text/plain"},
		{"data:;base64,aGk=\n", "hi", ""},
	} {
		got, typ, err := decodeDataURI(tc.in)
		if err != nil || string(got) != tc.want || typ != tc.typ {
			t.Errorf("decodeDataURI(%q) = %q %q %v", tc.in, got, typ, err)
		}
	}
	for _, bad := range []string{"data:image/png;base64", "data:x;base64,!!!", "https://x", "data:\u2026"} {
		if _, _, err := decodeDataURI(bad); err == nil {
			t.Errorf("decodeDataURI(%q) accepted", bad)
		}
	}
}

func TestPublicAddr(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.139", "172.16.0.1", "169.254.169.254", "100.64.1.1",
		"0.0.0.0", "::1", "fe80::1", "fc00::1", "::ffff:192.168.1.1", "224.0.0.1", "255.255.255.255", "2001:db8::1"} {
		if publicAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s counted as public", a)
		}
	}
	for _, a := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"} {
		if !publicAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s not counted as public", a)
		}
	}
}

func TestWebCopyRefusesTheLocalNetwork(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		t.Error("the program reached a server on this machine")
	}))
	defer srv.Close()
	_, _, err := fetchWeb(context.Background(), webClient(5*time.Second), srv.URL, 1000)
	if !errors.Is(err, errNotPublic) {
		t.Fatalf("err = %v, want errNotPublic", err)
	}
	for _, link := range []string{"http://example.com/a.png", "https://user:pw@example.com/a", "file:///etc/passwd"} {
		if _, _, err := fetchWeb(context.Background(), webClient(5*time.Second), link, 1000); err == nil {
			t.Errorf("%s fetched", link)
		}
	}
}

func TestSafeCell(t *testing.T) {
	for in, want := range map[string]string{"=1+1": "'=1+1", "+x": "'+x", "-x": "'-x", "@x": "'@x", "ok": "ok", "a\x1b[31mb": "a [31mb"} {
		if got := safeCell(in); got != want {
			t.Errorf("safeCell(%q) = %q, want %q", in, got, want)
		}
	}
}

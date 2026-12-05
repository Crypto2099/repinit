//go:build live

package restore_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/restore"
)

// TestFilebaseLive pins three CIDs from an existing backup folder in the
// Filebase bucket that REPINIT_FILEBASE_TOKEN belongs to, reads them back and
// checks them, and logs the raw shape of each answer the destination relies
// on. It reads the backup folder in REPINIT_FILEBASE_CARS and never writes
// to it. Nothing is unpinned. The token is never logged.
//
// REPINIT_FILEBASE_URL points it at another RPC address, such as a scratch
// Kubo node, to try the test itself; the calls to Filebase's other services
// are then left out.
func TestFilebaseLive(t *testing.T) {
	token := os.Getenv("REPINIT_FILEBASE_TOKEN")
	dir := os.Getenv("REPINIT_FILEBASE_CARS")
	if token == "" || dir == "" {
		t.Skip("set REPINIT_FILEBASE_TOKEN and REPINIT_FILEBASE_CARS")
	}
	// Everything logged goes through redact: the token, and each part of
	// it if it decodes to several.
	secrets := []string{token}
	if raw, err := base64.StdEncoding.DecodeString(token); err == nil {
		for _, part := range strings.Split(string(raw), ":") {
			if len(part) >= 8 {
				secrets = append(secrets, part)
			}
		}
	}
	redact := func(s string) string {
		for _, x := range secrets {
			s = strings.ReplaceAll(s, x, "<token>")
		}
		return s
	}
	logf := func(format string, a ...any) {
		t.Helper()
		t.Log(redact(sprintf(format, a...)))
	}
	errorf := func(format string, a ...any) {
		t.Helper()
		t.Error(redact(sprintf(format, a...)))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	// The token's shape, without the token: some services encode the key,
	// secret and bucket in it.
	if raw, err := base64.StdEncoding.DecodeString(token); err == nil {
		parts := strings.Split(string(raw), ":")
		logf("token: base64, %d colon-separated parts when decoded", len(parts))
		if len(parts) == 3 && regexp.MustCompile(`^[a-z0-9-]{3,63}$`).MatchString(parts[2]) {
			logf("token: third part looks like a bucket name: %s", parts[2])
		}
	} else {
		logf("token: not standard base64 (%d characters)", len(token))
	}

	picks := pickCARs(t, dir)
	for _, p := range picks {
		logf("picked %s: %d bytes on disk, state %s", p.cid, p.size, p.state)
	}

	raw := func(name, method, url string, body io.Reader, ctype, auth string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, url, body)
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		start := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			logf("%s: error after %s: %v", name, time.Since(start).Round(time.Millisecond), err)
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		shown := string(b)
		if len(shown) > 400 {
			shown = shown[:400] + "..."
		}
		if !isText(b) {
			shown = sprintf("(%d bytes of binary data)", len(b))
		}
		logf("%s: HTTP %d in %s, Content-Type %q, %d bytes: %s", name, resp.StatusCode,
			time.Since(start).Round(time.Millisecond), resp.Header.Get("Content-Type"), len(b), shown)
	}
	base := restore.FilebaseRPC
	if u := os.Getenv("REPINIT_FILEBASE_URL"); u != "" {
		base = u
	}
	rpc := base + "/api/v0/"
	notPinned := cid.NewCidV0(must(multihash.Sum([]byte("repinit live check: not pinned anywhere"), multihash.SHA2_256, -1)))

	// Raw answers, before the destination code is involved.
	raw("version", "POST", rpc+"version", nil, "", token)
	raw("version, wrong token", "POST", rpc+"version", nil, "", "wrong-token")
	raw("version, no token", "POST", rpc+"version", nil, "", "")
	raw("pin/ls, wrong token", "POST", rpc+"pin/ls?arg="+picks[0].cid+"&type=recursive", nil, "", "wrong-token")
	raw("pin/ls, not pinned", "POST", rpc+"pin/ls?arg="+notPinned.String()+"&type=recursive", nil, "", token)
	raw("pin/ls, not pinned, no type", "POST", rpc+"pin/ls?arg="+notPinned.String(), nil, "", token)
	raw("pin/ls, before import", "POST", rpc+"pin/ls?arg="+picks[0].cid+"&type=recursive", nil, "", token)
	{
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		part, _ := mw.CreateFormFile("file", filepath.Base(picks[0].path))
		f, err := os.Open(picks[0].path)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(part, f)
		f.Close()
		mw.Close()
		raw("dag/import (raw)", "POST", rpc+"dag/import?pin-roots=true", &buf, mw.FormDataContentType(), token)
	}
	raw("pin/ls, after import", "POST", rpc+"pin/ls?arg="+picks[0].cid+"&type=recursive", nil, "", token)
	raw("pin/ls, after import, no type", "POST", rpc+"pin/ls?arg="+picks[0].cid, nil, "", token)
	raw("block/get of the root", "POST", rpc+"block/get?arg="+picks[0].cid, nil, "", token)
	raw("block/get, not held", "POST", rpc+"block/get?arg="+notPinned.String(), nil, "", token)
	if base == restore.FilebaseRPC {
		raw("pinning service API", "GET", "https://api.filebase.io/v1/ipfs/pins?cid="+picks[0].cid, nil, "", token)
		raw("public gateway CAR", "GET", "https://ipfs.filebase.io/ipfs/"+picks[0].cid+"?format=car", nil, "", "")
	}

	// The destination as the wizard uses it.
	d := restore.NewFilebase(base, token)
	if err := d.Probe(ctx); err != nil {
		errorf("Probe: %v", err)
	}
	tmp := t.TempDir()
	for i, p := range picks {
		c := cid.MustParse(p.cid)
		start := time.Now()
		if err := d.Put(ctx, c, p.path); err != nil {
			errorf("Put %s: %v", p.cid, err)
			continue
		}
		put := time.Since(start)
		start = time.Now()
		st, err := d.Check(ctx, c, tmp, 0)
		if err != nil {
			errorf("Check %s: %v", p.cid, err)
			continue
		}
		logf("pick %d: Put %s, Check %s: %d blocks, %d bytes, all verified", i, put.Round(time.Millisecond),
			time.Since(start).Round(time.Millisecond), st.Blocks, st.Bytes)
		ok, err := d.Pinned(ctx, c)
		if err != nil || !ok {
			errorf("Pinned %s = %v, %v", p.cid, ok, err)
		}
	}
	// Sending the same CAR again.
	if err := d.Put(ctx, cid.MustParse(picks[0].cid), picks[0].path); err != nil {
		errorf("Put again: %v", err)
	} else {
		logf("Put of the same CAR again: accepted")
	}
	if ok, err := d.Pinned(ctx, notPinned); err != nil || ok {
		errorf("Pinned of a CID nobody pinned = %v, %v", ok, err)
	}
	if err := restore.NewFilebase(base, "wrong-token").Probe(ctx); !restore.TokenRefused(err) {
		errorf("a wrong token was not read as refused: %v", err)
	} else {
		logf("wrong token: %v", err)
	}
}

type pick struct {
	cid, path, state string
	size             int64
}

// pickCARs chooses the smallest and largest backups in the folder, and
// one whose Blockfrost state is not pinned if there is one.
func pickCARs(t *testing.T, dir string) []pick {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Pins []struct {
			CID    string `json:"cid"`
			State  string `json:"state"`
			Backup *struct {
				Status string `json:"status"`
				CAR    string `json:"car"`
			} `json:"backup"`
		} `json:"pins"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	var all []pick
	for _, p := range m.Pins {
		if p.Backup == nil || p.Backup.Status != "ok" {
			continue
		}
		path := filepath.Join(dir, filepath.FromSlash(p.Backup.CAR))
		fi, err := os.Stat(path)
		if err != nil {
			continue
		}
		all = append(all, pick{cid: p.CID, path: path, state: p.State, size: fi.Size()})
	}
	if len(all) == 0 {
		t.Fatal("no backed-up CIDs in " + dir)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].size < all[j].size })
	out := []pick{all[0], all[len(all)-1]}
	for _, p := range all[1 : len(all)-1] {
		if p.state != "pinned" {
			return append(out, p)
		}
	}
	if len(all) > 2 {
		out = append(out, all[len(all)/2])
	}
	return out
}

func isText(b []byte) bool {
	for _, c := range b {
		if c < 0x20 && c != '\n' && c != '\r' && c != '\t' {
			return false
		}
	}
	return true
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func sprintf(format string, a ...any) string { return strings.TrimSpace(fmt.Sprintf(format, a...)) }

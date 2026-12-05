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
	if !strings.Contains(string(rep), "NOT PINNED AT BLOCKFROST, AND NOT FOUND (1)") {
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

package wallet

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crypto2099/repinit/internal/koios"
	"github.com/crypto2099/repinit/internal/testutil"
)

func TestRouteSortsAddresses(t *testing.T) {
	stakes, payments, sent, notes, err := Route(ScanOptions{Addresses: []string{base1, enter}})
	if err != nil {
		t.Fatal(err)
	}
	if len(stakes) != 1 || stakes[0] != stake1 || len(payments) != 1 || payments[0] != enter {
		t.Errorf("stakes %v, payments %v", stakes, payments)
	}
	if len(sent) != 2 || sent[0] != stake1 || sent[1] != enter || len(notes) != 2 {
		t.Errorf("sent %v, notes %v", sent, notes)
	}
	if _, _, _, _, err := Route(ScanOptions{Addresses: []string{"nonsense"}}); err == nil {
		t.Error("an entry that is no address was accepted")
	}
}

// A session's scan keeps scan.jsonl and scan.txt, and no address is in
// scan.txt: the addresses are shown by the caller, not by the scan.
func TestSessionScanKeepsFilesWithoutAddresses(t *testing.T) {
	f := testutil.NewWallet(t)
	srv := httptest.NewServer(f)
	defer srv.Close()
	dir := t.TempDir()
	var out bytes.Buffer
	s, err := OpenSession(Options{Dir: dir}, &out)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c := koios.New("")
	c.BaseURL = srv.URL
	res, err := s.Scan(context.Background(), c, ScanOptions{Addresses: []string{base1}, History: 50})
	if err != nil {
		t.Fatal(err)
	}
	if res.Assets == 0 {
		t.Error("no assets counted")
	}
	for _, name := range []string{scanCopyName, scanTextName} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || len(b) == 0 {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(string(b), base1) || strings.Contains(string(b), stake1) {
			t.Errorf("%s holds an address", name)
		}
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, "*.new")); len(matches) != 0 {
		t.Errorf("left behind: %v", matches)
	}
	c2, err := s.ReadScan()
	if err != nil || c2.Assets != res.Assets {
		t.Errorf("ReadScan: %+v, %v", c2, err)
	}
}

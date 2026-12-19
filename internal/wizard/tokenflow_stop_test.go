package wizard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/crypto2099/repinit/internal/backup"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/testutil"
	"github.com/crypto2099/repinit/internal/wallet"
)

// failing wraps the wallet session and fails one step the way a full disk
// does.
type failing struct {
	flowSession
	backup, naming, check bool
	// namingErr, when set, is what naming the files fails with.
	namingErr error
}

func (f failing) Backup(ctx context.Context, bo wallet.BackupOptions) (backup.Result, error) {
	if f.backup {
		return backup.Result{Total: 4, Remaining: 4, Stopped: fmt.Errorf("%w: write: no space left on device", fsutil.ErrDiskFull)}, nil
	}
	return f.flowSession.Backup(ctx, bo)
}

func (f failing) Check(ctx context.Context, co wallet.CheckOptions) error {
	if f.check {
		return fmt.Errorf("the check stopped: could not keep block on disk: %w", syscall.ENOSPC)
	}
	return f.flowSession.Check(ctx, co)
}

func (f failing) NameFiles(ctx context.Context) error {
	if f.namingErr != nil {
		return f.namingErr
	}
	if f.naming {
		return fmt.Errorf("%w: write: no space left on device", fsutil.ErrDiskFull)
	}
	return f.flowSession.NameFiles(ctx)
}

// A full disk while saving, and while naming the files, stops the run in
// plain words. No report is written, and the index, which would say what was
// saved, is not either.
func TestWalletFlowStopsOnAFullDisk(t *testing.T) {
	for _, tc := range []struct {
		name           string
		backup, naming bool
	}{{"saving", true, false}, {"naming", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newFlowWallet(t, 0)
			dir := t.TempDir()
			opt := w.options(t, dir)
			opt.sessionHook = func(s *wallet.Session) flowSession {
				return failing{flowSession: s, backup: tc.backup, naming: tc.naming}
			}
			out, err := runFlow(t, opt, consent+"y\n")
			if !errors.Is(err, errStopped) {
				t.Fatalf("Run = %v\n%s", err, out)
			}
			need(t, out, "The disk holding the backup folder is full.", "Free up space", "No report was written yet")
			for _, bad := range []string{"\nReport\n", "Saved: "} {
				if strings.Contains(out, bad) {
					t.Errorf("the run went on as if it had finished (%q):\n%s", bad, out)
				}
			}
			for _, f := range []string{"report.txt", "index.csv"} {
				if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
					t.Errorf("%s was written", f)
				}
			}
		})
	}
}

// A full disk while the check keeps its answers stops the check, in plain
// words, and goes no further.
func TestWalletFlowStopsWhenTheCheckCannotKeepItsAnswers(t *testing.T) {
	w := newFlowWallet(t, 0)
	opt := w.options(t, t.TempDir())
	opt.sessionHook = func(s *wallet.Session) flowSession { return failing{flowSession: s, check: true} }
	out, err := runFlow(t, opt, consent)
	if !errors.Is(err, errStopped) {
		t.Fatalf("Run = %v\n%s", err, out)
	}
	need(t, out, "The disk holding the backup folder is full.")
	if strings.Contains(out, "Step 6 of 7") {
		t.Errorf("the run went on:\n%s", out)
	}
}

// proxy forwards to target and calls hook with each request first.
func proxy(t *testing.T, target string, hook func(*http.Request)) string {
	t.Helper()
	u, _ := url.Parse(target)
	rp := httputil.NewSingleHostReverseProxy(u)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		hook(r)
		rp.ServeHTTP(rw, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Ctrl-C during the check stops it in the wizard's words, rewrites no
// report, and the next run continues without asking Koios again.
func TestWalletFlowInterruptedDuringTheCheckContinuesNextTime(t *testing.T) {
	w := newFlowWallet(t, 0)
	dir := t.TempDir()
	opt := w.options(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	opt.Router = proxy(t, w.rt, func(*http.Request) { once.Do(cancel) })
	var out bytes.Buffer
	err := Run(ctx, NewTestUI(strings.NewReader(consent), &out), opt)
	if err != errInterrupted {
		t.Fatalf("Run = %v\n%s", err, out.String())
	}
	need(t, out.String(), "The check was interrupted and nothing more was sent.", "Run the program again with the same folder to continue.")
	if strings.Contains(out.String(), "Step 6 of 7") {
		t.Errorf("the run went on:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "report.txt")); err == nil {
		t.Error("a report was written for a run that did not end")
	}
	asked := koiosRequests(w.koios)
	o2, err := runFlow(t, w.options(t, dir), "\n\n\ny\n")
	if err != nil {
		t.Fatalf("second run: %v\n%s", err, o2)
	}
	need(t, o2, "Checked 5 files:", "Report")
	if n := koiosRequests(w.koios); n != asked {
		t.Errorf("the second run sent %d requests to Koios", n-asked)
	}
}

// Ctrl-C during the saving stops it in the wizard's words and writes no
// report; the next run saves the rest.
func TestWalletFlowInterruptedDuringTheSavingContinuesNextTime(t *testing.T) {
	w := newFlowWallet(t, 0)
	dir := t.TempDir()
	opt := w.options(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	opt.Gateways = []string{proxy(t, w.gw, func(r *http.Request) {
		if r.URL.Query().Get("format") == "car" {
			once.Do(cancel)
		}
	})}
	opt.Other = "none"
	var out bytes.Buffer
	err := Run(ctx, NewTestUI(strings.NewReader(consent), &out), opt)
	if err != errInterrupted {
		t.Fatalf("Run = %v\n%s", err, out.String())
	}
	need(t, out.String(), "The run was interrupted.", "No report was written yet")
	if _, err := os.Stat(filepath.Join(dir, "report.txt")); err == nil {
		t.Error("a report was written for a run that did not end")
	}
	opt = w.options(t, dir)
	opt.Other = "none"
	o2, err := runFlow(t, opt, "\n\nn\n")
	if err != nil {
		t.Fatalf("second run: %v\n%s", err, o2)
	}
	need(t, o2, "Report", "Saved: 3 files")
}

// Content over 4 GB on a FAT32 drive is left out with that reason, however
// the user answers, and never reaches the disk.
func TestWalletFlowLeavesOutWhatAFat32DriveCannotHold(t *testing.T) {
	w := newFlowWallet(t, 5<<30)
	dir := t.TempDir()
	opt := w.options(t, dir)
	opt.FileSystem = func(string) string { return "FAT32" }
	out, err := runFlow(t, opt, consent+"y\nn\n")
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out)
	}
	need(t, out,
		"1 of them is over 4 GB. This drive is formatted as FAT32",
		"Left out because the drive's format cannot hold them: 1 file",
	)
	if strings.Contains(out, "NOT SAVED") {
		t.Errorf("a file the drive cannot hold was tried:\n%s", out)
	}
	rep, _ := os.ReadFile(filepath.Join(dir, "report.txt"))
	need(t, string(rep), "too large for the format of the drive", "NTFS or exFAT")
	// On any other drive the question is not about the format.
	opt = w.options(t, t.TempDir())
	opt.FileSystem = func(string) string { return "NTFS" }
	out, _ = runFlow(t, opt, consent+"n\nn\n")
	if strings.Contains(out, "FAT32") {
		t.Errorf("the drive's format was mentioned:\n%s", out)
	}
}

// The user's own node: the words say what it does with the files, and the
// check asks it for blocks nothing else has.
func TestWalletFlowNodeQuestionSaysWhatTheNodeDoes(t *testing.T) {
	w := newFlowWallet(t, 0)
	node := testutil.NewFakeKubo(t)
	dir := t.TempDir()
	opt := w.options(t, dir)
	opt.Kubo = ""
	opt.LocalNode = node.URL()
	out, err := runFlow(t, opt, consent+"\n\nn\ny\n")
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out)
	}
	need(t, out,
		"A file your node finds stays pinned on it and takes space there",
		"This program unpins and deletes nothing on your node.",
		"anyone who asks for one",
		"Found an IPFS node on this computer",
		"Use it? [Y/n]",
		"Files your IPFS node has to find stay pinned on it: up to",
	)
	node.Mu.Lock()
	n := node.BlockGets
	node.Mu.Unlock()
	if n == 0 {
		t.Error("the node was never asked for the file nobody else has")
	}
}

// A user who has no gateway and no node is told there is nowhere to look,
// before anything is checked.
func TestWalletFlowWithNowhereToLookSaysSo(t *testing.T) {
	w := newFlowWallet(t, 0)
	opt := w.options(t, t.TempDir())
	opt.Gateways = []string{}
	out, err := runFlow(t, opt, consent)
	if err != nil {
		t.Fatal(err)
	}
	need(t, out, "There is nowhere to look for the files")
	if strings.Contains(out, "Step 5 of 7") {
		t.Errorf("a check was started:\n%s", out)
	}
}

// -other answers the question in advance: none leaves the download out
// without asking, all or a file of references saves it.
func TestWalletFlowOtherAnsweredInAdvance(t *testing.T) {
	for _, tc := range []struct{ other, want string }{{"none", "Listed but not saved: 1 file"}, {"all", "Saved: 4 files"}} {
		t.Run(tc.other, func(t *testing.T) {
			w := newFlowWallet(t, 0)
			opt := w.options(t, t.TempDir())
			opt.Other = tc.other
			out, err := runFlow(t, opt, consent)
			if err != nil {
				t.Fatalf("Run: %v\n%s", err, out)
			}
			if strings.Contains(out, "Save them? [y/N]") {
				t.Errorf("the question was asked:\n%s", out)
			}
			need(t, out, tc.want)
		})
	}
	w := newFlowWallet(t, 0)
	list := filepath.Join(t.TempDir(), "others.txt")
	os.WriteFile(list, []byte(w.c["zip"].String()+"\n"), 0o600)
	opt := w.options(t, t.TempDir())
	opt.Other = list
	out, err := runFlow(t, opt, consent)
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out)
	}
	need(t, out, "Saved: 4 files")
	opt.Other = filepath.Join(t.TempDir(), "missing.txt")
	opt.Dir = t.TempDir()
	if out, err := runFlow(t, opt, consent); err == nil || !strings.Contains(out, "Cannot read the references to save") {
		t.Errorf("a missing file: %v\n%s", err, out)
	}
}

// The progress lines are one for every 100 files and one a minute, never one
// for each, with the time left once there is a rate to go by.
func TestCheckProgressIsNotOneLinePerFile(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	t0 := now
	tr := &tokenRun{u: NewTestUI(strings.NewReader(""), &out), logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		opt: Options{Now: func() time.Time { return now }}}
	tr.prog = &checkProgress{started: t0, lastShown: t0}
	for i := 1; i <= 250; i++ {
		now = now.Add(2 * time.Second)
		tr.onCheck(wallet.CheckEvent{Done: i, Total: 4637, Found: i%4 != 0})
	}
	lines := strings.Count(out.String(), "Checked ")
	if lines < 3 || lines > 12 {
		t.Errorf("%d progress lines:\n%s", lines, out.String())
	}
	need(t, out.String(), "Checked 100 of 4,637: 75 found, 25 not found, 0 not answered yet", "left.")
}

func TestApproxDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		20 * time.Second:             "a minute",
		25 * time.Minute:             "25 minutes",
		(1*60 + 56) * time.Minute:    "2 hours",
		(2*60 + 20) * time.Minute:    "2 and a half hours",
		4*time.Hour + 35*time.Minute: "4 and a half hours",
	} {
		if got := approxDuration(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
	if got := (&tokenRun{}).checkEstimate(4637); got != 4637*3*time.Second/2 {
		t.Errorf("estimate %v", got)
	}
}

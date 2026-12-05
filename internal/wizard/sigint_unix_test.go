//go:build unix

package wizard

import (
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/crypto2099/repinit/internal/testutil"
)

// Ctrl-C at a pin prompt ends the program, as at every other prompt: it is
// caught only while pinning runs. Here the test catches the signal itself,
// so the process survives, and the pinning run that starts after the prompt
// must not have been cancelled by it.
func TestCtrlCAtAPinPromptIsNotCaughtByThePinningRun(t *testing.T) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)
	bf := twoFiles(t)
	dir := t.TempDir()
	backedUpFolder(t, dir, bf)
	node := testutil.NewFakeKubo(t)
	interrupt := func() {
		syscall.Kill(syscall.Getpid(), syscall.SIGINT)
		select {
		case <-sig:
		case <-time.After(5 * time.Second):
			t.Error("SIGINT was not delivered")
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Enter to use the saved list; Ctrl-C, then Enter, at "Pin 2 backed-up
	// files on this node?".
	in := &steps{lines: []string{"", ""}, before: map[int]func(){1: interrupt}}
	out := runFrom(t, Options{Dir: dir, Kubo: node.URL(), BlockfrostURL: bf.URL, Filebase: "none"}, in)
	if !strings.Contains(out, "Pinned on your IPFS node and checked: 2 of 2.") || strings.Contains(out, "interrupted") {
		t.Errorf("a Ctrl-C at the prompt reached the pinning run:\n%s", out)
	}
}

package wizard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/crypto2099/repinit/internal/diskfree"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/kubo"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/report"
	"github.com/crypto2099/repinit/internal/restore"
)

// Where the wizard sends someone who wants a node of their own. Kubo is the
// node software; IPFS Desktop runs it as an app.
const (
	kuboInstallURL    = "https://docs.ipfs.tech/install/command-line/"
	desktopInstallURL = "https://docs.ipfs.tech/install/ipfs-desktop/"
)

// pinOnNode is step 5: pin every backed-up CID on the user's node, then read
// each one back and check it. CIDs an earlier run pinned there are checked
// to be still pinned. It returns a note for the report if the step could
// not run or stopped early.
func pinOnNode(ctx context.Context, u *UI, m *manifest.Manifest, kc *kubo.Client, declined bool, opt Options, logger *slog.Logger) string {
	if kc == nil {
		switch {
		case strings.EqualFold(opt.Kubo, "none"):
			u.Say("Not using an IPFS node, so nothing is pinned.")
		case declined:
			u.Say("You chose not to use the IPFS node on this computer, so nothing is pinned.")
			u.Say("To pin your files on it later, run the program again and answer yes.")
		default:
			u.Say("No IPFS node is connected, so nothing is pinned in this step. Your backups")
			u.Say("are safe in the backup folder either way.")
			u.Blank()
			u.Say("To keep your files on IPFS from a computer you control, run Kubo, the")
			u.Say("standard IPFS node software:")
			u.Say("  %s", kuboInstallURL)
			u.Say("If you would rather not use a terminal, IPFS Desktop runs Kubo as an app:")
			u.Say("  %s", desktopInstallURL)
			u.Say("Once your node is running, run this program again with the same folder. It")
			u.Say("pins the files from the backup folder, so nothing is downloaded again.")
		}
		return ""
	}
	backedUp := report.Tally(m).BackedUp
	if backedUp == 0 {
		u.Say("Nothing is backed up yet, so there is nothing to pin.")
		return ""
	}
	idCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	peer, err := kc.ID(idCtx)
	cancel()
	if err != nil {
		u.Say("Could not read the IPFS node's ID (%v), so nothing was pinned.", err)
		u.Say("Your backups are safe in the backup folder. Run the program again once the")
		u.Say("node is running.")
		logger.Warn("kubo id", "err", err)
		return "Nothing was pinned on your IPFS node: it did not give its ID (" + err.Error() + ").\n" +
			"Run the program again once the node is running."
	}
	dest := restore.Kubo{K: kc, PeerID: peer}

	u.Say("This copies each backed-up file into your IPFS node and pins it there, then")
	u.Say("reads it back from the node and checks it block by block. The backup folder")
	u.Say("is only read, never changed.")
	u.Blank()
	u.Say("Your node keeps the files it pins, but marketplaces and wallets can load")
	u.Say("them from it only while it is running and can be reached from the internet.")
	u.Say("To keep your files visible when it is not, also pin them with a service such")
	u.Say("as Filebase or Pinata. A later version of this program does that from the")
	u.Say("same backup folder.")
	u.Blank()

	// Files pinned here by an earlier run are asked about first, whatever
	// happens next, so none is counted as pinned without this run's word
	// from the node. Any the node has lost are recorded as failed and are
	// offered again with the rest.
	before, _, _ := pinCounts(m, dest.ID(), false)
	runCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if before > 0 && !opt.Reverify {
		u.Say("Checking that the %d files pinned on this node by an earlier run are still there.", before)
		res, err := restore.Run(runCtx, m, restore.Config{Dest: dest, Concurrency: opt.Concurrency, ConfirmOnly: true})
		if err != nil {
			u.Say("The check could not run: %v", err)
			logger.Error("restore confirm", "err", err)
			return "Checking the files pinned on your IPFS node could not run: " + err.Error()
		}
		logger.Info("restore confirm", "node", peer, "still", res.StillPinned, "lost", res.Lost, "unconfirmed", res.Unconfirmed)
		if res.Stopped != nil {
			return pinStopNote(res.Stopped)
		}
		if res.Lost == 0 && res.Unconfirmed == 0 {
			u.Say("All %d are still pinned on the node.", res.StillPinned)
		} else {
			u.Say("%d %s still pinned on the node.", res.StillPinned, isAre(res.StillPinned))
			if res.Lost > 0 {
				u.Say("%d %s no longer pinned there.", res.Lost, isAre(res.Lost))
			}
			if res.Unconfirmed > 0 {
				u.Say("%d could not be confirmed; the node's answer is in the report.", res.Unconfirmed)
			}
		}
		u.Blank()
	}

	_, todo, bytes := pinCounts(m, dest.ID(), opt.Reverify)
	if todo == 0 {
		return ""
	}
	if ok, err := checkNodeSpace(u, kc, bytes); err != nil || !ok {
		u.Say("Nothing was pinned.")
		return ""
	}
	q := fmt.Sprintf("Pin %d backed-up files on this node?", todo)
	if todo == 1 {
		q = "Pin the 1 backed-up file not pinned on this node?"
	}
	yes, err := u.YesNo(q, true)
	if err != nil || !yes {
		u.Say("Nothing was pinned.")
		return ""
	}
	u.Blank()

	res, err := restore.Run(runCtx, m, restore.Config{
		Dest:        dest,
		Concurrency: opt.Concurrency,
		Recheck:     opt.Reverify,
		SkipConfirm: true,
		OnEvent: func(e restore.Event) {
			switch e.Kind {
			case restore.EvPinned:
				u.Say("[%d/%d] pinned      %s", e.Done, e.Total, e.CID)
				logger.Info("pinned", "cid", e.CID, "node", peer)
			case restore.EvFailed:
				u.Say("[%d/%d] NOT PINNED  %s  (%v)", e.Done, e.Total, e.CID, e.Err)
				logger.Warn("not pinned", "cid", e.CID, "node", peer, "err", e.Err)
			}
		},
	})
	stop()
	if err != nil {
		u.Say("Pinning could not run: %v", err)
		logger.Error("restore", "err", err)
		return "Pinning on your IPFS node could not run: " + err.Error()
	}
	logger.Info("restore done", "node", peer, "total", res.Total, "new", res.Pinned, "failed", res.Failed, "remaining", res.Remaining)
	return pinStopNote(res.Stopped)
}

func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// pinCounts counts the backed-up CIDs recorded as pinned at the destination,
// and those still to pin with their total size. With all, every backed-up
// CID is to pin.
func pinCounts(m *manifest.Manifest, destID string, all bool) (pinned, todo int, bytes int64) {
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if report.Categorize(p) != report.CatBackedUp {
				continue
			}
			if r := p.Restores[destID]; r != nil && r.Status == manifest.RestoreOK && !all {
				pinned++
				continue
			}
			todo++
			bytes += p.Backup.Bytes
		}
	})
	return pinned, todo, bytes
}

// checkNodeSpace warns when a node on this computer may not have room for
// the files about to be pinned. Pinning copies them into the node's own
// store, which is usually in the home folder, so the backup's size is
// needed a second time. It reports whether to go ahead.
func checkNodeSpace(u *UI, kc *kubo.Client, bytes int64) (bool, error) {
	if !isLoopback(kc.Base) {
		return true, nil
	}
	where := os.Getenv("IPFS_PATH")
	if where == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return true, nil
		}
		where = home
	}
	free, err := diskfree.Free(where)
	need := uint64(float64(bytes)*1.1) + 50<<20
	if err != nil || free >= need {
		return true, nil
	}
	u.Say("Pinning needs about %s more on the disk where your IPFS node keeps its", humanBytes(int64(need)))
	u.Say("files. If that is the disk your home folder is on, it has only %s free.", humanBytes(int64(free)))
	u.Say("If the disk fills, pinning stops. Everything pinned up to then is kept, and")
	u.Say("running the program again continues from there.")
	return u.YesNo("Pin anyway?", false)
}

func isLoopback(base string) bool {
	h, err := url.Parse(base)
	if err != nil {
		return false
	}
	switch h.Hostname() {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}

func pinStopNote(err error) string {
	var ke *kubo.Error
	switch {
	case err == nil:
		return ""
	case errors.Is(err, kubo.ErrUnreachable):
		return "Your IPFS node stopped answering, so pinning stopped. Start the node again,\n" +
			"then run the program again with the same folder. It continues where it stopped."
	case restore.NodeDiskFull(err):
		return "The disk your IPFS node keeps its files on is full, so pinning stopped. Free\n" +
			"up space there, then run the program again. It continues where it stopped."
	case errors.As(err, &ke) && (ke.Status == 401 || ke.Status == 403):
		return "Your IPFS node refused the request (" + ke.Error() + "), so pinning stopped.\n" +
			"Check the node's API settings, then run the program again."
	case errors.Is(err, fsutil.ErrDiskFull):
		return "The disk holding the backup folder is full, so pinning stopped. Free up\n" +
			"space, then run the program again. It continues where it stopped."
	case errors.Is(err, restore.ErrSave):
		return "Progress could not be saved to the backup folder (" + err.Error() + ").\n" +
			"Check that the folder is still there and writable, then run the program again.\n" +
			"Everything recorded before this point is kept."
	case errors.Is(err, context.Canceled):
		return "The run was interrupted. Run the program again with the same folder and it\n" +
			"continues where it stopped."
	}
	return "Pinning stopped: " + err.Error()
}

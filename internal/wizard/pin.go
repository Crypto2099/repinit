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
// node software; IPFS Desktop runs it as an app. nodeSafetyURL is the
// README section on running one without exposing its API or gateway,
// filling its disk or using more bandwidth than needed.
const (
	kuboInstallURL    = "https://docs.ipfs.tech/install/command-line/"
	desktopInstallURL = "https://docs.ipfs.tech/install/ipfs-desktop/"
	nodeSafetyURL     = "https://github.com/crypto2099/repinit#running-your-own-ipfs-node"
)

// defaultNodeWait is how long step 5 keeps looking for a node the user has
// just started, which can take some seconds to open its API.
const defaultNodeWait = 20 * time.Second

// pinOnNode is step 5: pin every backed-up CID on the user's node, then read
// each one back and check it. CIDs an earlier run pinned there are checked
// to be still pinned. With no node connected, it says how to set one up and
// looks for it when the user asks. It returns a note for the report if the
// step could not run or stopped early, and the reason it stopped, if it did.
func pinOnNode(ctx context.Context, u *UI, m *manifest.Manifest, kc *kubo.Client, declined bool, opt Options, logger *slog.Logger) (string, error) {
	if report.Tally(m).BackedUp == 0 {
		u.Say("Nothing is backed up yet, so there is nothing to pin.")
		return "", nil
	}
	if kc == nil {
		switch {
		case strings.EqualFold(opt.Kubo, "none"):
			u.Say("Not using an IPFS node, so nothing is pinned. To pin your files on one")
			u.Say("later, run the program again without -kubo none.")
			return "", nil
		case declined:
			u.Say("You chose not to use the IPFS node on this computer, so nothing is pinned.")
			u.Say("To pin your files on it later, run the program again and answer yes.")
			return "", nil
		}
		if kc = offerNode(ctx, u, opt, logger); kc == nil {
			return "", nil
		}
		u.Blank()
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
			"Run the program again once the node is running.", nil
	}
	dest := restore.Kubo{K: kc, PeerID: peer}

	u.Say("This copies each backed-up file into your IPFS node and pins it there, then")
	u.Say("reads it back from the node and checks it block by block. The backup folder")
	u.Say("is only read, never changed.")
	u.Blank()
	u.Say("Your node keeps the files it pins. Keep in mind:")
	nodeCaveats(u)
	u.Say("To keep your files visible while the node is off, also pin them with a")
	if strings.EqualFold(opt.Filebase, "none") {
		u.Say("service such as Filebase.")
	} else {
		u.Say("service such as Filebase. The next step offers that.")
	}
	u.Blank()
	return pinAll(ctx, u, m, target{
		dest:     dest,
		on:       "on this node",
		room:     func(c counts) (bool, error) { return checkNodeSpace(u, kc, c.todoBytes) },
		stopNote: nodeStopNote,
	}, opt, logger)
}

// nodeCaveats says what a node of one's own involves: it serves files only
// while it runs, it uses the internet connection all the time, and set up
// carelessly it can fill the disk with other people's files.
func nodeCaveats(u *UI) {
	u.Say("  - Marketplaces and wallets can load your files from it only while the")
	u.Say("    computer it runs on is switched on, connected to the internet, and")
	u.Say("    running the node.")
	u.Say("  - It uses that computer's internet connection the whole time it runs,")
	u.Say("    even when nobody is loading your files, and can use a lot of data.")
	u.Say("  - Set up carelessly, it can fill the disk with other people's files.")
	u.Say("    How to run one safely:")
	u.Say("    %s", nodeSafetyURL)
}

// offerNode is step 5 with no node connected. It says what running a node
// involves and where to get one, then looks for one on this computer each
// time the user asks, until one answers or the user goes on without. It
// returns the node, or nil.
func offerNode(ctx context.Context, u *UI, opt Options, logger *slog.Logger) *kubo.Client {
	u.Say("No IPFS node is connected, so nothing is pinned yet. Your backups are safe")
	u.Say("in the backup folder either way.")
	u.Blank()
	u.Say("You can also keep your files on an IPFS node of your own. Before you set")
	u.Say("one up, know that:")
	nodeCaveats(u)
	u.Blank()
	u.Say("IPFS Desktop runs a node as an app. Kubo is the same node, run from a terminal:")
	u.Say("  IPFS Desktop: %s", desktopInstallURL)
	u.Say("  Kubo:         %s", kuboInstallURL)
	u.Say("Install one and start it, then answer y below, and this program pins your")
	u.Say("files on it. Answer n to go on without a node.")
	local := opt.localNode()
	for {
		yes, err := u.YesNo("Look for an IPFS node on this computer?", false)
		if err != nil || !yes {
			u.Say("Not using an IPFS node. To pin your files on one later, run the program")
			u.Say("again with the same folder. It pins them from the backup folder.")
			return nil
		}
		u.Say("Looking for an IPFS node on this computer...")
		if waitForNode(ctx, local, opt.nodeWait()) {
			kc, _, _ := chooseKubo(ctx, u, local, local, logger)
			return kc
		}
		logger.Info("no node answered", "addr", local)
		u.Say("No IPFS node answered on this computer. IPFS Desktop can take a minute to")
		u.Say("start, especially the first time. Answer y to look again.")
	}
}

// waitForNode looks for a node at addr until one answers or wait has
// passed.
func waitForNode(ctx context.Context, addr string, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if _, found := detectNode(ctx, addr); found {
			return true
		}
		left := time.Until(deadline)
		if left <= 0 {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(left, time.Second)):
		}
	}
}

// target is a destination as the wizard presents it.
type target struct {
	dest restore.Destination
	// on ends a sentence about pinning there: "on this node".
	on string
	// room, if set, is asked before pinning and reports whether to go
	// ahead.
	room     func(counts) (bool, error)
	stopNote func(error) string
	// leave holds files not to send there, with the reason recorded for
	// each.
	leave map[string]*restore.NotSentError
	// question, if set, asks whether to pin, in place of the usual one.
	question func(counts) string
	// workers, if set, says how many files to work on at once, in place
	// of the -concurrency option. It is asked after room.
	workers func() int
}

// pinAll pins every backed-up CID at t, then reads each one back and checks
// it. CIDs an earlier run pinned there are first checked to be still
// pinned. It returns a note for the report if the step stopped early, and
// the reason it stopped, if it did.
func pinAll(ctx context.Context, u *UI, m *manifest.Manifest, t target, opt Options, logger *slog.Logger) (string, error) {
	id := t.dest.ID()
	// Files pinned there by an earlier run are asked about first, whatever
	// happens next, so none is counted as pinned without this run's word
	// from the destination. Any it has lost are recorded as failed and are
	// offered again with the rest. With -reverify, every file is pinned
	// and checked again except those left out, so only those are asked
	// about here.
	before := pinCounts(m, id, opt.Reverify, t.leave).pinned
	if before > 0 {
		u.Say("Checking that the %d files pinned %s by an earlier run are still there.", before, t.on)
		res, err := runRestore(ctx, m, restore.Config{Dest: t.dest, Concurrency: opt.Concurrency, ConfirmOnly: true,
			Recheck: opt.Reverify, Leave: t.leave})
		if err != nil {
			u.Say("The check could not run: %v", err)
			logger.Error("restore confirm", "dest", id, "err", err)
			return "Checking the files pinned " + t.on + " could not run: " + err.Error(), err
		}
		logger.Info("restore confirm", "dest", id, "still", res.StillPinned, "lost", res.Lost, "unconfirmed", res.Unconfirmed)
		if res.Stopped != nil {
			return t.stopNote(res.Stopped), res.Stopped
		}
		if res.Lost == 0 && res.Unconfirmed == 0 {
			u.Say("All %d are still pinned %s.", res.StillPinned, t.on)
		} else {
			u.Say("%d %s still pinned %s.", res.StillPinned, isAre(res.StillPinned), t.on)
			if res.Lost > 0 {
				u.Say("%d %s no longer pinned there.", res.Lost, isAre(res.Lost))
			}
			if res.Unconfirmed > 0 {
				u.Say("%d could not be confirmed; the answer is in the report.", res.Unconfirmed)
			}
		}
		u.Blank()
	}

	c := pinCounts(m, id, opt.Reverify, t.leave)
	todo := c.todo
	if todo == 0 && c.left == 0 {
		return "", nil
	}
	if todo > 0 {
		if t.room != nil {
			if ok, err := t.room(c); err != nil || !ok {
				u.Say("Nothing was pinned.")
				return "", nil
			}
		}
		q := fmt.Sprintf("Pin %d backed-up files %s?", todo, t.on)
		if todo == 1 {
			q = fmt.Sprintf("Pin the 1 backed-up file not pinned %s?", t.on)
		}
		if t.question != nil {
			q = t.question(c)
		}
		yes, err := u.YesNo(q, true)
		if err != nil || !yes {
			u.Say("Nothing was pinned.")
			return "", nil
		}
		u.Blank()
	}
	workers := opt.Concurrency
	if t.workers != nil {
		workers = t.workers()
	}

	res, err := runRestore(ctx, m, restore.Config{
		Dest:        t.dest,
		Concurrency: workers,
		Recheck:     opt.Reverify,
		SkipConfirm: true,
		Leave:       t.leave,
		OnEvent: func(e restore.Event) {
			switch e.Kind {
			case restore.EvPinned:
				u.Say("[%d/%d] pinned      %s", e.Done, e.Total, e.CID)
				logger.Info("pinned", "cid", e.CID, "dest", id)
			case restore.EvFailed:
				u.Say("[%d/%d] NOT PINNED  %s  (%v)", e.Done, e.Total, e.CID, e.Err)
				logger.Warn("not pinned", "cid", e.CID, "dest", id, "err", e.Err)
			case restore.EvNotSent:
				// Not a failure: nothing was sent, for the reason given.
				u.Say("[%d/%d] not sent    %s  (%s)", e.Done, e.Total, e.CID, strings.TrimPrefix(e.Err.Error(), "not sent: "))
				logger.Info("not sent", "cid", e.CID, "dest", id, "why", e.Err)
			}
		},
	})
	if err != nil {
		u.Say("Pinning could not run: %v", err)
		logger.Error("restore", "dest", id, "err", err)
		return "Pinning " + t.on + " could not run: " + err.Error(), err
	}
	logger.Info("restore done", "dest", id, "total", res.Total, "new", res.Pinned, "failed", res.Failed, "not_sent", res.NotSent, "remaining", res.Remaining)
	return t.stopNote(res.Stopped), res.Stopped
}

// runRestore runs restore.Run with Ctrl-C caught, so an interrupt stops the
// run cleanly with everything done so far recorded. It is caught only while
// the run works: at a prompt, Ctrl-C ends the program, as it does at every
// other prompt.
func runRestore(ctx context.Context, m *manifest.Manifest, cfg restore.Config) (restore.Result, error) {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return restore.Run(ctx, m, cfg)
}

func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// counts describes the backed-up CIDs for one destination.
type counts struct {
	pinned, todo           int
	pinnedBytes, todoBytes int64
	// left are not pinned there and are to be left out.
	left int
}

// pinCounts counts the backed-up CIDs recorded as pinned at the
// destination, those still to pin, with their sizes, and those to leave
// out. With all, every backed-up CID not left out is to pin.
func pinCounts(m *manifest.Manifest, destID string, all bool, leave map[string]*restore.NotSentError) counts {
	var c counts
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if report.Categorize(p) != report.CatBackedUp {
				continue
			}
			ok := false
			if r := p.Restores[destID]; r != nil && r.Status == manifest.RestoreOK {
				ok = true
			}
			switch {
			case ok && (!all || leave[p.CID] != nil):
				c.pinned++
				c.pinnedBytes += p.Backup.Bytes
			case leave[p.CID] != nil:
				c.left++
			default:
				c.todo++
				c.todoBytes += p.Backup.Bytes
			}
		}
	})
	return c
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

// commonStopNote explains the reasons any pinning step can stop for.
func commonStopNote(err error) (string, bool) {
	switch {
	case err == nil:
		return "", true
	case errors.Is(err, fsutil.ErrDiskFull):
		return "The disk holding the backup folder is full, so pinning stopped. Free up\n" +
			"space, then run the program again. It continues where it stopped.", true
	case errors.Is(err, restore.ErrSave):
		return "Progress could not be saved to the backup folder (" + err.Error() + ").\n" +
			"Check that the folder is still there and writable, then run the program again.\n" +
			"Everything recorded before this point is kept.", true
	case errors.Is(err, context.Canceled):
		return "The run was interrupted. Run the program again with the same folder and it\n" +
			"continues where it stopped.", true
	}
	return "", false
}

func nodeStopNote(err error) string {
	if note, ok := commonStopNote(err); ok {
		return note
	}
	var ke *kubo.Error
	switch {
	case errors.Is(err, kubo.ErrUnreachable):
		return "Your IPFS node stopped answering, so pinning stopped. Start the node again,\n" +
			"then run the program again with the same folder. It continues where it stopped."
	case restore.NodeDiskFull(err):
		return "The disk your IPFS node keeps its files on is full, so pinning stopped. Free\n" +
			"up space there, then run the program again. It continues where it stopped."
	case errors.As(err, &ke) && (ke.Status == 401 || ke.Status == 403):
		return "Your IPFS node refused the request (" + ke.Error() + "), so pinning stopped.\n" +
			"Check the node's API settings, then run the program again."
	}
	return "Pinning stopped: " + err.Error()
}

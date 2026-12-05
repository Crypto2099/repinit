// Package wizard is the guided flow: it asks one question at a time, says
// what it is about to do and why, runs the stages and ends with the report.
package wizard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/crypto2099/repinit/internal/backup"
	"github.com/crypto2099/repinit/internal/blockfrost"
	"github.com/crypto2099/repinit/internal/diskfree"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/inventory"
	"github.com/crypto2099/repinit/internal/kubo"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/report"
)

// Options come from command-line flags. Their zero values mean "ask".
type Options struct {
	Dir         string
	Kubo        string // address, or "none"
	Gateways    []string
	Concurrency int
	Reverify    bool
	// BlockfrostURL overrides the API address, for tests.
	BlockfrostURL string
	// SetAsideAfter overrides how soon a failing networked source is set
	// aside.
	SetAsideAfter int
	Version       string
}

// LogFileName is the log's name inside the working folder.
const LogFileName = "repinit.log"

// LockFileName is held locked while a run uses the working folder.
const LockFileName = "repinit.lock"

// Run is the whole wizard. It returns an error only for failures the user
// has already been told about in plain words; the caller just exits.
func Run(ctx context.Context, u *UI, opt Options) error {
	u.Say("repinit %s: back up your Blockfrost IPFS pins", opt.Version)
	u.Blank()
	u.Say("Blockfrost is closing its IPFS service on 30 December 2026. After that day,")
	u.Say("files pinned there may no longer be downloadable. This program:")
	u.Say("  1. lists every file you pinned with Blockfrost,")
	u.Say("  2. saves a checked copy of each one on this computer, and")
	u.Say("  3. tells you, file by file, which are safe and which are still at risk.")
	u.Say("It only reads from Blockfrost. It never deletes or changes anything there.")

	// Step 1: the working folder.
	u.Heading("Step 1 of 4: where to keep the backup")
	dir, err := chooseDir(u, opt.Dir)
	if err != nil {
		return err
	}
	lock, err := fsutil.TryLock(filepath.Join(dir, LockFileName))
	if err != nil {
		if errors.Is(err, fsutil.ErrLocked) {
			u.Say("Another copy of this program is already working in %s.", dir)
			u.Say("Let it finish, or close it, before starting another one in the same folder.")
		} else {
			u.Say("Cannot use the folder %s: %v", dir, err)
		}
		return err
	}
	defer lock.Unlock()
	m, err := manifest.Open(dir)
	if err != nil {
		u.Say("Cannot read the earlier run in %s: %v", dir, err)
		return err
	}
	logger, closeLog := openLog(dir)
	defer closeLog()
	logger.Info("start", "version", opt.Version, "dir", dir)
	if m.Inventory != nil {
		c := report.Tally(m)
		u.Say("This folder holds an earlier run, last updated %s.", m.UpdatedAt.Local().Format("2 Jan 2006 15:04"))
		u.Say("It had backed up %d of %d CIDs. This run continues from there.", c.BackedUp, c.All)
	}

	// Step 2: the Blockfrost project ID.
	u.Heading("Step 2 of 4: your Blockfrost IPFS project ID")
	u.Say("This is the project ID of your Blockfrost IPFS project. It starts with")
	u.Say("\"ipfs\" and is shown on your Blockfrost dashboard. What you type will not")
	u.Say("show on screen. It is used only while this program runs and is never saved.")
	bf, sum, err := listPins(ctx, u, m, opt, logger)
	if err != nil {
		return err
	}
	u.Blank()
	u.Say("Found %d pins at Blockfrost.", sum.Total)
	u.Say("  %d are in state pinned, %s in total.", sum.Pinned, humanBytes(sum.PinnedBytes))
	if n := sum.Total - sum.Pinned; n == 1 {
		u.Say("  1 is in another state (%s). Blockfrost does not list it as pinned, but", describeStates(sum.Other))
		u.Say("  its content may still exist, so it is backed up too if it can be found.")
	} else if n > 1 {
		u.Say("  %d are in other states (%s). Blockfrost does not list these as pinned,", n, describeStates(sum.Other))
		u.Say("  but their content may still exist, so they are backed up too if it can be found.")
	}
	if sum.EmptyKept {
		u.Blank()
		u.Say("Blockfrost listed no pins, but an earlier run in this folder saw some.")
		u.Say("If you have more than one Blockfrost IPFS project, use a separate folder for")
		u.Say("each. The earlier pins stay in this folder's record and are still backed up.")
	} else if sum.Gone > 0 {
		u.Blank()
		u.Say("%d pins an earlier run saw are no longer in Blockfrost's list. Any of them", sum.Gone)
		u.Say("not yet backed up will still be tried. If you have more than one Blockfrost")
		u.Say("IPFS project, use a separate folder for each.")
	}
	if sum.Unstable {
		u.Blank()
		u.Say("Warning: Blockfrost's list changed while it was being read, so a few pins may")
		u.Say("be missing from it. Run the program again later to pick up any that were missed.")
		logger.Warn("inventory unstable")
	}
	c := report.Tally(m)
	if c.BackedUp == c.All && !opt.Reverify {
		u.Blank()
		u.Say("Everything there is to back up is already backed up.")
		return finish(u, m, "", logger)
	}
	if err := checkSpace(u, dir, m); err != nil {
		return err
	}

	// Step 3: an optional local IPFS node.
	u.Heading("Step 3 of 4: your own IPFS node (optional)")
	kc, err := chooseKubo(ctx, u, opt.Kubo, logger)
	if err != nil {
		return err
	}

	// Step 4: the backup.
	u.Heading("Step 4 of 4: backing up")
	sources := buildSources(opt, kc, bf)
	u.Say("Each file is fetched from the first of these places that has it:")
	for i, s := range sources {
		u.Say("  %d. %s", i+1, describeSource(s))
	}
	u.Say("Every block is checked against its CID before it is saved.")
	u.Say("This can take a while. You can close this window at any time: run the")
	u.Say("program again with the same folder and it continues where it stopped.")
	u.Blank()

	runCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := backup.Run(runCtx, m, backup.Config{
		Sources:       sources,
		Concurrency:   opt.Concurrency,
		SetAsideAfter: opt.SetAsideAfter,
		Reverify:      opt.Reverify,
		OnEvent:       func(e backup.Event) { showEvent(u, e, logger) },
	})
	stop()
	if err != nil {
		u.Say("The backup could not run: %v", err)
		logger.Error("backup", "err", err)
		return err
	}
	logger.Info("backup done", "total", res.Total, "already", res.AlreadyDone, "new", res.BackedUp, "failed", res.Failed, "remaining", res.Remaining)

	note := stopNote(res.Stopped, time.Now())
	return finish(u, m, note, logger)
}

func finish(u *UI, m *manifest.Manifest, note string, logger *slog.Logger) error {
	text := report.Build(m, time.Now(), note)
	path, err := report.Write(m, text)
	u.Heading("Report")
	c := report.Tally(m)
	u.Say("Backed up and checked: %d of %d CIDs.", c.BackedUp, c.All)
	if c.AtRisk > 0 {
		u.Say("Pinned at Blockfrost but could not be backed up: %d. These are at risk and", c.AtRisk)
		u.Say("are listed first in the report.")
	}
	if c.NotFound > 0 {
		u.Say("Not pinned at Blockfrost, and not found anywhere: %d.", c.NotFound)
	}
	if c.NotTried > 0 {
		u.Say("Not tried yet: %d. Run the program again to continue.", c.NotTried)
	}
	if note != "" {
		u.Blank()
		u.Say("%s", note)
	}
	u.Blank()
	u.Say("Backup folder: %s", m.Dir())
	if err != nil {
		u.Say("The report could not be saved (%v), so here it is in full:", err)
		u.Blank()
		u.Say("%s", text)
		return nil
	}
	u.Say("Full report:   %s", path)
	u.Say("Keep the backup folder. It is your copy of last resort.")
	logger.Info("report written", "path", path)
	return nil
}

func defaultDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "blockfrost-ipfs-backup"
	}
	docs := filepath.Join(home, "Documents")
	if fi, err := os.Stat(docs); err == nil && fi.IsDir() {
		return filepath.Join(docs, "blockfrost-ipfs-backup")
	}
	return filepath.Join(home, "blockfrost-ipfs-backup")
}

func chooseDir(u *UI, given string) (string, error) {
	dir := given
	if dir == "" {
		def := defaultDir()
		u.Say("The backup, a record of progress and the final report are kept in one")
		u.Say("folder. Press Enter to use the folder shown, or type a different one.")
		var err error
		dir, err = u.Ask("Folder", def)
		if err != nil {
			return "", err
		}
	}
	dir = expandHome(strings.Trim(dir, `"'`))
	abs, err := filepath.Abs(dir)
	if err == nil {
		dir = abs
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		u.Say("Cannot create the folder %s: %v", dir, err)
		return "", err
	}
	u.Say("Using %s", dir)
	return dir, nil
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[1:])
		}
	}
	return p
}

func openLog(dir string) (*slog.Logger, func()) {
	f, err := os.OpenFile(filepath.Join(dir, LogFileName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil)), func() {}
	}
	return slog.New(slog.NewTextHandler(f, nil)), func() { f.Close() }
}

// listPins asks for the project ID until Blockfrost accepts it, then lists
// every pin. If Blockfrost cannot be reached but an earlier run's list
// exists, the user may continue from that list.
func listPins(ctx context.Context, u *UI, m *manifest.Manifest, opt Options, logger *slog.Logger) (*blockfrost.Client, inventory.Summary, error) {
	for tries := 0; ; tries++ {
		id, err := u.Secret("Project ID")
		if err != nil {
			return nil, inventory.Summary{}, err
		}
		if id == "" {
			u.Say("Nothing was entered. Paste the project ID and press Enter.")
			continue
		}
		if !blockfrost.LooksLikeIPFSProjectID(id) {
			for _, net := range []string{"mainnet", "preprod", "preview"} {
				if strings.HasPrefix(id, net) {
					u.Say("That looks like a Cardano %s project ID. This program needs the ID of", net)
					u.Say("an IPFS project, which starts with \"ipfs\".")
				}
			}
		}
		bf := blockfrost.New(id)
		if opt.BlockfrostURL != "" {
			bf.BaseURL = opt.BlockfrostURL
		}
		u.Say("Listing your pins at Blockfrost...")
		sum, err := inventory.Run(ctx, bf, m, func(page, total int) {
			if page%10 == 0 {
				u.Say("  %d pins so far", total)
			}
		})
		if err == nil {
			logger.Info("inventory", "total", sum.Total, "pinned", sum.Pinned, "bytes", sum.PinnedBytes)
			return bf, sum, nil
		}
		logger.Error("inventory", "err", err)
		var auth blockfrost.AuthError
		var quota blockfrost.QuotaError
		var banned blockfrost.BannedError
		switch {
		case errors.As(err, &auth):
			u.Say("Blockfrost did not accept that project ID (%s).", strings.TrimPrefix(err.Error(), "Blockfrost rejected the project ID: "))
			if tries >= 2 {
				u.Say("Check the ID on your Blockfrost dashboard and run the program again.")
				return nil, inventory.Summary{}, err
			}
			u.Say("Please try again.")
			continue
		case errors.As(err, &quota):
			u.Say("%s", stopNote(err, time.Now()))
			return nil, inventory.Summary{}, err
		case errors.As(err, &banned):
			u.Say("%s", stopNote(err, time.Now()))
			return nil, inventory.Summary{}, err
		}
		u.Say("Could not list your pins: %v", err)
		if m.Inventory == nil {
			u.Say("Check your internet connection and run the program again.")
			return nil, inventory.Summary{}, err
		}
		u.Say("An earlier run's list from %s is saved in the backup folder.", m.Inventory.CompletedAt.Local().Format("2 Jan 2006 15:04"))
		ok, err2 := u.YesNo("Continue with that list?", true)
		if err2 != nil || !ok {
			return nil, inventory.Summary{}, err
		}
		return bf, inventory.FromManifest(m), nil
	}
}

// checkSpace compares free space with what the remaining backups need: the
// listed sizes of pins not yet backed up, plus room for the largest one's
// temporary copies.
func checkSpace(u *UI, dir string, m *manifest.Manifest) error {
	var total, largest int64
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if report.Categorize(p) != report.CatBackedUp {
				total += p.Size
				largest = max(largest, p.Size)
			}
		}
	})
	need := uint64(float64(total)*1.1) + 2*uint64(largest) + 50<<20
	free, err := diskfree.Free(dir)
	if err != nil {
		u.Say("Could not check the free space on this disk (%v).", err)
		u.Say("The backup needs about %s.", humanBytes(int64(need)))
		return nil
	}
	if free >= need {
		u.Say("The backup needs about %s; this disk has %s free.", humanBytes(int64(need)), humanBytes(int64(free)))
		return nil
	}
	u.Blank()
	u.Say("The backup needs about %s, but this disk has only %s free.", humanBytes(int64(need)), humanBytes(int64(free)))
	u.Say("Free up space, or run the program again and choose a folder on a bigger disk.")
	u.Say("If you start anyway, the backup stops when the disk is full. Everything saved")
	u.Say("up to then is kept, and running the program again continues from there.")
	ok, err := u.YesNo("Start anyway?", false)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("not enough disk space")
	}
	return nil
}

func chooseKubo(ctx context.Context, u *UI, given string, logger *slog.Logger) (*kubo.Client, error) {
	if strings.EqualFold(given, "none") {
		u.Say("Not using an IPFS node.")
		return nil, nil
	}
	addr := given
	if addr == "" {
		u.Say("If you run IPFS Desktop, or another IPFS node (Kubo), this program can ask")
		u.Say("it to find your files on the IPFS network. The node also keeps a copy of")
		u.Say("everything it finds. This is optional: say no if you are not sure.")
		yes, err := u.YesNo("Use an IPFS node?", false)
		if err != nil || !yes {
			return nil, err
		}
		u.Say("IPFS Desktop's address is usually the one shown. For a node on another")
		u.Say("machine, type its address, such as 192.168.1.20:5001.")
		addr, err = u.Ask("Node API address", kubo.DefaultAPI)
		if err != nil {
			return nil, err
		}
	}
	for tries := 0; tries < 3; tries++ {
		kc, err := kubo.New(addr)
		if err != nil {
			u.Say("%v", err)
			addr, err = u.Ask("Node API address", kubo.DefaultAPI)
			if err != nil {
				return nil, err
			}
			continue
		}
		vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		v, err := kc.Version(vctx)
		cancel()
		var ke *kubo.Error
		if errors.As(err, &ke) && ke.Status == 401 {
			pw, perr := u.Secret("This node needs an API password. Password")
			if perr != nil {
				return nil, perr
			}
			kc.Auth = pw
			vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			v, err = kc.Version(vctx)
			cancel()
		}
		if err == nil {
			u.Say("Connected to IPFS node at %s (Kubo %s).", kc.Base, v)
			logger.Info("kubo", "base", kc.Base, "version", v)
			return kc, nil
		}
		logger.Warn("kubo", "base", kc.Base, "err", err)
		u.Say("Could not use the IPFS node at %s: %v", kc.Base, err)
		retry, yerr := u.YesNo("Try a different address?", false)
		if yerr != nil || !retry {
			u.Say("Continuing without an IPFS node.")
			return nil, yerr
		}
		addr, err = u.Ask("Node API address", kubo.DefaultAPI)
		if err != nil {
			return nil, err
		}
	}
	u.Say("Continuing without an IPFS node.")
	return nil, nil
}

func buildSources(opt Options, kc *kubo.Client, bf *blockfrost.Client) []backup.Source {
	var out []backup.Source
	gws := opt.Gateways
	if gws == nil {
		gws = gateway.Default
	}
	for _, g := range gws {
		out = append(out, backup.GatewaySource{G: gateway.New(g)})
	}
	if kc != nil {
		out = append(out, backup.KuboSource{K: kc})
	}
	return append(out, backup.RebuildSource{BF: bf})
}

func describeSource(s backup.Source) string {
	switch s := s.(type) {
	case backup.GatewaySource:
		return "the public IPFS gateway " + strings.TrimPrefix(s.Name(), "gateway ")
	case backup.KuboSource:
		return "your IPFS node, which searches the IPFS network"
	case backup.RebuildSource:
		return "a download from Blockfrost, rebuilt into the original IPFS blocks"
	}
	return s.Name()
}

func showEvent(u *UI, e backup.Event, logger *slog.Logger) {
	switch e.Kind {
	case backup.EvBackedUp:
		u.Say("[%d/%d] saved      %s  (from %s)", e.Done, e.Total, e.CID, e.Source)
		logger.Info("backed up", "cid", e.CID, "source", e.Source)
	case backup.EvFailed:
		u.Say("[%d/%d] NOT SAVED  %s  (%v)", e.Done, e.Total, e.CID, e.Err)
		logger.Warn("not backed up", "cid", e.CID, "err", e.Err)
	case backup.EvSetAside:
		u.Say("Note: %s has not found any of your files so far, so it is being skipped", e.Source)
		u.Say("      for now. Anything nothing else can find gets one more try with it at the end.")
		logger.Info("set aside", "source", e.Source)
	case backup.EvRetrying:
		u.Say("Trying %d remaining files again with the sources skipped earlier...", e.Total)
	}
}

func stopNote(err error, now time.Time) string {
	if err == nil {
		return ""
	}
	var quota blockfrost.QuotaError
	var banned blockfrost.BannedError
	var auth blockfrost.AuthError
	switch {
	case errors.As(err, &quota):
		at := quota.ResetsAt(now)
		return fmt.Sprintf("Your Blockfrost project has used up its requests for today. The limit resets\n"+
			"at midnight UTC, which is %s your time (in about %s).\n"+
			"Run the program again after that. It continues where it stopped.",
			at.Local().Format("15:04 on 2 Jan"), roundDuration(at.Sub(now)))
	case errors.As(err, &banned):
		return "Blockfrost has temporarily blocked this internet connection for sending too many\n" +
			"requests. Wait at least an hour, then run the program again. It continues where\n" +
			"it stopped."
	case errors.As(err, &auth):
		return "Blockfrost stopped accepting the project ID partway through. Check the project\n" +
			"on your Blockfrost dashboard, then run the program again."
	case errors.Is(err, backup.ErrSave):
		return "Progress could not be saved to the backup folder (" + err.Error() + ").\n" +
			"Check that the folder is still there and writable, then run the program again.\n" +
			"Everything recorded before this point is kept."
	case errors.Is(err, backup.ErrDiskFull):
		return "The disk holding the backup folder is full. Free up space, or move the\n" +
			"backup folder to a bigger disk, then run the program again. It continues\n" +
			"where it stopped."
	case errors.Is(err, context.Canceled):
		return "The run was interrupted. Run the program again with the same folder and it\n" +
			"continues where it stopped."
	}
	return "The run stopped: " + err.Error()
}

func roundDuration(d time.Duration) string {
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if h == 0 {
		return fmt.Sprintf("%d minutes", m)
	}
	return fmt.Sprintf("%d hours %d minutes", h, m)
}

func describeStates(m map[string]int) string {
	var parts []string
	for _, s := range []string{"queued", "failed", "unpinned", "gc"} {
		if n := m[s]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, s))
		}
	}
	for s, n := range m {
		switch s {
		case "queued", "failed", "unpinned", "gc":
		default:
			parts = append(parts, fmt.Sprintf("%d %s", n, s))
		}
	}
	return strings.Join(parts, ", ")
}

func humanBytes(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d bytes", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "kMGTPE"[exp])
}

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
	"github.com/crypto2099/repinit/internal/restore"
	"github.com/crypto2099/repinit/internal/wallet"
)

// Options come from command-line flags. Their zero values mean "ask".
type Options struct {
	Dir  string
	Kubo string // address, or "none"
	// Filebase is "none" to skip pinning on Filebase.
	Filebase string
	// FilebaseURL overrides Filebase's RPC address, for tests.
	FilebaseURL string
	// FilebaseRetryWait, if set, replaces the pause before each retry of a
	// Filebase call, for tests.
	FilebaseRetryWait func(attempt int) time.Duration
	// Pinata is "none" to skip pinning on Pinata.
	Pinata string
	// PinataURL, if set, is used for Pinata's API, its uploads and the
	// gateway reads, for tests.
	PinataURL string
	// PinataRetryWait, if set, replaces the pauses before each retry of a
	// Pinata call and before each new read-back, for tests.
	PinataRetryWait func(attempt int) time.Duration
	// PinataPace, if set, replaces the least time between two requests to
	// Pinata, for tests.
	PinataPace time.Duration
	// LocalNode is where a node on this computer is looked for when Kubo
	// is not given. Empty means Kubo's default address.
	LocalNode string
	// NodeWait is how long step 5 keeps looking for a node the user has
	// just started. Zero means defaultNodeWait.
	NodeWait    time.Duration
	Gateways    []string
	Concurrency int
	Reverify    bool
	// BlockfrostURL overrides the API address, for tests.
	BlockfrostURL string
	// SetAsideAfter overrides how soon a failing networked source is set
	// aside.
	SetAsideAfter int
	Version       string
	// KoiosURL overrides the address of Koios, which lists a wallet's
	// tokens, for tests. KoiosToken is an optional Koios token, from the
	// environment; the wizard never asks for one.
	KoiosURL   string
	KoiosToken string
	// Router overrides the address of the delegated routing service the
	// wallet check asks, for tests.
	Router string
	// Now, if set, replaces the clock, for tests.
	Now func() time.Time
	// FastGateways takes the pause between requests out of every gateway
	// client, for tests.
	FastGateways bool
	// KoiosBackoff, if set, replaces the first pause before a Koios call is
	// tried again after a network error, for tests.
	KoiosBackoff time.Duration
	// Other answers the question about references outside image, files and
	// logo in advance: "none", "all", or the name of a file of references.
	// Empty asks.
	Other string
	// FreeSpace, if set, replaces the reading of the disk's free space,
	// for tests.
	FreeSpace func(dir string) (uint64, error)
	// FileSystem, if set, replaces the reading of the file system the backup
	// folder is on, for tests.
	FileSystem func(dir string) string
	// sessionHook, if set, wraps the wallet session, for tests.
	sessionHook func(*wallet.Session) flowSession
	// CheckIdle, if set, replaces how long the check waits for a block, for
	// tests.
	CheckIdle time.Duration
}

// LogFileName is the log's name inside the working folder.
const LogFileName = "repinit.log"

// LockFileName is held locked while a run uses the working folder.
const LockFileName = "repinit.lock"

// Run is the whole wizard. It returns an error only for failures the user
// has already been told about in plain words; the caller just exits.
func Run(ctx context.Context, u *UI, opt Options) error {
	u.Say("repinit %s: save IPFS files before Blockfrost's IPFS service closes", opt.Version)
	u.Blank()
	u.Say("Blockfrost closes its IPFS service on 30 December 2026. Files pinned there")
	u.Say("may not be downloadable after that day, and many NFTs' files were pinned")
	u.Say("there, so whether a token's image stays online depends on who else keeps it.")
	u.Blank()
	mode, def, err := chooseMode(u, opt)
	if err != nil {
		return err
	}
	if mode != modeBlockfrost {
		return runTokens(ctx, u, opt, mode, def)
	}
	return runBlockfrost(ctx, u, opt, def)
}

// runBlockfrost backs up the files pinned with Blockfrost's IPFS service.
func runBlockfrost(ctx context.Context, u *UI, opt Options, def string) error {
	u.Say("This program:")
	u.Say("  1. lists every file you pinned with Blockfrost,")
	u.Say("  2. saves a checked copy of each one on this computer,")
	u.Say("  3. if you want, pins the copies on your own IPFS node, with the pinning")
	u.Say("     services Filebase and Pinata, or with any of these you choose, and")
	u.Say("  4. tells you, file by file, which are safe and which are still at risk.")
	u.Say("It only reads from Blockfrost. It never deletes or changes anything there.")

	// Step 1: the working folder.
	u.Heading("Step 1 of 7: where to keep the backup")
	ch, err := chooseFolder(u, opt, modeBlockfrost, def)
	if err != nil {
		return err
	}
	dir, m := ch.dir, ch.m
	defer ch.lock.Unlock()
	logger, closeLog := openLog(dir)
	defer closeLog()
	logger.Info("start", "version", opt.Version, "dir", dir)
	if m.Inventory != nil {
		c := report.Tally(m)
		u.Say("This folder holds an earlier run, last updated %s.", m.UpdatedAt.Local().Format("2 Jan 2006 15:04"))
		u.Say("It had backed up %d of %d CIDs. This run continues from there.", c.BackedUp, c.All)
	}

	// Step 2: the Blockfrost project ID.
	u.Heading("Step 2 of 7: your Blockfrost IPFS project ID")
	u.Say("This is the project ID of your Blockfrost IPFS project. It starts with")
	u.Say("\"ipfs\" and is shown on your Blockfrost dashboard. What you type will not")
	u.Say("show on screen. It is used only while this program runs and is never saved.")
	if m.Inventory != nil {
		u.Say("This folder already has your pin list from %s. To use it", m.Inventory.CompletedAt.Local().Format("2 Jan 2006 15:04"))
		u.Say("without asking Blockfrost again, press Enter without typing anything.")
	}
	bf, sum, err := listPins(ctx, u, m, opt, logger)
	if err != nil {
		return err
	}
	if err := m.Update(func(m *manifest.Manifest) error {
		if m.Source == nil {
			m.Source = &manifest.Source{Kind: manifest.SourceBlockfrost}
		}
		return nil
	}); err != nil {
		u.Say("Cannot save the record of this folder: %v", err)
		return err
	}
	u.Blank()
	if bf != nil {
		u.Say("Found %d pins at Blockfrost.", sum.Total)
	} else {
		u.Say("The saved list has %d pins.", sum.Total)
	}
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
	// The files on disk decide, not only the record: a backup file deleted
	// or changed since it was verified is backed up again.
	needBackup := backup.Pending(m) > 0 || opt.Reverify
	if needBackup {
		if err := checkSpace(u, dir, m); err != nil {
			return err
		}
	}

	// Step 3: an optional IPFS node of the user's own.
	u.Heading("Step 3 of 7: your own IPFS node (optional)")
	kc, declined, err := chooseKubo(ctx, u, opt.Kubo, opt.localNode(), logger)
	if err != nil {
		return err
	}

	// Step 4: the backup.
	u.Heading("Step 4 of 7: backing up")
	sources := buildSources(opt, kc, bf)
	switch {
	case !needBackup:
		u.Say("Everything there is to back up is already backed up and checked.")
	case len(sources) == 0:
		u.Say("There is nowhere to fetch the remaining files from: no public gateway, no")
		u.Say("IPFS node, and no Blockfrost project ID. Run the program again and enter")
		u.Say("the project ID to back them up.")
		if err := backup.CheckFiles(m); err != nil {
			u.Say("%v", err)
			return finish(u, m, stopNote(err, time.Now()), logger)
		}
	default:
		res, err := runBackup(ctx, u, m, opt, sources, logger)
		if err != nil {
			return err
		}
		if res.Stopped != nil {
			return finish(u, m, stopNote(res.Stopped, time.Now()), logger)
		}
	}

	// Steps 5 to 7 ask questions. The report is saved before each, so a
	// window closed at a prompt still leaves one in the folder.
	saveReport(m, "")

	// Step 5: pinning the backups on the node.
	u.Heading("Step 5 of 7: pinning on your IPFS node")
	note, stopped := pinOnNode(ctx, u, m, kc, declined, opt, logger)
	if endsRun(stopped) {
		return finish(u, m, note, logger)
	}
	saveReport(m, note)

	// Files over 100 MB are listed once, before the pinning services.
	leave := askLargeFiles(u, m, opt, logger)

	// Step 6: pinning the backups on Filebase.
	u.Heading("Step 6 of 7: pinning on Filebase (optional)")
	fbNote, stopped := pinOnFilebase(ctx, u, m, opt, leave, logger)
	note = joinNotes(note, fbNote)
	if endsRun(stopped) {
		return finish(u, m, note, logger)
	}
	saveReport(m, note)

	// Step 7: pinning the backups on Pinata.
	u.Heading("Step 7 of 7: pinning on Pinata (optional)")
	pnNote, _ := pinOnPinata(ctx, u, m, opt, logger)
	return finish(u, m, joinNotes(note, pnNote), logger)
}

// joinNotes puts two notes for the report one after the other.
func joinNotes(a, b string) string {
	return strings.TrimSpace(a + "\n\n" + b)
}

func runBackup(ctx context.Context, u *UI, m *manifest.Manifest, opt Options, sources []backup.Source, logger *slog.Logger) (backup.Result, error) {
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
	notes := &slowNotes{now: opt.now}
	res, err := backup.Run(runCtx, m, backup.Config{
		Sources:       sources,
		Concurrency:   opt.Concurrency,
		SetAsideAfter: opt.SetAsideAfter,
		Reverify:      opt.Reverify,
		Resume:        true,
		OnEvent:       func(e backup.Event) { showEvent(u, e, logger, notes) },
	})
	if err != nil {
		u.Say("The backup could not run: %v", err)
		logger.Error("backup", "err", err)
		return res, err
	}
	logger.Info("backup done", "total", res.Total, "already", res.AlreadyDone, "new", res.BackedUp, "failed", res.Failed, "remaining", res.Remaining)
	return res, nil
}

// endsRun reports whether a pinning step stopped for a reason that ends the
// whole run: the user interrupted it, the disk filled, or progress could
// not be saved. Any later step would only meet the same condition.
func endsRun(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, fsutil.ErrDiskFull) || errors.Is(err, restore.ErrSave)
}

// saveReport writes the report as things stand. A failure is ignored here;
// finish writes it again and says if it cannot.
func saveReport(m *manifest.Manifest, note string) {
	report.Write(m, report.Build(m, time.Now(), note))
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
		u.Say("Not pinned at Blockfrost, and not backed up: %d.", c.NotFound)
	}
	if c.NotTried > 0 {
		u.Say("Not tried yet: %d. Run the program again to continue.", c.NotTried)
	}
	for _, dc := range report.Destinations(m) {
		u.Say("Pinned on %s and checked: %d of %d.", dc.Label, dc.OK, dc.BackedUp)
		if dc.Failed > 0 {
			u.Say("Could not be pinned there: %d. They are listed in the report.", dc.Failed)
		}
		if dc.NotSent > 0 {
			u.Say("Not sent there: %d. The report says why, and what you can do.", dc.NotSent)
		}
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

func defaultDir() string { return defaultDirNamed("blockfrost-ipfs-backup") }

// defaultDirNamed is the folder called name in the user's Documents folder,
// or in the home folder when there is none.
func defaultDirNamed(name string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return name
	}
	docs := filepath.Join(home, "Documents")
	if fi, err := os.Stat(docs); err == nil && fi.IsDir() {
		return filepath.Join(docs, name)
	}
	return filepath.Join(home, name)
}

func chooseDir(u *UI, given string) (string, error) {
	return chooseDirAt(u, given, defaultDir())
}

// chooseDirAt asks for the working folder, offering def, or checks the one
// given, and creates it.
func chooseDirAt(u *UI, given, def string) (string, error) {
	dir := given
	if dir != "" && folderRefused(dir) {
		// A secret given as the folder would become a folder name, on
		// screen, on disk and in the log.
		refuseFolder(u, dir, "Run the program again with the folder to use.")
		return "", errors.New("the folder given looks like a secret, so it was not used")
	}
	if dir == "" {
		u.Say("The backup, a record of progress and the final report are kept in one")
		u.Say("folder. Press Enter to use the folder shown, or type a different one.")
		for tries := 0; ; {
			var err error
			dir, err = u.Ask("Folder", def)
			if err != nil {
				return "", err
			}
			if !refuseFolder(u, dir, "Type the folder to keep the backup in,\nor press Enter to use the one shown.") {
				if !syncedFolder(u, resolveDir(dir)) {
					break
				}
				// The user wants another folder. If the one offered is the
				// synced one, offer the same name directly in the home folder.
				if syncRoot(resolveDir(def)) != "" {
					if home, err := os.UserHomeDir(); err == nil {
						def = filepath.Join(home, filepath.Base(def))
					}
				}
				continue
			}
			if tries++; tries == 3 {
				return "", errors.New("no folder was given")
			}
		}
	}
	dir = resolveDir(dir)
	if given != "" {
		warnSynced(u, dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		u.Say("Cannot create the folder %s: %v", dir, err)
		return "", err
	}
	u.Say("Using %s", dir)
	return dir, nil
}

// resolveDir makes the folder as typed into an absolute path.
func resolveDir(dir string) string {
	dir = expandHome(strings.Trim(dir, `"'`))
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return dir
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
	rejected := 0
	for {
		id, err := u.Secret("Project ID")
		if err != nil {
			return nil, inventory.Summary{}, err
		}
		if id == "" {
			if m.Inventory != nil {
				skip, err := skipBlockfrost(u, m, opt.now())
				if err != nil {
					return nil, inventory.Summary{}, err
				}
				if skip {
					u.Say("Using the list saved on %s.", m.Inventory.CompletedAt.Local().Format("2 Jan 2006 15:04"))
					logger.Info("inventory skipped, using saved list")
					return nil, inventory.FromManifest(m), nil
				}
				u.Say("Paste the project ID and press Enter.")
				continue
			}
			u.Say("Nothing was entered. Paste the project ID and press Enter.")
			continue
		}
		// Anything else pasted here, such as a Filebase token still on the
		// clipboard, is not sent to Blockfrost.
		if refuseSecret(u, id, "a Blockfrost project ID", "Copy the IPFS project ID\nfrom your Blockfrost dashboard; it starts with \"ipfs\".", secretBlockfrost) {
			if rejected++; rejected >= 3 {
				u.Say("Check the ID on your Blockfrost dashboard and run the program again.")
				return nil, inventory.Summary{}, errors.New("no Blockfrost IPFS project ID was entered")
			}
			continue
		}
		if _, perr := wallet.ParseInput(id); perr == nil {
			u.Say("That is a wallet address or a policy ID, not a Blockfrost project ID, so it")
			u.Say("was not sent anywhere. To back up the files of a wallet's or a policy's")
			u.Say("tokens, run the program again and choose 2 or 3.")
			return nil, inventory.Summary{}, errors.New("a wallet address or policy ID was entered where the project ID goes")
		}
		if !strings.HasPrefix(id, "ipfs") {
			cardano := false
			for _, net := range []string{"mainnet", "preprod", "preview"} {
				if strings.HasPrefix(id, net) {
					u.Say("That looks like a Cardano %s project ID, so it was not sent. This", net)
					u.Say("program needs the ID of an IPFS project, which starts with \"ipfs\".")
					cardano = true
				}
			}
			if !cardano {
				u.Say("That is not a Blockfrost IPFS project ID, which starts with \"ipfs\", so it")
				u.Say("was not sent anywhere. Copy the ID from your Blockfrost dashboard.")
			}
			if rejected++; rejected >= 3 {
				u.Say("Check the ID on your Blockfrost dashboard and run the program again.")
				return nil, inventory.Summary{}, errors.New("no Blockfrost IPFS project ID was entered")
			}
			continue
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
			if rejected++; rejected >= 3 {
				u.Say("Check the ID on your Blockfrost dashboard and run the program again.")
				return nil, inventory.Summary{}, err
			}
			if m.Inventory != nil {
				u.Say("Please try again, or press Enter without typing anything to use the saved list.")
			} else {
				u.Say("Please try again.")
			}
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

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o Options) localNode() string {
	if o.LocalNode != "" {
		return o.LocalNode
	}
	return kubo.DefaultAPI
}

func (o Options) nodeWait() time.Duration {
	if o.NodeWait > 0 {
		return o.NodeWait
	}
	return defaultNodeWait
}

// skipBlockfrost decides whether to go on with the saved list when the user
// gives no project ID. With everything backed up nothing is lost. Otherwise
// the files still missing can no longer be rebuilt from Blockfrost's
// download, so while Blockfrost may still be open the user is asked first.
func skipBlockfrost(u *UI, m *manifest.Manifest, now time.Time) (bool, error) {
	n := backup.Pending(m)
	if n == 0 {
		return true, nil
	}
	if n == 1 {
		u.Say("1 file in the saved list is not backed up yet.")
	} else {
		u.Say("%d files in the saved list are not backed up yet.", n)
	}
	if !now.Before(report.Deadline.AddDate(0, 0, 1)) {
		u.Say("Blockfrost has closed, so they can only come from public gateways or your")
		u.Say("IPFS node.")
		return true, nil
	}
	u.Say("Without the project ID, they can only come from public gateways or your IPFS")
	u.Say("node: this program cannot download them from Blockfrost. Until Blockfrost")
	u.Say("closes, enter the ID to give them every chance.")
	return u.YesNo("Continue without Blockfrost?", false)
}

// checkSpace compares free space with what the remaining backups need: the
// listed sizes of pins not yet backed up, plus room for the largest one's
// temporary copies.
func checkSpace(u *UI, dir string, m *manifest.Manifest) error {
	var total, largest int64
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if !backup.Done(m, p) {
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

// chooseKubo connects to the user's node, if they have one. declined is set
// when a node was found on this computer and the user chose not to use it.
func chooseKubo(ctx context.Context, u *UI, given, local string, logger *slog.Logger) (kc *kubo.Client, declined bool, err error) {
	return chooseNode(ctx, u, given, local, logger, blockfrostNodeWords)
}

// nodeWords is what the node question says about what the program does with
// the user's node, which differs between the two flows.
type nodeWords struct {
	// intro is said before the node is looked for.
	intro []string
	// absent is said when no node is running on this computer.
	absent []string
}

var blockfrostNodeWords = nodeWords{
	intro: []string{
		"If you run your own IPFS node (Kubo, or IPFS Desktop, which runs Kubo), this",
		"program can use it twice: to search the IPFS network for files the public",
		"gateways cannot find, and, after the backup, to pin your files on it.",
	},
	absent: []string{
		"No IPFS node is running on this computer. This is optional: say no if you",
		"do not run one. Step 5 says how to set one up, and waits while you do.",
	},
}

var tokenNodeWords = nodeWords{
	intro: []string{
		"If you run your own IPFS node (Kubo, or IPFS Desktop, which runs Kubo), this",
		"program can ask it for files the public gateways cannot find. Two things to",
		"know before you say yes:",
		"  - A file your node finds stays pinned on it and takes space there, as much as",
		"    the file itself. This program unpins and deletes nothing on your node.",
		"  - A node tells the IPFS network which files it has, so anyone who asks for one",
		"    of these files can learn your node's address.",
		"This version does not pin these files on any other service.",
	},
	absent: []string{
		"No IPFS node is running on this computer. This is optional: say no if you",
		"do not run one.",
	},
}

func chooseNode(ctx context.Context, u *UI, given, local string, logger *slog.Logger, w nodeWords) (kc *kubo.Client, declined bool, err error) {
	if strings.EqualFold(given, "none") {
		u.Say("Not using an IPFS node.")
		return nil, false, nil
	}
	addr := given
	if addr == "" {
		for _, l := range w.intro {
			u.Say("%s", l)
		}
		if v, found := detectNode(ctx, local); found {
			if v != "" {
				u.Say("Found an IPFS node on this computer (Kubo %s).", v)
			} else {
				u.Say("Found an IPFS node on this computer.")
			}
			yes, err := u.YesNo("Use it?", true)
			if err != nil {
				return nil, false, err
			}
			if !yes {
				u.Say("Not using an IPFS node.")
				return nil, true, nil
			}
			addr = local
		} else {
			for _, l := range w.absent {
				u.Say("%s", l)
			}
			yes, err := u.YesNo("Use an IPFS node on another machine?", false)
			if err != nil || !yes {
				return nil, false, err
			}
			u.Say("Type its API address, such as 192.168.1.20:5001.")
			addr, err = u.Ask("Node API address", "")
			if err != nil {
				return nil, false, err
			}
		}
	}
	for tries := 0; tries < 3; tries++ {
		// A secret still on the clipboard, pasted here, would otherwise be
		// looked up as a host name, shown and written to the log.
		if refuseSecret(u, addr, "a node address", "Type the node's API address,\nsuch as 192.168.1.20:5001.") {
			if addr, err = u.Ask("Node API address", ""); err != nil {
				return nil, false, err
			}
			continue
		}
		kc, err := kubo.New(addr)
		if err != nil {
			u.Say("%v", err)
			addr, err = u.Ask("Node API address", kubo.DefaultAPI)
			if err != nil {
				return nil, false, err
			}
			continue
		}
		vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		v, err := kc.Version(vctx)
		cancel()
		var ke *kubo.Error
		if errors.As(err, &ke) && ke.Status == 401 {
			pw, perr := nodePassword(u)
			if perr != nil {
				return nil, false, perr
			}
			kc.Auth = pw
			vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			v, err = kc.Version(vctx)
			cancel()
		}
		if err == nil {
			u.Say("Connected to IPFS node at %s (Kubo %s).", kc.Base, v)
			logger.Info("kubo", "base", kc.Base, "version", v)
			return kc, false, nil
		}
		logger.Warn("kubo", "base", kc.Base, "err", err)
		u.Say("Could not use the IPFS node at %s: %v", kc.Base, err)
		retry, yerr := u.YesNo("Try a different address?", false)
		if yerr != nil || !retry {
			u.Say("Continuing without an IPFS node.")
			return nil, false, yerr
		}
		addr, err = u.Ask("Node API address", kubo.DefaultAPI)
		if err != nil {
			return nil, false, err
		}
	}
	u.Say("Continuing without an IPFS node.")
	return nil, false, nil
}

// nodePassword asks for a node's API password. A pasted secret of another
// kind is refused, so it is not sent to the node.
func nodePassword(u *UI) (string, error) {
	for tries := 0; tries < 3; tries++ {
		pw, err := u.Secret("This node needs an API password. Password")
		if err != nil {
			return "", err
		}
		// A password of hex characters is one a user may well have set, so
		// the API key and secret shapes are taken here when they stand
		// alone.
		if bareHexKind(pw) != notASecret || !refuseSecret(u, pw, "a node password", "Type the password set in the node's\nAPI.Authorizations.") {
			return pw, nil
		}
	}
	return "", nil
}

// detectNode reports whether a Kubo node answers at addr, with its version
// if it gave one. A node that asks for a password counts.
func detectNode(ctx context.Context, addr string) (string, bool) {
	kc, err := kubo.New(addr)
	if err != nil {
		return "", false
	}
	vctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	v, err := kc.Version(vctx)
	var ke *kubo.Error
	if errors.As(err, &ke) && ke.Status == 401 {
		return "", true
	}
	return v, err == nil
}

func buildSources(opt Options, kc *kubo.Client, bf *blockfrost.Client) []backup.Source {
	var out []backup.Source
	gws := opt.Gateways
	if gws == nil {
		gws = gateway.Default
	}
	for _, g := range gws {
		c := gateway.New(g)
		if opt.FastGateways {
			c.Pace, c.Backoff = 0, 0
		}
		out = append(out, backup.GatewaySource{G: c})
	}
	if kc != nil {
		out = append(out, backup.KuboSource{K: kc})
	}
	if bf != nil {
		out = append(out, backup.RebuildSource{BF: bf})
	}
	return out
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

// slowNotes keeps the notes about a source that is limiting requests to one
// a minute for each source. A long run can meet hundreds of these waits, and
// every one is still written to the log.
type slowNotes struct {
	now  func() time.Time
	last map[string]time.Time
}

// due reports whether a note about source should be shown now.
func (n *slowNotes) due(source string) bool {
	t := n.now()
	if last, ok := n.last[source]; ok && t.Sub(last) < time.Minute {
		return false
	}
	if n.last == nil {
		n.last = map[string]time.Time{}
	}
	n.last[source] = t
	return true
}

func showEvent(u *UI, e backup.Event, logger *slog.Logger, notes *slowNotes) {
	switch e.Kind {
	case backup.EvBackedUp:
		u.Say("[%d/%d] saved      %s  (from %s)", e.Done, e.Total, e.CID, e.Source)
		logger.Info("backed up", "cid", e.CID, "source", e.Source)
	case backup.EvFailed:
		if e.Again {
			// Not a failure yet: some source has not answered for this
			// file, and is asked at the end.
			u.Say("[%d/%d] not yet    %s  (%v)", e.Done, e.Total, e.CID, e.Err)
			logger.Info("not backed up yet", "cid", e.CID, "err", e.Err)
			break
		}
		u.Say("[%d/%d] NOT SAVED  %s  (%v)", e.Done, e.Total, e.CID, e.Err)
		logger.Warn("not backed up", "cid", e.CID, "err", e.Err)
	case backup.EvSetAside:
		u.Say("Note: %s failed several files in a row, so it is being skipped for now.", e.Source)
		u.Say("      The program comes back to it before the backup finishes, for the files")
		u.Say("      that nothing else can provide and that it has not answered for.")
		logger.Info("set aside", "source", e.Source)
	case backup.EvSlowed:
		if notes.due(e.Source) {
			u.Say("Note: %s is limiting how many requests it accepts.", e.Source)
			u.Say("      Leaving it alone for %s, then asking again.", waitWords(e.Wait))
		}
		logger.Info("slowed", "source", e.Source, "wait", e.Wait.String())
	case backup.EvRetrying:
		u.Say("Asking again for %d files, at the sources that have not answered for them yet...", e.Total)
		logger.Info("last pass", "files", e.Total)
	}
}

// waitWords says a wait in whole seconds, or from two minutes on in whole
// minutes, rounded up.
func waitWords(d time.Duration) string {
	if d >= 2*time.Minute {
		return fmt.Sprintf("%d minutes", int((d+time.Minute-1)/time.Minute))
	}
	secs := int((d + time.Second - 1) / time.Second)
	if secs <= 1 {
		return "1 second"
	}
	return fmt.Sprintf("%d seconds", secs)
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

// folderRefused reports whether a line typed as a folder is one the program
// must not make a folder of: one of its secrets, a recovery phrase or key, or
// a wallet address or policy ID, unless a folder of that name already exists.
func folderRefused(dir string) bool {
	if screenFolder(dir) != wallet.ScreenedNothing {
		return true
	}
	if !existingFolder(dir) {
		if _, err := wallet.ParseInput(strings.Trim(strings.TrimSpace(dir), `"'`)); err == nil {
			return true
		}
	}
	return secretShape(dir) != notASecret && !existingHexFolder(dir)
}

// screenFolder screens a line typed as a folder for a recovery phrase or a
// key. A line with a path separator or a drive letter is a path: nine plain
// words in a folder's name are not taken for a recovery phrase, which never
// holds one.
func screenFolder(dir string) wallet.Screened {
	k := wallet.ScreenSecret(dir)
	if k == wallet.ScreenedPhrase {
		d := strings.TrimSpace(dir)
		if strings.ContainsAny(d, `/\`) || (len(d) > 1 && d[1] == ':') {
			return wallet.ScreenedNothing
		}
	}
	return k
}

// existingFolder reports whether dir names a folder that already exists.
func existingFolder(dir string) bool {
	fi, err := os.Stat(resolveDir(strings.TrimSpace(dir)))
	return err == nil && fi.IsDir()
}

// refuseFolder says why a line cannot be a folder, in words that never repeat
// it, and reports whether it did.
func refuseFolder(u *UI, dir, then string) bool {
	switch screenFolder(dir) {
	case wallet.ScreenedPhrase:
		u.Say("That looks like a recovery phrase, not a folder, so it was not used or saved.")
		u.Say("This program never needs a recovery phrase or any key. %s", then)
		return true
	case wallet.ScreenedPrivateKey, wallet.ScreenedPublicKey:
		u.Say("That looks like a key, not a folder, so it was not used or saved.")
		u.Say("This program never needs a recovery phrase or any key. %s", then)
		return true
	}
	if existingHexFolder(dir) {
		return false
	}
	if !existingFolder(dir) {
		if in, err := wallet.ParseInput(strings.Trim(strings.TrimSpace(dir), `"'`)); err == nil {
			what := "wallet address"
			if in.Kind == wallet.InputPolicy {
				what = "policy ID"
			}
			u.Say("That looks like a %s, not a folder. It is asked for in the next step.", what)
			u.Say("%s", then)
			return true
		}
	}
	return refuseSecret(u, dir, "a folder", then)
}

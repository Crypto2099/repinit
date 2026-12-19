package wizard

// Steps 4 to 7 of the wallet and policy flow: the node question, the check
// of what the scan found, what to save, and the saving, ending in the
// report. Steps 1 to 3 are in tokens.go.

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
	"sync"
	"syscall"
	"time"

	"github.com/crypto2099/repinit/internal/backup"
	"github.com/crypto2099/repinit/internal/diskfree"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/netutil"
	"github.com/crypto2099/repinit/internal/wallet"
)

const (
	// bigFile is the size from which a file is offered separately: 100 MB,
	// as the sizes are written everywhere else.
	bigFile = 100_000_000
	// fat32Max is the largest content, in bytes, one file of a FAT32 drive
	// can hold with the room a CAR's framing needs: 4 GiB less 16 MiB.
	fat32Max = 4<<30 - 16<<20
	// checkWorkers is how many targets the check asks about at once.
	checkWorkers = 8
)

// errStopped ends the run when a step stopped for a reason the user has been
// told: a full disk, a failed save.
var errStopped = errors.New("the run stopped")

// lineLog takes the lines the wallet session prints and writes them to the
// log: the wizard tells the user the same things in its own words, and the
// check alone prints a line for every file.
type lineLog struct {
	logger *slog.Logger
	mu     sync.Mutex
	part   []byte
	// screen, when set, receives the scan's progress in the wizard's words.
	screen func(done, total int)
}

func (l *lineLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.part = append(l.part, p...)
	for {
		i := strings.IndexByte(string(l.part), '\n')
		if i < 0 {
			break
		}
		if line := strings.TrimSpace(string(l.part[:i])); line != "" {
			l.logger.Info("wallet", "line", netutil.Clean(line, 300))
			var done, total int
			if l.screen != nil {
				if n, _ := fmt.Sscanf(line, "metadata read for %d of %d assets", &done, &total); n == 2 {
					l.screen(done, total)
				}
			}
		}
		l.part = l.part[i+1:]
	}
	return len(p), nil
}

var _ io.Writer = (*lineLog)(nil)

// walletOptions are the session's options, from the wizard's.
func (t *tokenRun) walletOptions(dir string) wallet.Options {
	o := t.opt
	router := ""
	if r := t.routerURL(); !strings.EqualFold(r, "none") {
		router = strings.TrimRight(r, "/")
	}
	var gws []string
	for _, g := range t.gateways() {
		gws = append(gws, strings.TrimRight(g, "/"))
	}
	idleFound, idleNobody := 30*time.Second, 15*time.Second
	if o.CheckIdle > 0 {
		idleFound, idleNobody = o.CheckIdle, o.CheckIdle
	}
	conc := o.Concurrency
	if conc <= 0 {
		conc = 4
	}
	return wallet.Options{
		Dir: dir, Manifest: t.m, Gateways: gws, Router: router,
		Concurrency: conc, CheckWorkers: checkWorkers, Reverify: o.Reverify,
		IdleFound: idleFound, IdleNobody: idleNobody,
		NoPace: o.FastGateways, FreeSpace: o.FreeSpace,
		OnEvent: func(e backup.Event) { showEvent(t.u, e, t.logger, t.notes) },
		OnCheck: t.onCheck,
	}
}

// notify makes a context that a Ctrl-C or a termination ends, for one long
// step.
func notify(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
}

// next is where the flow goes on after the scan: steps 4 to 7.
func (t *tokenRun) next(ctx context.Context) error {
	u := t.u
	u.Heading("Step 4 of 7: your own IPFS node (optional)")
	kc, _, err := chooseNode(ctx, u, t.opt.Kubo, t.opt.localNode(), t.logger, tokenNodeWords)
	if err != nil {
		return err
	}
	t.kc = kc
	if len(t.gateways()) == 0 && kc == nil {
		u.Say("There is nowhere to look for the files: no public gateway and no IPFS node.")
		u.Say("The scan is kept in %s. Run the program again without", t.dir)
		u.Say("\"-gateways none\", or with an IPFS node, to look for them.")
		return nil
	}

	u.Heading("Step 5 of 7: finding the files")
	if err := t.check(ctx); err != nil {
		return err
	}

	u.Heading("Step 6 of 7: what to save")
	if err := t.choose(ctx); err != nil {
		return err
	}

	u.Heading("Step 7 of 7: saving the files")
	return t.save(ctx)
}

// checkProgress counts the check's answers for the progress lines.
type checkProgress struct {
	total                                 int
	started, lastShown                    time.Time
	found, notFound, notAnswered, pathNot int
	shown                                 int
}

// onCheck is told of every target the check finishes, one at a time. Each
// goes to the log; the screen gets a line for every 100 and at least one a
// minute.
func (t *tokenRun) onCheck(e wallet.CheckEvent) {
	p := t.prog
	if p == nil {
		return
	}
	switch {
	case e.Limited:
		p.notAnswered++
	case e.PathError != "":
		p.pathNot++
	case e.Found:
		p.found++
	default:
		p.notFound++
	}
	t.logger.Info("checked", "root", e.Root, "path", e.Path, "found", e.Found, "not_answered", e.Limited, "kind", e.Kind, "bytes", e.Bytes)
	now := t.opt.now()
	if e.Done%100 != 0 && now.Sub(p.lastShown) < time.Minute {
		return
	}
	p.lastShown = now
	line := fmt.Sprintf("Checked %s of %s: %s found, %s not found, %s not answered yet", thousands(e.Done), thousands(e.Total), thousands(p.found), thousands(p.notFound), thousands(p.notAnswered))
	if p.pathNot > 0 {
		line += fmt.Sprintf(", %s paths not followed", thousands(p.pathNot))
	}
	if e.Done >= 100 && e.Done < e.Total {
		if left := now.Sub(p.started) / time.Duration(e.Done) * time.Duration(e.Total-e.Done); left >= 2*time.Minute {
			line += "; about " + approxDuration(left) + " left"
		}
	}
	t.u.Say("%s.", line)
}

// approxDuration says a length of time in rounded words.
func approxDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "a minute"
	case d < 90*time.Minute:
		n := int((d + 30*time.Second) / time.Minute)
		if n == 1 {
			return "a minute"
		}
		return fmt.Sprintf("%d minutes", n)
	}
	halves := int((d + 15*time.Minute) / (30 * time.Minute))
	if halves%2 == 0 {
		return fmt.Sprintf("%d hours", halves/2)
	}
	return fmt.Sprintf("%d and a half hours", halves/2)
}

// nFiles is a count of files in words.
func nFiles(n int) string {
	if n == 1 {
		return "1 file"
	}
	return thousands(n) + " files"
}

// pick chooses the word that agrees with n.
func pick(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// checkEstimate is how long it takes to ask about n files: a request at
// each public gateway is spaced, and the files nobody has cost more.
func (t *tokenRun) checkEstimate(n int) time.Duration {
	if t.opt.FastGateways {
		return 0
	}
	return time.Duration(n) * gateway.DefaultPace
}

// check asks about every file the scan found.
func (t *tokenRun) check(ctx context.Context) error {
	u := t.u
	sum := t.sess.Summarize(0)
	recheck := false
	if sum.NotFound > 0 {
		wait := time.Duration(sum.NotFound) * 15 * time.Second * time.Duration(max(1, len(t.gateways()))) / checkWorkers
		wait = max(wait, t.checkEstimate(sum.NotFound))
		var err error
		u.Say("Last time %s not found anywhere. This takes about %s.", nFiles(sum.NotFound)+pick(sum.NotFound, " was", " were"), approxDuration(wait))
		recheck, err = u.YesNo(fmt.Sprintf("Look for %s again?", pick(sum.NotFound, "it", "them")), false)
		if err != nil {
			return err
		}
	}
	todo := sum.NotChecked + sum.NotAnswered
	if recheck {
		todo += sum.NotFound
	}
	if sum.NotAnswered > 0 {
		u.Say("Not answered for last time: %s. %s asked about again.", nFiles(sum.NotAnswered), pick(sum.NotAnswered, "It is", "They are"))
	}
	if todo == 0 {
		u.Say("All %s checked on an earlier run.", nFiles(sum.Targets)+pick(sum.Targets, " was", " were"))
	} else {
		u.Say("Checking %s: asking who announces each one and fetching its first block,", nFiles(todo))
		u.Say("which gives its kind and size.")
		if est := t.checkEstimate(todo); est >= time.Minute {
			u.Say("The public gateways answer about %d requests a minute, so this takes about %s,", int(time.Minute/gateway.DefaultPace), approxDuration(est))
			u.Say("and longer if many files cannot be found.")
		}
		u.Say("You can close this window at any time: run the program again with the same")
		u.Say("folder and it continues where it stopped.")
		u.Blank()
	}

	cctx, stop := notify(ctx)
	defer stop()
	t.prog = &checkProgress{total: todo, started: t.opt.now(), lastShown: t.opt.now()}
	t.logger.Info("check", "todo", todo, "recheck", recheck)
	err := t.sess.Check(cctx, wallet.CheckOptions{Node: t.kc, Recheck: recheck})
	t.prog = nil
	if err != nil {
		t.logger.Error("check stopped", "err", netutil.Clean(err.Error(), 300))
		switch {
		case errors.Is(err, context.Canceled) || cctx.Err() != nil:
			u.Say("The check was interrupted and nothing more was sent. What it found is kept.")
			u.Say("Run the program again with the same folder to continue.")
			return errInterrupted
		case fsutil.IsDiskFull(err) || errors.Is(err, fsutil.ErrDiskFull):
			u.Say("%s", stopNote(fsutil.ErrDiskFull, t.opt.now()))
			return errStopped
		}
		u.Say("The check stopped: %s", netutil.Clean(err.Error(), 200))
		u.Say("What it found is kept. Run the program again with the same folder to continue.")
		return errStopped
	}

	sum = t.sess.Summarize(0)
	u.Blank()
	u.Say("Checked %s:", nFiles(sum.Targets))
	u.Say("  found: %s, %s in all", thousands(sum.Found), humanBytes(sum.FoundBytes))
	u.Say("  not found anywhere (nobody announces them and no gateway has them): %s", thousands(sum.NotFound))
	if sum.NotAnswered > 0 {
		u.Say("  not answered yet (a gateway refused for coming too soon, or could not be")
		u.Say("  reached; the next run asks again): %s", thousands(sum.NotAnswered))
	}
	if sum.PathNotFollowed > 0 {
		u.Say("  paths into folders that could not be followed: %s", thousands(sum.PathNotFollowed))
	}
	return nil
}

// maxFile is the largest content one file in the backup folder's drive can
// hold, or 0 when the drive's format sets no bound the program knows of.
// Only Windows is asked: other systems keep failing the write.
func (t *tokenRun) maxFile() int64 {
	fs := ""
	if t.opt.FileSystem != nil {
		fs = t.opt.FileSystem(t.dir)
	} else {
		fs = diskfree.FileSystem(t.dir)
	}
	if strings.EqualFold(fs, "FAT32") || strings.EqualFold(fs, "FAT") {
		return fat32Max
	}
	return 0
}

// choose asks what to save and selects it.
func (t *tokenRun) choose(ctx context.Context) error {
	u := t.u
	maxFile := t.maxFile()
	sum := t.sess.SummarizeFor(bigFile, maxFile)

	// Content over 100 MB, files and folders alike.
	big := false
	if sum.OverLimit > 0 {
		u.Say("%s over 100 MB, %s in all. The largest:", thousands(sum.OverLimit)+pick(sum.OverLimit, " file or folder is", " files or folders are"), humanBytes(sum.OverLimitBytes))
		for _, b := range t.sess.Largest(5, bigFile) {
			u.Say("  %s  %s", humanBytes(b.Bytes), b.Name)
		}
		u.Say("Files this large take most of the space, and a token rarely needs them to show")
		u.Say("its image. Leaving them out is recommended; the report lists them, and you can")
		u.Say("run the program again later to save them.")
		var err error
		if big, err = u.YesNo("Save them too?", false); err != nil {
			return err
		}
		if big && maxFile > 0 {
			if d := t.sess.SummarizeFor(0, maxFile); d.OverDrive > 0 {
				u.Say("%s over 4 GB. This drive is formatted as FAT32, which cannot hold a file that", thousands(d.OverDrive)+pick(d.OverDrive, " of them is", " of them are"))
				u.Say("large, so they are left out, and the report says why. A drive formatted as NTFS")
				u.Say("or exFAT can hold them.")
			}
		}
	}
	cap := int64(bigFile)
	if big {
		cap = 0
	}

	// References outside image, files and logo.
	other := func(string) bool { return false }
	otherCap := int64(bigFile)
	var err error
	switch {
	case t.opt.Other != "":
		var f func(string) bool
		f, err = wallet.OtherChoice(t.opt.Other)
		if err != nil {
			u.Say("Cannot read the references to save: %v", err)
			return err
		}
		other = f
		if t.opt.Other != "none" {
			if big {
				otherCap = 0
			} else if sum.OtherOver > 0 {
				// -other answers only whether to save these files; their
				// size is still asked about.
				if otherCap, err = t.askOtherOver(sum); err != nil {
					return err
				}
			}
		}
	case sum.OtherFound > 0:
		n, size := sum.OtherFound, sum.OtherBytes
		if !big && sum.OtherOver > 0 {
			n, size = n-sum.OtherOver, size-sum.OtherOverBytes
		}
		if n > 0 {
			u.Blank()
			u.Say("%s named by something other than a token's image, files or logo,", thousands(n)+pick(n, " more file is", " more files are"))
			u.Say("such as downloads, print files and source files: %s in all. others.csv", humanBytes(size))
			u.Say("lists every one of them.")
			if !big && sum.OtherOver > 0 {
				u.Say("%s over 100 MB, so %s asked about after this.", thousands(sum.OtherOver)+pick(sum.OtherOver, " more file is", " more files are"), pick(sum.OtherOver, "it is", "they are"))
			}
			yes, err := u.YesNo("Save them?", false)
			if err != nil {
				return err
			}
			if yes {
				other = func(string) bool { return true }
				if big {
					otherCap = 0
				} else if sum.OtherOver > 0 {
					if otherCap, err = t.askOtherOver(sum); err != nil {
						return err
					}
				}
			}
		} else if !big && sum.OtherOver > 0 {
			// Everything outside image, files and logo is over 100 MB.
			u.Blank()
			u.Say("%s named by something other than a token's image, files or logo,", thousands(sum.OtherOver)+pick(sum.OtherOver, " file is", " files are"))
			u.Say("such as downloads, print files and source files, and over 100 MB.")
			u.Say("others.csv lists every one of them.")
			if otherCap, err = t.askOtherOver(sum); err != nil {
				return err
			}
			if otherCap == 0 {
				other = func(string) bool { return true }
			}
		}
	}

	sel, err := t.sess.Select(ctx, wallet.Choices{Cap: cap, OtherCap: otherCap, Other: other, MaxFile: maxFile})
	if err != nil {
		u.Say("Cannot choose what to save: %v", err)
		return err
	}
	t.sel = sel
	u.Blank()
	if sel.Distinct == 0 {
		u.Say("Nothing is left to save.")
		return nil
	}
	u.Say("To save: %s, %s.", nFiles(sel.Distinct), humanBytes(sel.Bytes))

	// Disk space.
	need, free, err := t.sess.Space()
	switch {
	case err != nil:
		u.Say("Could not check the free space on this disk (%v).", err)
	case need == 0:
		t.saved = true
	case need <= free:
		u.Say("The saved files and their named copies need about %s; this disk has %s free.", humanBytes(need), humanBytes(free))
	default:
		u.Blank()
		u.Say("The saved files and their named copies need about %s, but this disk has only %s free.", humanBytes(need), humanBytes(free))
		u.Say("Free up space, or run the program again and choose a folder on a bigger disk.")
		u.Say("If you start anyway, the saving stops when the disk is full. Everything saved")
		u.Say("up to then is kept, and running the program again continues from there.")
		ok, err := u.YesNo("Start anyway?", false)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("not enough disk space")
		}
	}
	if t.kc != nil && sel.Bytes > 0 {
		u.Say("Files your IPFS node has to find stay pinned on it: up to %s there.", humanBytes(sel.Bytes))
	}
	return nil
}

// save backs up what was selected, names the files and writes the report.
func (t *tokenRun) save(ctx context.Context) error {
	u := t.u
	if t.saved {
		u.Say("All %s are already saved on this computer. They are checked again, and the", nFiles(t.sel.Distinct))
		u.Say("named files are written from them.")
		u.Blank()
	} else if t.sel.Distinct > 0 {
		u.Say("Saving %s, %s. A file the check already holds whole is saved at once; the", nFiles(t.sel.Distinct), humanBytes(t.sel.Bytes))
		u.Say("others come from the public gateways, which answer a limited number of requests a")
		u.Say("minute. Every block is checked against its CID before it is kept. You can close this")
		u.Say("window at any time: run the program again with the same folder and it continues.")
		u.Blank()
	}
	bctx, stop := notify(ctx)
	defer stop()
	res, err := t.sess.Backup(bctx, wallet.BackupOptions{IgnoreSpace: true, Node: t.kc})
	if err != nil {
		t.logger.Error("backup", "err", netutil.Clean(err.Error(), 300))
		u.Say("The backup could not run: %s", netutil.Clean(err.Error(), 200))
		return err
	}
	t.logger.Info("backup done", "total", res.Total, "already", res.AlreadyDone, "new", res.BackedUp, "failed", res.Failed, "remaining", res.Remaining)
	if res.Stopped != nil {
		return t.stopped(res.Stopped)
	}

	u.Blank()
	u.Say("Writing the named files into %s ...", filepath.Join(t.dir, "media"))
	if err := t.sess.NameFiles(bctx); err != nil {
		t.logger.Error("naming", "err", netutil.Clean(err.Error(), 300))
		if errors.Is(err, context.Canceled) || bctx.Err() != nil {
			return t.stopped(context.Canceled)
		}
		if fsutil.IsDiskFull(err) || errors.Is(err, fsutil.ErrDiskFull) {
			return t.stopped(fsutil.ErrDiskFull)
		}
		u.Say("The named files could not be written: %s", netutil.Clean(err.Error(), 200))
		return err
	}
	if _, err := t.sess.Report(wallet.PlainAdvice()); err != nil {
		u.Say("The report could not be saved: %s", netutil.Clean(err.Error(), 200))
		t.logger.Error("report", "err", netutil.Clean(err.Error(), 300))
		return err
	}
	t.logger.Info("report written")
	t.report()
	return nil
}

// stopped tells why the saving stopped and what to do. The last complete
// report stays as it was: nothing is rewritten for a run that did not end.
func (t *tokenRun) stopped(err error) error {
	u := t.u
	u.Blank()
	u.Say("%s", stopNote(err, t.opt.now()))
	if fileExists(filepath.Join(t.dir, "report.txt")) {
		u.Say("The report was not rewritten, so report.txt is as the last complete run left it.")
	} else {
		u.Say("No report was written yet; the next run that finishes writes one.")
	}
	if errors.Is(err, context.Canceled) {
		return errInterrupted
	}
	return errStopped
}

// report says on screen what the run did.
func (t *tokenRun) report() {
	u := t.u
	o := t.sess.Outcome()
	u.Heading("Report")
	tokens := "tokens"
	if o.Tokens == 1 {
		tokens = "token"
	}
	u.Say("%s %s:", thousands(o.Tokens), tokens)
	u.Say("  every file saved: %s", thousands(o.Every))
	u.Say("  some files saved, some not: %s", thousands(o.Some))
	u.Say("  no file saved: %s", thousands(o.None))
	u.Say("  no file to save: %s", thousands(o.NoFile))
	u.Blank()
	u.Say("Saved: %s, named after their token in the media folder.", nFiles(o.Saved))
	if o.Same > 0 {
		u.Say("  Same content as the token's image, no second copy written: %s", thousands(o.Same))
	}
	if o.Inline > 0 {
		u.Say("  Saved from the metadata on the blockchain itself: %s", thousands(o.Inline))
	}
	if o.Folders > 0 {
		u.Say("  Folders and other content, kept in the cars folder with no named file: %s", thousands(o.Folders))
	}
	if n := o.NotFound; n > 0 {
		u.Blank()
		u.Say("Not found anywhere: %s. Ask the people behind the project for the originals,", nFiles(n))
		u.Say("and run the program again later with the same folder; answer yes when it asks")
		u.Say("\"Look for them again?\", as content sometimes comes back.")
	}
	if n := o.Web + o.Arweave; n > 0 {
		u.Blank()
		u.Say("On the web or on Arweave, not saved: %s. This program saves files from IPFS", nFiles(n))
		u.Say("only; index.csv lists these addresses.")
	}
	if n := o.PathNot; n > 0 {
		u.Blank()
		u.Say("Pointing into a folder that has no file of the name the token gives: %s. The", nFiles(n))
		u.Say("folder was found, so running again will not change this; index.csv lists them.")
	}
	if n := o.NotAnswered + o.Failed + o.NotYet; n > 0 {
		u.Blank()
		u.Say("Not saved this time: %s (a gateway was busy or a transfer broke off). Run", nFiles(n))
		u.Say("the program again with the same folder; it asks again for these only.")
	}
	if n := o.Bigger; n > 0 {
		u.Blank()
		u.Say("Larger than the file's first block says: %s. An earlier run stopped them at the", nFiles(n))
		u.Say("size limit. Run the program again and answer yes to the question about large")
		u.Say("files to save them.")
	}
	if n := o.LeftOut - o.DriveFull; n > 0 {
		u.Blank()
		u.Say("Left out for their size: %s. Run the program again and answer yes to the", nFiles(n))
		u.Say("question about large files. For downloads and print files, answer yes to the")
		u.Say("question about them and then to the one about those over 100 MB.")
	}
	if n := o.DriveFull; n > 0 {
		u.Blank()
		u.Say("Left out because the drive's format cannot hold them: %s. Choose a folder on", nFiles(n))
		u.Say("a drive formatted as NTFS or exFAT to save them.")
	}
	if n := o.Listed; n > 0 {
		u.Blank()
		u.Say("Listed but not saved: %s named by something other than an image, a file or a", nFiles(n))
		u.Say("logo. Run the program again and answer yes to the question about them to save them.")
	}
	if n := o.Script; n > 0 {
		u.Blank()
		u.Say("Warning: %s of the saved files can run script when you open them in a browser", thousands(n))
		u.Say("(HTML and SVG files; index.csv marks them). Opening one runs it, and lets it load")
		u.Say("whatever it links to from the internet, which shows this computer's IP address to")
		u.Say("whoever the link names. Open them only if you trust the token.")
	}
	u.Blank()
	u.Say("Backup folder: %s", t.dir)
	u.Say("  media      the named files")
	u.Say("  index.csv  every reference of every token and what happened to it")
	u.Say("  others.csv the references outside image, files and logo")
	u.Say("  report.txt the full report, with what you can do about each file not saved")
	u.Say("Keep the backup folder. Its cars folder holds the original IPFS blocks of every file,")
	u.Say("which a later version of this program can pin on a service for you.")
}

// askOtherOver asks whether to save the references outside image, files and
// logo that are over 100 MB, and returns the cap that answer gives them.
func (t *tokenRun) askOtherOver(sum wallet.CheckSummary) (int64, error) {
	u := t.u
	n := sum.OtherOver
	if n == 1 {
		u.Say("The 1 file over 100 MB is %s.", humanBytes(sum.OtherOverBytes))
	} else {
		u.Say("The %s files over 100 MB are %s in all.", thousands(n), humanBytes(sum.OtherOverBytes))
	}
	yes, err := u.YesNo("Save "+pick(n, "it", "them")+" too?", false)
	if err != nil {
		return int64(bigFile), err
	}
	if yes {
		return 0, nil
	}
	return int64(bigFile), nil
}

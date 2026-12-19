package wizard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/pinata"
	"github.com/crypto2099/repinit/internal/report"
	"github.com/crypto2099/repinit/internal/restore"
)

// Pinata's console, and its smallest paid plan, Picnic, from its pricing
// page as read on 2026-12-09.
const (
	pinataConsole = "https://app.pinata.cloud"

	picnicFiles     = 5_000_000
	picnicBytes     = 1_000_000_000_000
	picnicBandwidth = 500_000_000_000
	picnicRequests  = 1_000_000
)

// pinataRequestsPerFile is about how many requests sending and checking
// one file takes: the upload, a file list and the read-back.
const pinataRequestsPerFile = 3

// pinOnPinata is step 7: upload every backed-up file Pinata's upload can
// take to the user's Pinata account, each under its original CID, then
// read each one back through the account's gateway and check it. It
// returns a note for the report if the step could not run or stopped
// early, and the reason it stopped, if it did.
func pinOnPinata(ctx context.Context, u *UI, m *manifest.Manifest, opt Options, logger *slog.Logger) (string, error) {
	if strings.EqualFold(opt.Pinata, "none") {
		u.Say("Not using Pinata.")
		return "", nil
	}
	backedUp := report.Tally(m).BackedUp
	if backedUp == 0 {
		u.Say("Nothing is backed up yet, so there is nothing to pin.")
		return "", nil
	}
	earlier := pinCounts(m, manifest.KindPinata, false, nil).pinned
	u.Say("Pinata is another pinning service: it keeps your files on IPFS on its own")
	u.Say("servers, so marketplaces and wallets can load them whether or not your")
	u.Say("computer is on. Its free plan holds up to 500 files and 1 GB.")
	u.Say("This version sends Pinata single files of up to 100 MB, each uploaded so")
	u.Say("that it keeps its original CID. Folders, and files made with settings")
	u.Say("Pinata's upload does not offer, are not sent; the report lists them.")
	switch {
	case earlier == 0:
	case earlier >= backedUp:
		u.Say("An earlier run pinned your backed-up files on Pinata. To check that they")
		u.Say("are still there, enter your Pinata key again.")
	default:
		u.Say("An earlier run pinned %d of your %d backed-up files on Pinata. To check", earlier, backedUp)
		u.Say("them and send the rest, enter your Pinata key again.")
	}
	yes, err := u.YesNo("Pin your backups on Pinata?", earlier > 0)
	if err != nil || !yes {
		u.Say("Not using Pinata. To pin your files there later, run the program again")
		u.Say("and answer yes. It sends them from the backup folder.")
		return "", nil
	}
	u.Blank()
	dest, note := pinataKey(ctx, u, opt, logger)
	if dest == nil {
		return note, nil
	}
	u.Blank()
	u.Say("Pinata's free plan holds 500 files and 1 GB. On it, this program sends only")
	u.Say("what fits in the plan, counting what your account holds now.")
	free, err := u.YesNo("Is your Pinata account on the free plan?", true)
	if err != nil {
		u.Say("Not using Pinata.")
		return "", nil
	}
	dest.Free = free
	u.Say("Reading the list of the files in your Pinata account...")
	acct, err := dest.Walk(ctx)
	if err != nil {
		u.Say("Could not read the list of the files in your Pinata account: %v", err)
		logger.Warn("pinata walk", "err", err)
		return "Nothing was pinned on Pinata: its list of your files could not be read (" + err.Error() + ").\n" +
			"Run the program again to pin your files there.", nil
	}
	logger.Info("pinata account", "files", acct.Files, "bytes", acct.Bytes, "complete", acct.Complete)
	u.Blank()
	u.Say("This uploads each file Pinata can take to your Pinata account, checks that")
	u.Say("Pinata gives it its original CID, then reads it back through your Pinata")
	u.Say("gateway and checks it. The backup folder is only read, never changed.")
	u.Blank()

	plan := &pinataPlan{ctx: ctx, dest: dest, acct: acct, free: free, opt: opt}
	return pinAll(ctx, u, m, target{
		dest:     dest,
		on:       "on Pinata",
		room:     func(counts) (bool, error) { return plan.room(u, m) },
		question: plan.question,
		workers:  plan.workers,
		stopNote: pinataStopNote,
	}, opt, logger)
}

// pinataKey asks for a Pinata key's JWT, checks it with a call that needs
// it, and finds the account's dedicated gateway. It returns nil if the
// user skips, the key is refused three times, or Pinata cannot be used; in
// the last case with a note for the report.
// waitNoteAfter is the shortest wait before a call to Pinata is made
// again that is shown on screen; shorter ones pass without a word.
var waitNoteAfter = 3 * time.Second

func pinataKey(ctx context.Context, u *UI, opt Options, logger *slog.Logger) (*restore.Pinata, string) {
	u.Say("This needs a Pinata API key:")
	u.Say("  1. Sign in at %s. Signing up is free.", pinataConsole)
	u.Say("  2. Open API Keys and choose New Key.")
	u.Say("  3. Leave Admin off, and give the key only these permissions: Files, read")
	u.Say("     and write; Gateways, read.")
	u.Say("  4. Name the key and create it. Pinata shows an API key, an API secret and")
	u.Say("     a JWT, once. Copy the JWT: the longest of the three.")
	u.Say("Your files are uploaded to that account. What you paste will not show on")
	u.Say("screen. It is used only while this program runs and is never saved.")
	api, uploads := pinata.API, pinata.Uploads
	if opt.PinataURL != "" {
		api, uploads = opt.PinataURL, opt.PinataURL
	}
	pace := opt.PinataPace
	if pace == 0 {
		pace = pinata.DefaultPace
	}
	free := 0
	for tries := 0; tries < 3; tries++ {
		jwt, err := u.Secret("Pinata JWT (or press Enter to skip)")
		jwt = strings.TrimSpace(jwt)
		if err != nil || jwt == "" {
			u.Say("Not using Pinata.")
			return nil, ""
		}
		// Pinata's button that copies a key's three values gives three
		// labelled lines, and each arrives here as its own answer. The
		// JWT's line is taken as the JWT; the other two lines do not use
		// up a try.
		if label, rest, ok := pinataLabel(jwt); ok {
			switch {
			case label == "jwt" && looksLikeJWT(rest):
				jwt = rest
			case label != "jwt":
				u.Say("That line is the %s, which Pinata copies together with the JWT. It", strings.Replace(label, "api", "API", 1))
				u.Say("was not sent anywhere. Only the JWT is wanted here: the line that starts")
				u.Say("with JWT, or the JWT on its own.")
				if free < 10 {
					free++
					tries--
				}
				continue
			}
		}
		// Nothing that is not shaped like a JWT is sent: a project ID or
		// a Filebase token still on the clipboard would otherwise go to
		// Pinata.
		switch k := secretShape(jwt); k {
		case secretPinataInText:
			u.Say("That has a Pinata JWT inside other text, so it was not sent anywhere.")
			u.Say("Paste only the JWT, the long value that starts with eyJ, with nothing")
			u.Say("before or after it.")
			continue
		case secretPinataKey, secretPinataSecret:
			which := "API key"
			if k == secretPinataSecret {
				which = "API secret"
			}
			u.Say("That looks like the %s Pinata shows beside the JWT, so it was not", which)
			u.Say("sent anywhere. When Pinata makes a key it shows three values: an API key,")
			u.Say("an API secret and a JWT. This program needs the JWT, the longest of the")
			u.Say("three, with two dots in it.")
			continue
		}
		if refuseSecret(u, jwt, "a Pinata key", "Copy the JWT Pinata showed when it\nmade the key.", secretPinata) {
			continue
		}
		if !pinata.LooksLikeJWT(jwt) {
			u.Say("That is not a JWT, so it was not sent anywhere. When Pinata makes a key")
			u.Say("it shows three things: an API key, an API secret and a JWT. Paste the")
			u.Say("JWT, the longest of the three, with two dots in it. If you no longer")
			u.Say("have it, make a new key: Pinata shows the JWT only once.")
			continue
		}
		c := pinata.New(api, uploads, jwt, pace)
		if opt.PinataURL != "" {
			c.GatewayBase = opt.PinataURL
		}
		d := restore.NewPinata(c, "")
		d.Wait, d.Settle = opt.PinataRetryWait, opt.PinataRetryWait
		d.OnWait = func(why string, wait time.Duration) {
			if wait < waitNoteAfter {
				return
			}
			u.Say("%s, so this program waits %s before asking again.", why, wait.Round(time.Second))
			logger.Info("pinata wait", "why", why, "wait", wait)
		}
		pctx, cancel := context.WithTimeout(ctx, d.ProbeTimeout())
		err = d.Probe(pctx)
		cancel()
		switch {
		case err == nil:
		case pinata.NoScope(err):
			u.Say("Pinata accepted the key, but it lacks a permission this needs: reading")
			u.Say("your files. Make a key with Files read and write and Gateways read, then")
			u.Say("paste its JWT.")
			logger.Warn("pinata key without scope", "err", err)
			continue
		case pinata.Refused(err):
			u.Say("Pinata did not accept that key. Check that you copied the whole JWT,")
			u.Say("then paste it again.")
			var e *pinata.Error
			if errors.As(err, &e) && e.Message != "" {
				u.Say("Pinata said: %s", e.Message)
			}
			logger.Warn("pinata key refused", "err", err)
			continue
		default:
			u.Say("Could not use Pinata: %v", err)
			logger.Warn("pinata", "err", err)
			return nil, "Nothing was pinned on Pinata: " + err.Error() + ".\n" +
				"Run the program again to pin your files there."
		}
		u.Say("Pinata accepted the key.")
		base, again, note := pinataGateway(ctx, u, c, logger)
		switch {
		case base != "":
			d.Gateway = base
			logger.Info("pinata", "api", api, "gateway", base)
			return d, ""
		case again:
			continue
		default:
			return nil, note
		}
	}
	u.Say("Not using Pinata.")
	return nil, ""
}

// pinataGateway finds the account's dedicated gateway, through which each
// file is read back. With none, it says how to make one and looks again
// when the user asks. It returns the gateway's address, or whether to ask
// for another key, or neither, with a note for the report if Pinata could
// not be used.
func pinataGateway(ctx context.Context, u *UI, c *pinata.Client, logger *slog.Logger) (string, bool, string) {
	for {
		gctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		gws, err := c.Gateways(gctx)
		cancel()
		switch {
		case pinata.Refused(err):
			u.Say("That key cannot read your Pinata gateways. This program reads each file")
			u.Say("back through your gateway to check it, so the key needs Gateways read as")
			u.Say("well as Files read and write. Make a key with those, then paste its JWT.")
			logger.Warn("pinata gateways refused", "err", err)
			return "", true, ""
		case err != nil:
			u.Say("Could not list your Pinata gateways: %v", err)
			logger.Warn("pinata gateways", "err", err)
			return "", false, "Nothing was pinned on Pinata: its list of your gateways could not be read (" + err.Error() + ").\n" +
				"Run the program again to pin your files there."
		case len(gws) == 0:
			u.Say("Your Pinata account has no dedicated gateway. This program reads each")
			u.Say("file back through it to check it. In Pinata, open Gateways and create")
			u.Say("one, then answer y to look again.")
			yes, err := u.YesNo("Look again?", true)
			if err != nil || !yes {
				u.Say("Not using Pinata.")
				return "", false, ""
			}
			continue
		}
		base, err := c.GatewayBaseFor(gws[0].Domain)
		if err != nil {
			u.Say("Could not use your Pinata gateway: %v", err)
			return "", false, "Nothing was pinned on Pinata: " + err.Error() + "."
		}
		u.Say("Files are read back through your gateway at %s.", base)
		return base, false, ""
	}
}

// pinataPlan works out, before anything is sent, what this run would add
// to the Pinata account. It sorts each file with the destination's own
// Classify, so the numbers shown are the ones the run sends.
type pinataPlan struct {
	ctx  context.Context
	dest *restore.Pinata
	acct restore.PinataAccount
	free bool
	opt  Options

	// What room found, in the order the files are sent.
	held, notFile, large, noProfile, unreadable int
	send, fit                                   int
	sendBytes, fitBytes                         int64
	readBytes, fitRead                          int64
}

// room shows what the account holds, what this run adds and, on the free
// plan, what fits. It reports whether to go ahead.
func (p *pinataPlan) room(u *UI, m *manifest.Manifest) (bool, error) {
	if p.free && !p.acct.Complete {
		u.Say("The list of the files in your Pinata account could not be read to the end")
		u.Say("(%s), so the room left on the free plan is not known. Nothing is sent.", p.acct.Why)
		u.Say("Run the program again later.")
		return false, nil
	}
	if err := p.count(u, m); err != nil {
		return false, err
	}
	u.Say("Your Pinata account holds %d files, %s, now.", p.acct.Files, humanBytes(p.acct.Bytes))
	u.Say("Of your backed-up files not pinned on Pinata yet:")
	if p.held > 0 {
		u.Say("  %d of your backed-up files are there already. They are checked without", p.held)
		u.Say("  sending them again.")
	}
	if p.notFile > 0 {
		u.Say("  %d are folders or other content that is not a single file, which this", p.notFile)
		u.Say("  version cannot send to Pinata.")
	}
	if p.large > 0 {
		u.Say("  %d are over 100 MB, which this version does not send to Pinata.", p.large)
	}
	if p.noProfile > 0 {
		u.Say("  %d were made with settings Pinata's upload does not offer, so an upload", p.noProfile)
		u.Say("  would give them another CID. They are not sent.")
	}
	if p.unreadable > 0 {
		u.Say("  %d could not be read from the backup folder. The run checks them again", p.unreadable)
		u.Say("  and the report says what happened.")
	}
	u.Say("  %d files, %s in all, can be uploaded.", p.send, humanBytes(p.sendBytes))
	if p.send == 0 {
		return true, nil
	}
	sending := p.send
	if p.free {
		sending = p.fit
	}
	pace := p.opt.PinataPace
	if pace <= 0 {
		pace = pinata.DefaultPace
	}
	perMinute := int(time.Minute / pace)
	minutes := (sending*pinataRequestsPerFile + perMinute - 1) / perMinute
	u.Say("This program sends Pinata fewer requests than its limit of 60 a minute, and")
	u.Say("each file takes about three, so this takes about %d %s.", minutes, plural(minutes, "minute"))
	u.Blank()
	if p.free {
		if p.fit == p.send {
			u.Say("All of them fit in the free plan's 500 files and 1 GB.")
		} else {
			u.Say("Only %d of them, %s in all, fit in the free plan's 500 files and 1 GB,", p.fit, humanBytes(p.fitBytes))
			u.Say("counting what your account holds now. Only what fits is sent, files")
			u.Say("Blockfrost lists as pinned first. The report lists the rest as not sent.")
			u.Say("A paid Pinata plan holds more: Picnic is $20 a month for 1 TB and 5 million")
			u.Say("files (Pinata's pricing page, read 9 December 2026). Filebase's free plan")
			u.Say("is another place for them.")
		}
		u.Say("Each file is checked by reading it back through your Pinata gateway, which")
		u.Say("uses some of your plan's monthly gateway bandwidth and requests: about")
		u.Say("%s and one request for each file sent.", humanBytes(p.fitRead))
		return true, nil
	}
	u.Say("Picnic, Pinata's smallest paid plan, includes 1 TB of storage, 5 million")
	u.Say("files, 500 GB of gateway bandwidth and 1 million requests a month. Past")
	u.Say("those, Pinata's pricing page lists $0.07 per GB stored, $0.10 per GB of")
	u.Say("bandwidth and $0.20 per 10,000 requests (read 9 December 2026).")
	u.Say("Each file is checked by reading it back through your Pinata gateway, which")
	u.Say("uses about %s of gateway bandwidth and one request for each file.", humanBytes(p.readBytes))
	files := p.acct.Files + int64(p.send)
	bytes := p.acct.Bytes + p.sendBytes
	if files <= picnicFiles && bytes <= picnicBytes && p.readBytes <= picnicBandwidth && int64(p.send*pinataRequestsPerFile) <= picnicRequests {
		return true, nil
	}
	u.Say("This run would take your account past what Picnic includes, so Pinata may")
	u.Say("charge for the extra.")
	a, err := u.Ask("Type yes to go ahead", "")
	if err != nil || !strings.EqualFold(strings.TrimSpace(a), "yes") {
		return false, nil
	}
	return true, nil
}

// count sorts the files not pinned on Pinata yet in the order the run
// takes them, with the same decision Put makes for each, which it keeps
// so that the run does not make it again.
func (p *pinataPlan) count(u *UI, m *manifest.Manifest) error {
	pending := restore.Pending(m, manifest.KindPinata, restore.Config{Recheck: p.opt.Reverify})
	if len(pending) > 0 {
		u.Say("Looking through %d backed-up %s to see which Pinata's upload can take...", len(pending), plural(len(pending), "file"))
	}
	filesLeft := restore.PinataFreeFiles - p.acct.Files
	bytesLeft := restore.PinataFreeBytes - p.acct.Bytes
	for _, c := range pending {
		id, err := cid.Decode(c.CID)
		if err != nil {
			continue
		}
		if p.dest.Holds(id) {
			p.held++
			continue
		}
		fit, err := p.dest.Classify(p.ctx, id, c.CAR)
		if err != nil {
			if p.ctx.Err() != nil {
				return p.ctx.Err()
			}
			p.unreadable++
			continue
		}
		if fit.NotSent != nil {
			switch fit.NotSent.Reason {
			case manifest.NotSentNotFile:
				p.notFile++
			case manifest.NotSentLarge:
				p.large++
			default:
				p.noProfile++
			}
			continue
		}
		p.send++
		p.sendBytes += fit.DAGBytes
		p.readBytes += fit.Size
		if filesLeft >= 1 && fit.DAGBytes <= bytesLeft {
			filesLeft--
			bytesLeft -= fit.DAGBytes
			p.fit++
			p.fitBytes += fit.DAGBytes
			p.fitRead += fit.Size
		}
	}
	return nil
}

func (p *pinataPlan) question(counts) string {
	n := p.send
	if p.free {
		n = p.fit
	}
	switch {
	case n > 0 && p.held > 0:
		return fmt.Sprintf("Upload %d %s to Pinata, and check those and the %d already there?", n, plural(n, "file"), p.held)
	case n > 0:
		return fmt.Sprintf("Upload %d %s to Pinata and check %s?", n, plural(n, "file"), itThem(n))
	case p.held > 0:
		return fmt.Sprintf("Check the %d %s already in your Pinata account?", p.held, plural(p.held, "file"))
	}
	return "Go on? Nothing is uploaded, and the report lists why each file was not sent."
}

// workers sends one file at a time when not everything fits in the free
// plan, so files go strictly in order, pinned ones first.
func (p *pinataPlan) workers() int {
	if p.free && p.fit < p.send {
		return 1
	}
	return p.opt.Concurrency
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func itThem(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

func pinataStopNote(err error) string {
	if note, ok := commonStopNote(err); ok {
		return note
	}
	var last *restore.StopAfterError
	switch {
	case errors.As(err, &last):
		return last.Note
	case errors.Is(err, pinata.ErrUnreachable):
		return "Pinata could not be reached, so pinning there stopped. Check the internet\n" +
			"connection, then run the program again with the same folder. It continues\n" +
			"where it stopped."
	case restore.AccountUnknown(err):
		return "The list of the files in your Pinata account could not be read to the end,\n" +
			"so the room left on the free plan is not known and pinning there stopped.\n" +
			"Run the program again later with the same folder."
	case pinata.Busy(err):
		return "Pinata kept answering that it is busy (" + err.Error() + "),\n" +
			"so pinning there stopped. Run the program again later with the same folder.\n" +
			"It continues where it stopped."
	case pinata.Refused(err):
		return "Pinata refused a request partway through (" + err.Error() + "),\n" +
			"so pinning there stopped. The key needs Files read and write and Gateways\n" +
			"read; if it was deleted, make a new one. Then run the program again with\n" +
			"the same folder. It continues where it stopped."
	case errors.Is(err, restore.ErrServiceTrouble):
		return "Pinata answered with an error when asked which files it holds\n" +
			"(" + err.Error() + "), so pinning there stopped and nothing was\n" +
			"recorded as lost. Run the program again later with the same folder.\n" +
			"It continues where it stopped."
	}
	return "Pinning on Pinata stopped: " + err.Error()
}

// askLargeFiles lists the backed-up files over 100 MB, once, before the
// pinning services, and recommends keeping them in the backup folder only.
// It asks whether to pin them on Filebase, and returns them to leave out
// there if the answer is no. Pinata never takes them in this version.
func askLargeFiles(u *UI, m *manifest.Manifest, opt Options, logger *slog.Logger) map[string]*restore.NotSentError {
	noFilebase, noPinata := strings.EqualFold(opt.Filebase, "none"), strings.EqualFold(opt.Pinata, "none")
	if noFilebase && noPinata {
		return nil
	}
	type big struct {
		cid, car   string
		size       int64
		folder     bool
		onFilebase bool
	}
	var all []big
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if report.Categorize(p) == report.CatBackedUp {
				b := big{cid: p.CID, car: m.AbsPath(p.Backup.CAR)}
				if r := p.Restores[manifest.KindFilebase]; r != nil && r.Status == manifest.RestoreOK {
					b.onFilebase = true
				}
				all = append(all, b)
			}
		}
	})
	var large []big
	folders, onFilebase := 0, 0
	for _, b := range all {
		id, err := cid.Decode(b.cid)
		if err != nil {
			continue
		}
		// A folder is measured by the size of all it holds: what the
		// question is about, room on a plan and traffic, is the same.
		if size, file, err := restore.BackupSize(b.car, id); err == nil && size > restore.LargeFile {
			b.size, b.folder = size, !file
			large = append(large, b)
			if b.folder {
				folders++
			}
			if b.onFilebase {
				onFilebase++
			}
		}
	}
	if len(large) == 0 {
		return nil
	}
	what := "files"
	if folders > 0 {
		what = "files or folders"
	}
	u.Heading("Files over 100 MB")
	switch {
	case len(large) == 1 && folders == 1:
		u.Say("One of your backed-up folders holds over 100 MB:")
	case len(large) == 1:
		u.Say("One of your backed-up files is over 100 MB:")
	default:
		u.Say("%d of your backed-up %s are over 100 MB:", len(large), what)
	}
	for _, b := range large {
		kind := ""
		if b.folder {
			kind = "  (folder)"
		}
		u.Say("  %s  %s%s", b.cid, humanBytes(b.size), kind)
	}
	logger.Info("large files", "count", len(large))
	u.Say("Content this large fills a pinning service's free plan quickly, and every time")
	u.Say("someone loads one, it counts against the plan's monthly traffic. The")
	u.Say("recommendation is to keep them in the backup folder only. If one of them")
	u.Say("can no longer be found on IPFS later, pin that one on its own then, or")
	u.Say("serve them from an IPFS node of your own.")
	switch {
	case noPinata:
	case folders > 0:
		u.Say("This version of the program never sends files over 100 MB, or folders, to")
		u.Say("Pinata.")
	default:
		u.Say("This version of the program never sends files over 100 MB to Pinata.")
	}
	if noFilebase {
		return nil
	}
	yes, err := u.YesNo("If you pin your files on Filebase, pin these there too?", false)
	if err == nil && yes {
		u.Say("They are pinned on Filebase with the rest, if you choose Filebase.")
		return nil
	}
	switch {
	case onFilebase == len(large):
		u.Say("An earlier run pinned them on Filebase. They stay pinned there and are only")
		u.Say("checked; nothing is sent again.")
	case onFilebase > 0:
		u.Say("The %d an earlier run pinned on Filebase stay pinned there and are only", onFilebase)
		u.Say("checked. The rest stay in the backup folder only, and the report lists them.")
	default:
		u.Say("They stay in the backup folder only, and the report lists them.")
	}
	leave := map[string]*restore.NotSentError{}
	for _, b := range large {
		text := "not sent: you chose to keep this file, over 100 MB, in the backup folder only"
		if b.folder {
			text = "not sent: you chose to keep this folder, over 100 MB, in the backup folder only"
		}
		leave[b.cid] = &restore.NotSentError{Reason: manifest.NotSentUserChoice, Text: text}
	}
	return leave
}

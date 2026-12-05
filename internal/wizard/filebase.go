package wizard

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/crypto2099/repinit/internal/blockfrost"
	"github.com/crypto2099/repinit/internal/kubo"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/report"
	"github.com/crypto2099/repinit/internal/restore"
)

// Filebase's free plan, from its pricing page as read on 2026-12-04.
const (
	filebaseFreeFiles = 500
	filebaseFreeBytes = 5_000_000_000
	filebaseConsole   = "https://console.filebase.com"
)

// pinOnFilebase is step 6: pin every backed-up CID in the user's Filebase
// bucket, then read each one back from Filebase and check it. It returns a
// note for the report if the step could not run or stopped early, and the
// reason it stopped, if it did.
func pinOnFilebase(ctx context.Context, u *UI, m *manifest.Manifest, opt Options, logger *slog.Logger) (string, error) {
	if strings.EqualFold(opt.Filebase, "none") {
		u.Say("Not using Filebase.")
		return "", nil
	}
	if report.Tally(m).BackedUp == 0 {
		u.Say("Nothing is backed up yet, so there is nothing to pin.")
		return "", nil
	}
	backedUp := report.Tally(m).BackedUp
	earlier := pinCounts(m, manifest.KindFilebase, false).pinned
	u.Say("Filebase is a pinning service: it keeps your files on IPFS on its own")
	u.Say("servers, so marketplaces and wallets can load them whether or not your")
	u.Say("computer is on. Blockfrost recommends it for IPFS. Its free plan holds up")
	u.Say("to 500 files and 5 GB.")
	switch {
	case earlier == 0:
	case earlier >= backedUp:
		u.Say("An earlier run pinned your backed-up files on Filebase. To check that they")
		u.Say("are still there, enter your Filebase token again.")
	default:
		u.Say("An earlier run pinned %d of your %d backed-up files on Filebase. To check", earlier, backedUp)
		u.Say("them and pin the rest, enter your Filebase token again.")
	}
	yes, err := u.YesNo("Pin your backups on Filebase?", earlier > 0)
	if err != nil || !yes {
		u.Say("Not using Filebase. To pin your files there later, run the program again")
		u.Say("and answer yes. It pins them from the backup folder.")
		return "", nil
	}
	u.Blank()
	dest, note := filebaseToken(ctx, u, opt, logger)
	if dest == nil {
		return note, nil
	}
	u.Blank()
	u.Say("This sends each backed-up file to Filebase and pins it in your bucket, then")
	u.Say("reads it back from Filebase and checks it block by block. The backup folder")
	u.Say("is only read, never changed.")
	u.Blank()
	return pinAll(ctx, u, m, target{
		dest:     *dest,
		on:       "on Filebase",
		room:     func(c counts) (bool, error) { return filebaseRoom(u, c) },
		stopNote: filebaseStopNote,
	}, opt, logger)
}

// filebaseToken asks for the bucket's token and checks it with a call
// that needs it. It returns nil if the user skips, the token is refused
// three times, or Filebase cannot be used; in the last case with a note
// for the report.
func filebaseToken(ctx context.Context, u *UI, opt Options, logger *slog.Logger) (*restore.Filebase, string) {
	u.Say("This needs an IPFS RPC API token for one of your Filebase buckets:")
	u.Say("  1. Sign in at %s. Signing up is free.", filebaseConsole)
	u.Say("  2. If you have no IPFS bucket yet, create one under Buckets.")
	u.Say("  3. Open Access Keys. Under \"IPFS RPC API endpoint\", choose the bucket and")
	u.Say("     generate a token, then copy its Secret Access Token.")
	u.Say("Your files are pinned in that bucket. What you paste will not show on")
	u.Say("screen. It is used only while this program runs and is never saved.")
	base := opt.FilebaseURL
	if base == "" {
		base = restore.FilebaseRPC
	}
	for tries := 0; tries < 3; tries++ {
		tok, err := u.Secret("Filebase token (or press Enter to skip)")
		if err != nil || tok == "" {
			u.Say("Not using Filebase.")
			return nil, ""
		}
		// A project ID still on the clipboard would otherwise be sent to
		// Filebase.
		if blockfrost.LooksLikeProjectID(tok) {
			u.Say("That looks like your Blockfrost project ID, not a Filebase token, so it was")
			u.Say("not sent anywhere. Copy the Secret Access Token from Filebase's Access Keys page.")
			continue
		}
		d := restore.NewFilebase(base, tok)
		d.Wait = opt.FilebaseRetryWait
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		err = d.Probe(cctx)
		cancel()
		switch {
		case err == nil:
			u.Say("Filebase accepted the token.")
			logger.Info("filebase", "base", base)
			return &d, ""
		case restore.TokenRefused(err):
			u.Say("Filebase did not accept that token. Check that you copied the whole")
			u.Say("Secret Access Token, then paste it again.")
			var ke *kubo.Error
			if errors.As(err, &ke) && ke.Message != "" {
				u.Say("Filebase said: %s", ke.Message)
			}
			logger.Warn("filebase token refused", "err", err)
		default:
			u.Say("Could not use Filebase: %v", err)
			logger.Warn("filebase", "err", err)
			return nil, "Nothing was pinned on Filebase: " + err.Error() + ".\n" +
				"Run the program again to pin your files there."
		}
	}
	u.Say("Not using Filebase.")
	return nil, ""
}

// filebaseRoom warns when the files would go past Filebase's free plan. It
// reports whether to go ahead.
func filebaseRoom(u *UI, c counts) (bool, error) {
	files, bytes := c.todo+c.pinned, c.todoBytes+c.pinnedBytes
	if files <= filebaseFreeFiles && bytes <= filebaseFreeBytes {
		return true, nil
	}
	if c.pinned > 0 {
		u.Say("With the %d files pinned there already, this makes %d files, %s in all.", c.pinned, files, humanBytes(bytes))
	} else {
		u.Say("This pins %d files, %s in all.", files, humanBytes(bytes))
	}
	u.Say("Filebase's free plan holds up to 500 files and 5 GB, counting anything else")
	u.Say("in your account. If you are on the free plan, Filebase refuses the files past")
	u.Say("that limit: pinning may stop there, and the report lists them as not pinned.")
	u.Say("Everything pinned before then is kept. A paid plan holds more.")
	return u.YesNo("Pin anyway?", true)
}

func filebaseStopNote(err error) string {
	if note, ok := commonStopNote(err); ok {
		return note
	}
	switch {
	case errors.Is(err, kubo.ErrUnreachable):
		return "Filebase could not be reached, so pinning there stopped. Check the internet\n" +
			"connection, then run the program again with the same folder. It continues\n" +
			"where it stopped."
	case restore.ServiceBusy(err):
		return "Filebase kept answering that it is busy (" + err.Error() + "),\n" +
			"so pinning there stopped. Run the program again later with the same folder.\n" +
			"It continues where it stopped."
	case restore.TokenRefused(err):
		return "Filebase refused a request partway through (" + err.Error() + "),\n" +
			"so pinning there stopped. If your Filebase account is at its plan's limit\n" +
			"(500 files and 5 GB on the free plan), that may be why. If the token was\n" +
			"deleted, make a new one on Filebase's Access Keys page. Then run the\n" +
			"program again with the same folder. It continues where it stopped."
	case errors.Is(err, restore.ErrServiceTrouble):
		return "Filebase answered with an error when asked which files it holds\n" +
			"(" + err.Error() + "), so pinning there stopped and nothing was\n" +
			"recorded as lost. Run the program again later with the same folder.\n" +
			"It continues where it stopped."
	}
	return "Pinning on Filebase stopped: " + err.Error()
}

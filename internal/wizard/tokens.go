package wizard

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/crypto2099/repinit/internal/backup"
	"github.com/crypto2099/repinit/internal/bech32"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/koios"
	"github.com/crypto2099/repinit/internal/kubo"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/netutil"
	"github.com/crypto2099/repinit/internal/routing"
	"github.com/crypto2099/repinit/internal/wallet"
)

// historyLimit is how many mint histories a scan may read.
const historyLimit = 50

// flowSession is what the wallet flow uses of the wallet session, so a test
// can make one step fail the way a full disk does.
type flowSession interface {
	Scan(ctx context.Context, c *koios.Client, so wallet.ScanOptions) (wallet.ScanResult, error)
	ReadScan() (wallet.Counts, error)
	Summary() wallet.TokenSummary
	Check(ctx context.Context, co wallet.CheckOptions) error
	Summarize(limit int64) wallet.CheckSummary
	SummarizeFor(limit, maxFile int64) wallet.CheckSummary
	Largest(n int, limit int64) []wallet.Big
	Select(ctx context.Context, ch wallet.Choices) (wallet.Selection, error)
	Space() (need, free int64, err error)
	Backup(ctx context.Context, bo wallet.BackupOptions) (backup.Result, error)
	NameFiles(ctx context.Context) error
	Report(adv wallet.Advice) (string, error)
	Outcome() wallet.Outcome
}

// tokenRun is one run of the wallet and policy mode in one folder.
type tokenRun struct {
	u      *UI
	opt    Options
	dir    string
	m      *manifest.Manifest
	logger *slog.Logger
	sess   flowSession
	notes  *slowNotes
	kc     *kubo.Client
	prog   *checkProgress
	sel    wallet.Selection
	// saved says every selected file already has its CAR.
	saved bool
}

// runTokens backs up the files of the tokens in a wallet or under a policy.
func runTokens(ctx context.Context, u *UI, opt Options, mode runMode, def string) error {
	u.Say("This reads public information only. It never needs a recovery phrase or any")
	u.Say("key, signs nothing and moves nothing. It saves a checked copy of each file on")
	u.Say("this computer, named after its token, and says which files it could not find.")
	u.Say("Pinning these files on a service comes in a later version.")

	u.Heading("Step 1 of 7: where to keep the backup")
	ch, err := chooseFolder(u, opt, mode, def)
	if err != nil {
		return err
	}
	defer ch.lock.Unlock()
	logger, closeLog := openLog(ch.dir)
	defer closeLog()
	logger.Info("start", "version", opt.Version, "dir", ch.dir, "mode", "tokens")

	t := &tokenRun{u: u, opt: opt, dir: ch.dir, m: ch.m, logger: logger, notes: &slowNotes{now: opt.now}}
	ll := &lineLog{logger: logger, screen: func(done, total int) {
		u.Say("Read the metadata of %s of %s %s", thousands(done), thousands(total), pick(total, "token", "tokens"))
	}}
	sess, err := wallet.OpenSession(t.walletOptions(ch.dir), ll, ch.lock)
	if err != nil {
		u.Say("Cannot use the folder %s: %v", ch.dir, err)
		return err
	}
	defer sess.Close()
	t.sess = sess
	if opt.sessionHook != nil {
		t.sess = opt.sessionHook(sess)
	}

	u.Heading("Step 2 of 7: the wallet or the policy")
	in, scanAgain, err := t.chooseInput(ch.info)
	if err != nil {
		return err
	}

	u.Heading("Step 3 of 7: reading the tokens")
	if scanAgain {
		if err := t.scan(ctx, in); err != nil {
			return err
		}
	}
	return t.afterScan(ctx)
}

// chooseInput settles what to back up and whether to scan it. A folder that
// already holds a complete scan keeps it unless the user asks for a new one;
// a folder's record supplies the address, so it is not pasted again.
func (t *tokenRun) chooseInput(info folderInfo) (in wallet.Input, scanAgain bool, err error) {
	u := t.u
	src := info.src
	recorded := src != nil && (src.Address != "" || src.Policy != "")
	haveScan := info.kind != folderNew && fileExists(filepath.Join(t.dir, scanFile)) && (info.kind == folderTest || !src.ScannedAt.IsZero())
	if recorded {
		in, err = wallet.ParseInput(src.Address + src.Policy)
		if err != nil {
			u.Say("The record of this folder is damaged, so it cannot be continued. Use another folder.")
			return in, false, err
		}
		u.Say("This folder backs up %s.", describeInput(in))
	}
	if haveScan {
		what := "wallet"
		if info.kind == folderPolicy {
			what = "policy"
		}
		question := fmt.Sprintf("Scan the %s again?", what)
		if src != nil && !src.ScannedAt.IsZero() {
			question = fmt.Sprintf("Scan the %s again, to pick up tokens added or removed since %s?", what, src.ScannedAt.Local().Format("2 January 2006"))
		}
		again, err := u.YesNo(question, false)
		if err != nil {
			return in, false, err
		}
		if !again {
			u.Say("The earlier scan is used, and nothing is sent to Koios.")
			return in, false, nil
		}
	}
	if !recorded {
		if in, err = t.askInput(); err != nil {
			return in, false, err
		}
	}
	if !t.consent(in) {
		u.Say("Nothing was sent. Run the program again when you are ready.")
		return in, false, errNoConsent
	}
	if err := t.record(in); err != nil {
		return in, false, err
	}
	return in, true, nil
}

// errNoConsent ends the run when the user does not agree to the address
// being sent.
var errNoConsent = errors.New("nothing was sent")

// askInput asks for an address or a policy ID, hidden, three tries.
func (t *tokenRun) askInput() (wallet.Input, error) {
	u := t.u
	u.Say("Paste the wallet's address (it starts with addr1 or stake1) or the policy ID")
	u.Say("(56 letters and digits). Nothing shows while you paste; the program shows it")
	u.Say("back once it has checked it, so that a recovery phrase pasted by mistake never")
	u.Say("appears on screen. This program never needs a recovery phrase or any key.")
	for tries := 0; tries < 3; {
		line, err := u.SecretLine("Address or policy ID")
		if err != nil {
			return wallet.Input{}, err
		}
		if line == "" {
			u.Say("Nothing was entered.")
			continue
		}
		if refuseInput(u, line) {
			tries++
			continue
		}
		in, err := wallet.ParseInput(line)
		if err != nil {
			u.Say("%s", err.Error())
			tries++
			continue
		}
		t.logger.Info("input accepted", "kind", inputName(in))
		if in.Kind == wallet.InputPolicy {
			u.Say("Policy: %s.", in.Policy)
		} else {
			u.Say("Wallet: %s.", in.Short)
		}
		if in.FromPayment {
			u.Say("The address you pasted is one address of this wallet, so the whole wallet is")
			u.Say("read, through its stake address.")
		}
		if in.NoStake {
			u.Say("This address does not name its wallet's stake key, so only the tokens at")
			u.Say("this one address are read.")
		}
		return in, nil
	}
	return wallet.Input{}, errors.New("no address or policy ID was accepted")
}

// refuseInput refuses a line that looks like a recovery phrase or a key, or
// is one of this program's own secrets, in fixed words that never include
// the line, and reports whether it did.
func refuseInput(u *UI, line string) bool {
	var msg string
	switch wallet.ScreenSecret(line) {
	case wallet.ScreenedPhrase:
		msg = "This looks like a recovery phrase."
	case wallet.ScreenedPrivateKey:
		msg = "This looks like a private key."
	case wallet.ScreenedPublicKey:
		u.Say("This looks like a public key. It cannot spend anything, but it is not an")
		u.Say("address either. Nothing was sent; paste an address (it starts with addr1 or")
		u.Say("stake1) or a policy ID.")
		return true
	}
	if msg != "" {
		u.Say("%s It was not sent anywhere, and what you pasted is not", msg)
		u.Say("shown or saved. This program never needs a recovery phrase or any key: paste")
		u.Say("an address (it starts with addr1 or stake1) or a policy ID instead.")
		return true
	}
	return refuseSecret(u, line, "a wallet address or a policy ID", "Paste an address (it starts with addr1 or stake1) or a policy ID.")
}

func inputName(in wallet.Input) string {
	if in.Kind == wallet.InputPolicy {
		return "policy"
	}
	return "wallet"
}

// describeInput is what is shown of an accepted input.
func describeInput(in wallet.Input) string {
	if in.Kind == wallet.InputPolicy {
		return "policy " + in.Policy
	}
	return "wallet " + in.Short
}

// consent says what is sent where and asks, without a default, whether to
// go ahead.
func (t *tokenRun) consent(in wallet.Input) bool {
	u := t.u
	what, owner := "address", "wallet's"
	if in.Kind == wallet.InputPolicy {
		what, owner = "policy ID", "policy's"
	}
	u.Blank()
	u.Say("The %s is sent to Koios (%s), a public service, which sees it", what, hostOf(t.koiosURL()))
	u.Say("together with this computer's IP address. It lists the %s tokens and their", owner)
	u.Say("metadata.")
	if t.opt.KoiosToken != "" {
		u.Say("A Koios token is in use. Koios links each token to its owner's wallet account,")
		u.Say("so Koios can tie this %s to that account.", what)
	}
	if sent := t.sentTo(); sent != "" {
		u.Say("After that, only the files' CIDs, never the %s, are sent: %s", what, sent)
		u.Say("They see this computer's IP address and which files it asks for.")
	}
	ok, err := u.Confirm("Go ahead?")
	return err == nil && ok
}

// sentTo says where the files' CIDs go, from the routing service and the
// gateways in use.
func (t *tokenRun) sentTo() string {
	var parts []string
	if r := t.routerURL(); r != "" && !strings.EqualFold(r, "none") {
		parts = append(parts, "to "+hostOf(r)+", which says which IPFS nodes announce each file")
	}
	var hosts []string
	for _, g := range t.gateways() {
		hosts = append(hosts, hostOf(g))
	}
	switch len(hosts) {
	case 0:
	case 1:
		parts = append(parts, "to the public gateway "+hosts[0]+", which sends the files")
	default:
		parts = append(parts, "to the public gateways "+strings.Join(hosts[:len(hosts)-1], ", ")+" and "+hosts[len(hosts)-1]+", which send the files")
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, ", and ") + "."
}

func (t *tokenRun) gateways() []string {
	if t.opt.Gateways == nil {
		return gateway.Default
	}
	return t.opt.Gateways
}

func (t *tokenRun) routerURL() string {
	if t.opt.Router != "" {
		return t.opt.Router
	}
	return routing.Default
}

func (t *tokenRun) koiosURL() string {
	if t.opt.KoiosURL != "" {
		return t.opt.KoiosURL
	}
	return koios.DefaultBaseURL
}

// hostOf is the host of a service address, or the address if it has none.
func hostOf(addr string) string {
	if u, err := url.Parse(addr); err == nil && u.Host != "" {
		return u.Host
	}
	return addr
}

// record writes what the folder backs up. It is written when the user says
// to go ahead, before the first request, so a run stopped at any later point
// leaves a folder that names its wallet or policy. The scan's own fields stay
// as they were until a scan completes.
func (t *tokenRun) record(in wallet.Input) error {
	err := t.m.Update(func(m *manifest.Manifest) error {
		s := &manifest.Source{Kind: manifest.SourceWallet, Address: in.Address}
		if in.Kind == wallet.InputPolicy {
			s = &manifest.Source{Kind: manifest.SourcePolicy, Policy: in.Policy}
		}
		if old := m.Source; old != nil && old.Kind == s.Kind && old.Address == s.Address && old.Policy == s.Policy {
			s.ScannedAt, s.Assets = old.ScannedAt, old.Assets
		}
		m.Source = s
		return nil
	})
	if err != nil {
		t.u.Say("Cannot save the record of this folder: %v", err)
	}
	return err
}

// scan reads the tokens through Koios and keeps the scan in the folder.
func (t *tokenRun) scan(ctx context.Context, in wallet.Input) error {
	u := t.u
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	c := koios.New(t.opt.KoiosToken)
	c.UserAgent = "repinit/" + t.opt.Version
	if t.opt.KoiosURL != "" {
		c.BaseURL = t.opt.KoiosURL
	}
	if t.opt.KoiosBackoff > 0 {
		c.Backoff = t.opt.KoiosBackoff
	}
	so := in.ScanOptions(historyLimit)
	so.Token = t.opt.KoiosToken != ""
	u.Say("Asking Koios for the tokens. This takes a few minutes for a large wallet or policy.")
	t.logger.Info("scan", "kind", inputName(in))
	res, err := t.sess.Scan(ctx, c, so)
	if err != nil {
		return t.scanStopped(ctx, in, err)
	}
	t.logger.Info("scan done", "assets", res.Assets, "requests", res.Requests)
	err = t.m.Update(func(m *manifest.Manifest) error {
		if m.Source != nil {
			m.Source.ScannedAt, m.Source.Assets = t.opt.now().UTC(), res.Assets
		}
		return nil
	})
	if err != nil {
		u.Say("Cannot save the record of this folder: %v", err)
		return err
	}
	return nil
}

// errInterrupted ends the run when the user interrupted a step.
var errInterrupted = errors.New("the run was interrupted")

// errScanFailed ends the run when Koios could not give the tokens. What
// Koios said is in the log only, with the address taken out.
var errScanFailed = errors.New("the tokens could not be read from Koios")

// scrub takes the address that was sent out of remote or error text, so that
// it reaches neither the screen nor the log whatever a server repeats: the
// address as sent, its first 24 characters (a server that cuts it short) and
// the hex of the key hash it holds, in either case.
func scrub(s string, in wallet.Input) string {
	s = netutil.Clean(s, 400)
	if in.Kind != wallet.InputWallet || in.Address == "" {
		return s
	}
	forms := []string{in.Address, in.Address[:min(24, len(in.Address))]}
	if _, data, err := bech32.Decode(in.Address); err == nil && len(data) > 1 {
		forms = append(forms, hex.EncodeToString(data), hex.EncodeToString(data[1:]))
	}
	for _, f := range forms {
		s = regexp.MustCompile(`(?i)`+regexp.QuoteMeta(f)).ReplaceAllString(s, in.Short)
	}
	return s
}

// scanStopped says in plain words why a scan did not finish, and returns the
// error that ends the run: nothing Koios said reaches the caller. The scan
// the folder held before stays as it was.
func (t *tokenRun) scanStopped(ctx context.Context, in wallet.Input, err error) error {
	u := t.u
	t.logger.Error("scan stopped", "err", scrub(err.Error(), in))
	var rl *koios.RateLimitError
	var big *koios.BodyTooLargeError
	var slow *koios.TimeoutError
	var he *koios.HTTPError
	var pe *fs.PathError
	var le *os.LinkError
	switch {
	case errors.Is(err, context.Canceled) || ctx.Err() != nil:
		u.Say("The scan was interrupted and nothing more was sent. Run the program again")
		u.Say("with the same folder to continue.")
		return errInterrupted
	case fsutil.IsDiskFull(err):
		u.Say("%s", stopNote(fsutil.ErrDiskFull, t.opt.now()))
	case errors.As(err, &pe) || errors.As(err, &le):
		u.Say("The scan could not be saved in the backup folder. Check that the folder is")
		u.Say("still there and can be written to, and that nothing else (a virus scanner, a")
		u.Say("backup program) is holding its files, then run the program again with the same")
		u.Say("folder.")
	case errors.As(err, &rl):
		wait := "at least a minute"
		if rl.RetryAfter > time.Minute {
			wait = "at least " + rl.RetryAfter.Round(time.Minute).String()
		}
		u.Say("Koios, the public service that lists the tokens, is limiting requests from")
		u.Say("this computer for now. Wait %s, or until tomorrow if the daily limit was", wait)
		u.Say("reached (the day changes at midnight UTC), then run the program again with")
		u.Say("the same folder.")
	case errors.As(err, &big):
		u.Say("Koios refused a request as too large. Run the program again later with the")
		u.Say("same folder; if it happens again, report it.")
	case errors.As(err, &slow):
		u.Say("Koios took too long to answer. Wait a few minutes, then run the program")
		u.Say("again with the same folder.")
	case koios.IsStop(err):
		u.Say("Koios refused the request. Run the program again later with the same folder.")
	case errors.As(err, &he):
		u.Say("Koios answered with an error (HTTP %d). Wait a few minutes, then run the", he.Status)
		u.Say("program again with the same folder.")
	default:
		u.Say("Koios could not be reached, or its answer could not be used. Check this")
		u.Say("computer's internet connection, then run the program again with the same folder.")
	}
	return errScanFailed
}

// afterScan reads the scan and tells the user what it holds. This is where
// the rest of the wallet flow starts: the node question, the check and the
// backup follow it.
func (t *tokenRun) afterScan(ctx context.Context) error {
	u := t.u
	counts, err := t.sess.ReadScan()
	if err != nil {
		u.Say("Cannot read the scan: %v", err)
		return err
	}
	u.Blank()
	if counts.Assets == 0 {
		src := t.m.Source
		if src != nil && src.Kind == manifest.SourcePolicy {
			u.Say("No tokens were found under this ID. Check that it is a policy ID.")
		} else {
			u.Say("No tokens were found for this wallet.")
		}
		u.Say("Backup folder: %s", t.dir)
		return nil
	}
	sum := t.sess.Summary()
	policies := "policies"
	if sum.Policies == 1 {
		policies = "policy"
	}
	tokens := "tokens"
	if sum.Tokens == 1 {
		tokens = "token"
	}
	u.Say("Found %s %s from %s %s.", thousands(sum.Tokens), tokens, thousands(sum.Policies), policies)
	files := "different files"
	if sum.Files == 1 {
		files = "file"
	}
	u.Say("  Tokens with files on IPFS: %s (%s %s)", thousands(sum.WithIPFS), thousands(sum.Files), files)
	if sum.OnChain > 0 {
		u.Say("  Tokens with a file on the blockchain itself, saved too: %s", thousands(sum.OnChain))
	}
	if sum.Web > 0 {
		u.Say("  Tokens with a file on the web, listed but not saved: %s", thousands(sum.Web))
	}
	if sum.Arweave > 0 {
		u.Say("  Tokens with a file on Arweave, listed but not saved: %s", thousands(sum.Arweave))
	}
	if sum.RegistryOnly > 0 || sum.NoMetadata > 0 {
		u.Say("  Tokens with only a token registry entry: %s; with no metadata at all: %s", thousands(sum.RegistryOnly), thousands(sum.NoMetadata))
	}
	if sum.Guesses > 0 {
		u.Say("  Tokens whose metadata was read through a form no standard defines (the")
		u.Say("  report marks them): %s", thousands(sum.Guesses))
	}
	u.Say("The full list is in %s.", filepath.Join(t.dir, "scan.txt"))
	u.Blank()
	return t.next(ctx)
}

// fileExists reports whether path is a file that exists.
func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

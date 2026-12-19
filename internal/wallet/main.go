// Package wallet lists the tokens a Cardano wallet or policy holds, reads
// their metadata through Koios, checks which files that metadata points at
// can be found on IPFS, and backs those files up as verified CARs and named
// files in a working folder. The steps are a Session; Main is the walletscan
// command over them.
//
// Addresses come from the command line or, one or more per line, from
// standard input. What is typed is never printed back: an entry that is not
// an address is named by its place in the list, and entries that look like
// a recovery phrase or a private key get a fixed answer. A Koios token, if
// any, comes from the environment variable REPINIT_KOIOS_TOKEN and is never
// a flag. REPINIT_KOIOS_URL points the command at another Koios address,
// such as a test server.
package wallet

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"golang.org/x/term"

	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/koios"
	"github.com/crypto2099/repinit/internal/tokenmeta"
)

// Main runs the walletscan command with the given arguments and streams and
// returns its exit status.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return realMain(args, stdin, stdout, stderr)
}

type options struct {
	policy    string
	prefix    string
	limit     int
	addresses []address
	// addressOnly reads a payment address on its own instead of the whole
	// wallet it belongs to.
	addressOnly bool
	history     int
	token       bool
}

type outputs struct {
	stdout io.Writer
	stderr io.Writer
	jsonl  io.Writer
	raw    *shapeWriter
	// summary, if set, is the file the summary is written to at the end.
	summary string
}

func realMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "backup" {
		return backupMain(args[1:], stdout, stderr)
	}
	fs := flag.NewFlagSet("walletscan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		policy  = fs.String("policy", "", "scan the assets of this policy ID (hex) instead of a wallet")
		limit   = fs.Int("limit", 0, "with -policy, read at most this many assets (0 reads all)")
		label   = fs.Int("label", -1, "with -policy, read only assets whose name carries this CIP-67 label, such as 222")
		out     = fs.String("out", "", "write one JSON line per asset, with its references, to this file")
		raw     = fs.String("raw", "", "write the first raw Koios answer of each metadata shape seen to this file")
		sumPath = fs.String("summary", "", "also write the summary to this file")
		history = fs.Int("history", 50, "read the mint history of at most this many assets whose metadata may be in an earlier mint (0 reads none)")
		check   = fs.Bool("check", false, "only check the addresses and say what a scan would send; send nothing")
		only    = fs.Bool("address-only", false, "read only the tokens at each addr1... address given, not the whole wallet it belongs to")
	)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: walletscan [flags] [stake1... | addr1...]...")
		fmt.Fprintln(stderr, "       walletscan [flags] -policy <policy ID>")
		fmt.Fprintln(stderr, "With no address on the command line, addresses are read from standard input.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	o := options{limit: *limit, history: *history, addressOnly: *only}
	if *policy == "" && (*limit != 0 || *label != -1) {
		fmt.Fprintln(stderr, "-limit and -label work only with -policy.")
		return 2
	}
	if *label >= 0 {
		if *label > 65535 {
			fmt.Fprintln(stderr, "-label takes a number from 0 to 65535.")
			return 2
		}
		o.prefix = hex.EncodeToString(tokenmeta.LabelPrefix(*label))
	}
	if p := strings.ToLower(strings.TrimSpace(*policy)); p != "" {
		if b, err := hex.DecodeString(p); err != nil || len(b) != 28 {
			fmt.Fprintln(stderr, "-policy takes a policy ID: 56 hex digits.")
			return 2
		}
		if fs.NArg() > 0 {
			fmt.Fprintln(stderr, "Give either -policy or addresses, not both.")
			return 2
		}
		if *check {
			fmt.Fprintln(stderr, "-check works only with addresses.")
			return 2
		}
		o.policy = p
	} else {
		words := fs.Args()
		if len(words) == 0 {
			var err error
			if words, err = readAddresses(stdin, stderr); err != nil {
				fmt.Fprintln(stderr, "Could not read the addresses:", err)
				return 1
			}
		}
		if msg, ok := checkSecrets(words); ok {
			fmt.Fprintln(stderr, msg)
			return 2
		}
		seen := map[string]bool{}
		for i, w := range words {
			if publicKey(w) {
				fmt.Fprintf(stderr, "The %s entry looks like a public key. A public key cannot spend anything, but it is not an address either. Nothing was sent; give a stake1... or addr1... address.\n", ordinal(i+1))
				return 2
			}
			a, err := parseAddress(w)
			if err != nil {
				fmt.Fprintf(stderr, "The %s entry %s. Nothing was sent.\n", ordinal(i+1), err)
				return 2
			}
			if !seen[a.text] {
				seen[a.text] = true
				o.addresses = append(o.addresses, a)
			}
		}
		if len(o.addresses) == 0 {
			fmt.Fprintln(stderr, "No address given.")
			return 2
		}
	}

	token := strings.TrimSpace(os.Getenv("REPINIT_KOIOS_TOKEN"))
	o.token = token != ""
	c := koios.New(token)
	if u := strings.TrimSpace(os.Getenv("REPINIT_KOIOS_URL")); u != "" {
		c.BaseURL = u
	}
	if *check {
		plan(stdout, o, hostName(c.BaseURL), "would be")
		fmt.Fprintln(stdout, "The addresses were only checked; nothing was sent.")
		return 0
	}

	outs := outputs{stdout: stdout, stderr: stderr}
	var files []*os.File
	open := func(path string) (io.Writer, error) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
		return f, nil
	}
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	var err error
	if *out != "" {
		if outs.jsonl, err = open(*out); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	if *raw != "" {
		w, err := open(*raw)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		outs.raw = &shapeWriter{w: w, seen: map[string]bool{}}
	}
	outs.summary = *sumPath

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var stakes, payments []string
	if o.policy == "" {
		stakes, payments = plan(stdout, o, hostName(c.BaseURL), "are")
	}
	if _, err := scan(ctx, c, o, outs, stakes, payments); err != nil {
		fmt.Fprintln(stdout)
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(stdout, "The scan was interrupted; nothing more was sent.")
		} else {
			fmt.Fprintln(stdout, "The scan stopped:", err)
		}
		return 1
	}
	for _, f := range files {
		if err := f.Close(); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	files = nil
	return 0
}

// readAddresses reads addresses from r, separated by spaces, commas or new
// lines. From a terminal it asks for them and stops at an empty line.
func readAddresses(r io.Reader, prompt io.Writer) ([]string, error) {
	interactive := false
	if f, ok := r.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		interactive = true
		fmt.Fprintln(prompt, "Paste one or more addresses (stake1... or addr1...), then press Enter on an empty line:")
	}
	var words []string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" && interactive {
			break
		}
		words = append(words, strings.FieldsFunc(line, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t' || r == ';'
		})...)
	}
	return words, sc.Err()
}

// scan reads the assets of o (the stake and payment addresses to send come
// from route) and writes their records and summary to outs. It returns the
// statistics it gathered, also after a stop.
func scan(ctx context.Context, c *koios.Client, o options, outs outputs, stakes, payments []string) (*stats, error) {
	w := outs.stdout
	st := newStats()
	c.Note = func(s string) {
		st.clientNotes = append(st.clientNotes, s)
		fmt.Fprintln(w, "Koios:", clean(s, 400))
	}
	host := hostName(c.BaseURL)

	var hs []koios.Holding
	if o.policy != "" {
		fmt.Fprintf(w, "Asking %s for the assets of policy %s.\n", host, o.policy)
		var err error
		if hs, err = c.PolicyAssets(ctx, o.policy, o.prefix, o.limit); err != nil {
			return st, err
		}
	} else {
		if len(stakes) > 0 {
			got, err := c.AccountAssets(ctx, stakes)
			if err != nil {
				return st, err
			}
			hs = append(hs, got...)
		}
		if len(payments) > 0 {
			got, err := c.AddressAssets(ctx, payments)
			if err != nil {
				return st, err
			}
			hs = append(hs, got...)
		}
	}
	hs = collect(hs)
	fmt.Fprintf(w, "Found %d assets. Reading their metadata.\n", len(hs))

	ids := make([]koios.AssetID, len(hs))
	for i, h := range hs {
		ids[i] = koios.AssetID{PolicyID: h.PolicyID, AssetName: h.AssetName}
	}
	infos, err := c.AssetInfo(ctx, ids, func(done, total int) {
		if done == total || done/200 != (done-1)/200 {
			fmt.Fprintf(outs.stderr, "  metadata read for %d of %d assets\n", done, total)
		}
	})
	if err != nil {
		return st, err
	}
	byKey := make(map[string]*koios.AssetInfo, len(infos))
	// minted lists, by policy and transaction, the names of the assets Koios
	// says were last minted with metadata in that transaction.
	minted := map[string][][]byte{}
	for i := range infos {
		in := &infos[i]
		byKey[assetKey(in.PolicyID, in.AssetName)] = in
		if in.MintingTxHash != "" {
			if n, err := hex.DecodeString(in.AssetName); err == nil {
				k := in.PolicyID + "|" + in.MintingTxHash
				minted[k] = append(minted[k], n)
			}
		}
	}

	fmt.Fprintln(w)
	budget := o.history
	for _, h := range hs {
		info := byKey[assetKey(h.PolicyID, h.AssetName)]
		var others [][]byte
		if info != nil {
			others = minted[h.PolicyID+"|"+info.MintingTxHash]
		}
		a := analyze(h, info, others)
		if needsHistory(a) {
			if budget > 0 {
				budget--
				st.historyTried++
				ok, err := fromHistory(ctx, c, a, func(tx string) [][]byte { return minted[h.PolicyID+"|"+tx] })
				switch {
				case err != nil && (koios.IsStop(err) || errors.Is(err, context.Canceled)):
					budget = 0
					st.clientNotes = append(st.clientNotes, "mint histories not read further: "+err.Error())
					fmt.Fprintln(w, "Koios:", clean(err.Error(), 400))
				case err != nil:
					a.rec.Notes = append(a.rec.Notes, "the mint history could not be read: "+err.Error())
				case ok:
					st.historyFound++
				}
			} else {
				st.historySkips++
				a.rec.Notes = append(a.rec.Notes, "minted more than once; the mint history was not read")
			}
		}
		printAsset(w, a)
		if outs.jsonl != nil {
			b, err := json.Marshal(a.rec)
			if err != nil {
				return st, err
			}
			if _, err := outs.jsonl.Write(append(escapeControls(b), '\n')); err != nil {
				return st, err
			}
		}
		outs.raw.add(a)
		st.add(a)
	}
	if outs.raw != nil && outs.raw.err != nil {
		return st, outs.raw.err
	}
	st.requests, st.largestBody = c.Requests(), c.LargestBody()
	fmt.Fprintln(w)
	st.write(w)
	if outs.summary != "" {
		if err := writeFile(outs.summary, st.write); err != nil {
			return st, err
		}
	}
	return st, ctx.Err()
}

// hostName names the Koios service at base for the user.
func hostName(base string) string {
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		return "Koios (" + u.Host + ")"
	}
	return "Koios"
}

// plan says what the scan sends and where, and sorts the addresses into
// stake addresses and payment addresses to send.
//
// A payment address with a stake part (CIP-19 §Shelley Addresses, header
// types 0 to 3) is one address of a wallet, and a wallet may hold tokens at
// many addresses, so the wallet's stake address is sent in its place and
// every address that shares the stake part is read. CIP-19 §Delegation part
// allows the two parts of an address to belong to different owners (a
// "mangled" address); for such an address the scan covers the stake part's
// owner, and -address-only reads the one address instead. An address with
// no stake part (types 4 to 7) is always read on its own.
func plan(w io.Writer, o options, host, verb string) (stakes, payments []string) {
	fmt.Fprintln(w, "This scan reads public information only. It never needs a recovery phrase or any key, signs nothing and moves nothing.")
	if o.token {
		// Koios's API description, Authentication: a token is "linked to
		// the owner's wallet account".
		fmt.Fprintln(w, "A Koios token is in use. Koios links each token to its owner's wallet account, so Koios can tie these addresses to that account. Running without the token avoids that.")
	}
	fmt.Fprintf(w, "These addresses %s sent to %s, a public service, which will see them together with this computer's IP address:\n", verb, host)
	stakes, payments, sent, notes := route(o)
	for _, s := range sent {
		fmt.Fprintf(w, "  %s\n", s)
	}
	for _, n := range notes {
		fmt.Fprintln(w, n)
	}
	return stakes, payments
}

// route sorts the addresses into stake addresses and payment addresses to
// send, and says in sent which addresses go out, in order, and in notes what
// the user should be told about the choice. The command and the wizard both
// use it, so both send the same addresses.
func route(o options) (stakes, payments, sent, notes []string) {
	given := map[string]bool{}
	for _, a := range o.addresses {
		given[a.text] = true
	}
	for _, a := range o.addresses {
		send := a.text
		switch {
		case a.stake:
			stakes = append(stakes, a.text)
		case given[a.stakeOf]:
			// The stake address lists this address's tokens too; asking
			// twice would count them twice.
			notes = append(notes, fmt.Sprintf("%s is covered by its stake address, so it is not sent.", short(a.text)))
			continue
		case a.stakeOf != "" && !o.addressOnly:
			notes = append(notes, fmt.Sprintf("Note: %s is one address of a wallet. The whole wallet is read, through its stake address %s, which is sent in its place.", short(a.text), a.stakeOf))
			// Another address of the same wallet names the same stake
			// address, which is then already given and sent once.
			given[a.stakeOf] = true
			send = a.stakeOf
			stakes = append(stakes, send)
		default:
			payments = append(payments, a.text)
			if a.stakeOf != "" {
				notes = append(notes, fmt.Sprintf("Note: %s is one address of a wallet, and only the tokens at that one address are read (-address-only). The wallet's stake address, %s, covers all of its addresses.", short(a.text), a.stakeOf))
			} else {
				notes = append(notes, fmt.Sprintf("Note: %s has no stake part, so it does not name a wallet; only the tokens at that one address are read.", short(a.text)))
			}
		}
		sent = append(sent, send)
	}
	return stakes, payments, sent, notes
}

// writeFile writes a file beside path and renames it into place, so an
// earlier file at path is replaced only by a complete one.
func writeFile(path string, write func(io.Writer)) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	w := bufio.NewWriter(f)
	write(w)
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return fsutil.Rename(tmp, path)
}

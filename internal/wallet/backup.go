package wallet

// The backup subcommand reads the records a scan wrote and backs up the
// files they name: it checks every IPFS reference (who announces it, and
// its root block, which gives its kind and size), backs up the CIDs found
// as verified CARs with the backup stage the wizard uses, and writes each
// asset's files under names made from its fingerprint.
//
// It sends no address anywhere: the records hold CIDs, and only CIDs go to
// the routing service and the gateways. References outside image,
// files[N].src and logo are checked and listed for the user to decide, and
// backed up only when -other names them.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/backup"
	"github.com/crypto2099/repinit/internal/diskfree"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/kubo"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/routing"
)

// Files the subcommand keeps in its working folder, beside the backup
// stage's manifest.json, cars/ and tmp/.
const (
	scanCopyName  = "scan.jsonl"
	checkName     = "check.jsonl"
	blocksDirName = "blocks"
	mediaDirName  = "media"
	indexName     = "index.csv"
	othersName    = "others.csv"
	reportName    = "report.txt"
	lockName      = "repinit.lock"
)

// Roles a reference has in an asset's metadata. Only the first three are
// backed up without being asked for (decision 10 of wallet-scan.md).
const (
	roleImage = "image"
	roleFile  = "file"
	roleLogo  = "logo"
	roleOther = "other"
)

// testPace, set by tests, replaces the pace of every client.
var testPace *time.Duration

type bkOptions struct {
	in, dir      string
	gateways     []string
	router       string
	kubo         string
	maxSize      int64
	other        string
	concurrency  int
	checkWorkers int
	recheck      bool
	checkOnly    bool
	web          bool
	idleFound    time.Duration
	idleNobody   time.Duration
}

// bref is one reference of one asset.
type bref struct {
	asset    int
	field    string
	role     string
	n        int // the files index, for roleFile
	item     int // the place in a list of separate references, or -1
	class    string
	key      string // the target, for an IPFS reference with a usable path
	written  string // the reference's CID and path as written
	declared string
	extra    bool
	// chosen says -other named this reference, which is outside image,
	// files and logo, to be backed up.
	chosen   bool
	value    string
	dataType string
	pathErr  string
}

// btarget is one distinct thing to check: a CID, or a path below a folder
// CID. A CIDv0 and the CIDv1 with the same codec and hash are one target.
type btarget struct {
	Key      string
	Root     cid.Cid
	Segments []string
	// asked says some reference to it is to be backed up; a target that
	// only references outside image, files and logo name is listed.
	asked bool
	other bool
}

type bplan struct {
	records []record
	refs    []bref
	targets []*btarget
	byKey   map[string]*btarget
}

var (
	filesField   = regexp.MustCompile(`^files\[(\d+)\]\.src$`)
	galleryField = regexp.MustCompile(`^asset\.gallery\[(\d+)\]\.ipfs$`)
)

// roleOf says what part a reference plays, from its field. The early
// shared-asset form's asset.ipfs stands where image does and its gallery
// entries where files do; a files entry written as a map instead of a list
// counts as files[0]. A reference in a CIP-68 datum's fields after the
// version is never metadata, whatever its field is called.
func roleOf(field string, extra bool) (string, int) {
	if extra {
		return roleOther, 0
	}
	switch field {
	case "image", "asset.ipfs":
		return roleImage, 0
	case "logo":
		return roleLogo, 0
	case "files.src":
		return roleFile, 0
	}
	for _, re := range []*regexp.Regexp{filesField, galleryField} {
		if m := re.FindStringSubmatch(field); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n < 10000 {
				return roleFile, n
			}
		}
	}
	return roleOther, 0
}

// canonical is the CIDv1 form of c, which a CIDv0 and its CIDv1 share.
func canonical(c cid.Cid) string { return cid.NewCidV1(c.Type(), c.Hash()).String() }

// splitPath turns a reference's path into folder entry names, each
// percent-decoded once, as the path gateway spec does with a request path.
func splitPath(p string) ([]string, error) {
	if strings.HasSuffix(p, "…") {
		return nil, errors.New("the path was too long to keep in the scan's record")
	}
	var segs []string
	for _, s := range strings.Split(p, "/") {
		if s == "" {
			continue
		}
		d, err := url.PathUnescape(s)
		if err != nil {
			return nil, errors.New("the path is not percent-encoded correctly")
		}
		if d == "." || d == ".." || strings.ContainsRune(d, 0) {
			return nil, errors.New("the path has a segment no folder can hold")
		}
		segs = append(segs, d)
	}
	if len(segs) > 32 {
		return nil, errors.New("the path is deeper than 32 folders")
	}
	return segs, nil
}

// targetKey is the key of root and path. It is also what others.csv lists
// and what an -other file names.
func targetKey(root cid.Cid, segs []string) string {
	if len(segs) == 0 {
		return canonical(root)
	}
	esc := make([]string, len(segs))
	for i, s := range segs {
		esc[i] = url.PathEscape(s)
	}
	return canonical(root) + "/" + strings.Join(esc, "/")
}

// parseKey reads a CID or CID/path, as others.csv writes it or as the
// metadata wrote it, into a target key.
func parseKey(s string) (string, error) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "ipfs://")
	root, rest, _ := strings.Cut(s, "/")
	c, err := cid.Decode(root)
	if err != nil {
		return "", errors.New("not a CID")
	}
	segs, err := splitPath(rest)
	if err != nil {
		return "", err
	}
	return targetKey(c, segs), nil
}

func buildPlan(records []record, other func(key string) bool) *bplan {
	p := &bplan{records: records, byKey: map[string]*btarget{}}
	for ai, rec := range records {
		for _, rr := range rec.References {
			role, n := roleOf(rr.Field, rr.DatumExtra)
			r := bref{
				asset: ai, field: rr.Field, role: role, n: n, item: -1,
				class: rr.Class, declared: rr.MediaType, extra: rr.DatumExtra,
				value: rr.Value, dataType: rr.DataType,
			}
			if rr.ListItem != nil {
				r.item = *rr.ListItem
			}
			if role == roleOther && rr.Class != "ipfs" {
				// data: and web references outside image, files and logo
				// are chosen by their value as written.
				r.chosen = other(rr.Value)
			}
			if rr.Class == "ipfs" {
				r.written = rr.CID
				if rr.Path != "" {
					r.written += "/" + rr.Path
				}
				c, err := cid.Decode(rr.CID)
				if err != nil {
					r.pathErr = "the CID in the scan's record does not parse"
					p.refs = append(p.refs, r)
					continue
				}
				segs, err := splitPath(rr.Path)
				if err != nil {
					r.pathErr = err.Error()
					p.refs = append(p.refs, r)
					continue
				}
				r.key = targetKey(c, segs)
				t := p.byKey[r.key]
				if t == nil {
					t = &btarget{Key: r.key, Root: c, Segments: segs}
					p.byKey[r.key] = t
					p.targets = append(p.targets, t)
				}
				if role == roleOther {
					t.other = true
					if other(r.key) {
						t.asked, r.chosen = true, true
					}
				} else {
					t.asked = true
				}
			}
			p.refs = append(p.refs, r)
		}
	}
	return p
}

// readRecords reads a scan's JSONL output.
func readRecords(path string) ([]record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []record
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	line := 0
	for sc.Scan() {
		line++
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var r record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return nil, fmt.Errorf("line %d is not a scan record: %w", line, err)
		}
		out = append(out, r)
	}
	return out, sc.Err()
}

// parseSize reads a size such as 100MB, 1.5GB or 2000000. Units are
// decimal, as disk makers and the services' price pages count.
func parseSize(s string) (int64, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	mult := 1.0
	for _, u := range []struct {
		suffix string
		m      float64
	}{{"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}, {"B", 1}} {
		if strings.HasSuffix(s, u.suffix) {
			s, mult = strings.TrimSpace(strings.TrimSuffix(s, u.suffix)), u.m
			break
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 || v*mult > 1e15 {
		return 0, errors.New("not a size")
	}
	return int64(v * mult), nil
}

// otherChoice reads -other: none, all, or a file of references, one per
// line, as others.csv lists them.
func otherChoice(v string) (func(string) bool, error) {
	switch v {
	case "", "none":
		return func(string) bool { return false }, nil
	case "all":
		return func(string) bool { return true }, nil
	}
	f, err := os.Open(v)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	chosen := map[string]bool{}
	sc := bufio.NewScanner(f)
	line := 0
	for sc.Scan() {
		line++
		t := strings.TrimSpace(sc.Text())
		if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "reference,") {
			continue
		}
		t, _, _ = strings.Cut(t, ",")
		key, err := parseKey(strings.Trim(t, `"'`))
		if err != nil {
			// The line is not echoed: the file is the user's, and may hold
			// anything.
			return nil, fmt.Errorf("line %d of the -other file is not a reference: %v", line, err)
		}
		chosen[key] = true
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return func(k string) bool { return chosen[k] }, nil
}

func backupMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("walletscan backup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		in        = fs.String("in", "", "the scan's JSONL output (-out of a scan); kept in the folder as "+scanCopyName+" for later runs")
		dir       = fs.String("dir", "", "the working folder, created if missing")
		gws       = fs.String("gateways", strings.Join(gateway.Default, ","), "trustless gateways, comma-separated, asked in this order")
		router    = fs.String("router", routing.Default, `delegated routing service, or "none"`)
		kuboAddr  = fs.String("kubo", "", "also fetch through this IPFS node's RPC API, such as http://127.0.0.1:5001")
		maxSize   = fs.String("max-size", "100MB", "leave out content larger than this; it is measured and listed")
		other     = fs.String("other", "none", `references outside image, files and logo: "none", "all", or a file of the references to back up, as others.csv lists them`)
		conc      = fs.Int("concurrency", 4, "CIDs backed up at once")
		workers   = fs.Int("check-workers", 8, "references checked at once")
		recheck   = fs.Bool("recheck", false, "check again the references an earlier run did not find")
		checkOnly = fs.Bool("check-only", false, "check and list, but back up nothing")
		web       = fs.Bool("web", false, "save a copy of https:// references, which cannot be verified; each request shows this machine's address to a host the token's minter chose")
	)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: walletscan backup -dir <folder> [-in scan.jsonl] [flags]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	o := bkOptions{
		in: *in, dir: *dir, kubo: *kuboAddr, other: *other,
		concurrency: max(*conc, 1), checkWorkers: max(*workers, 1),
		recheck: *recheck, checkOnly: *checkOnly, web: *web,
		idleFound: 30 * time.Second, idleNobody: 15 * time.Second,
	}
	if *router != "none" && *router != "" {
		o.router = strings.TrimRight(*router, "/")
	}
	for _, g := range strings.Split(*gws, ",") {
		if g = strings.TrimSpace(g); g != "" {
			o.gateways = append(o.gateways, strings.TrimRight(g, "/"))
		}
	}
	if len(o.gateways) == 0 && o.kubo == "" {
		fmt.Fprintln(stderr, "Give at least one gateway or -kubo.")
		return 2
	}
	var err error
	if o.maxSize, err = parseSize(*maxSize); err != nil {
		fmt.Fprintln(stderr, "-max-size takes a size such as 100MB.")
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runBackup(ctx, o, stdout); err != nil {
		fmt.Fprintln(stderr, "Stopped:", err)
		return 1
	}
	return 0
}

func runBackup(ctx context.Context, o bkOptions, out io.Writer) error {
	if err := os.MkdirAll(o.dir, 0o755); err != nil {
		return err
	}
	lock, err := fsutil.TryLock(filepath.Join(o.dir, lockName))
	if err != nil {
		return fmt.Errorf("another run is using %s: %w", o.dir, err)
	}
	defer lock.Unlock()

	scanCopy := filepath.Join(o.dir, scanCopyName)
	if o.in != "" {
		if err := copyFile(o.in, scanCopy); err != nil {
			return fmt.Errorf("could not keep the scan in the folder: %w", err)
		}
	}
	records, err := readRecords(scanCopy)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("the folder holds no scan yet; give -in")
		}
		return err
	}
	choose, err := otherChoice(o.other)
	if err != nil {
		return err
	}
	p := buildPlan(records, choose)
	fmt.Fprintf(out, "%d assets, %d references, %d distinct IPFS targets.\n", len(records), len(p.refs), len(p.targets))

	clients := make([]*gateway.Client, len(o.gateways))
	for i, g := range o.gateways {
		clients[i] = gateway.New(g)
		if testPace != nil {
			clients[i].Pace, clients[i].Backoff = *testPace, *testPace
		}
	}
	var rc *routing.Client
	if o.router != "" {
		rc = routing.New(o.router)
		if testPace != nil {
			rc.Pace = *testPace
		}
	}

	var node *kubo.Client
	if o.kubo != "" {
		if node, err = kubo.New(o.kubo); err != nil {
			return fmt.Errorf("-kubo: %w", err)
		}
	}
	var askers []blockAsker
	for _, g := range clients {
		askers = append(askers, gatewayAsker{g})
	}
	if node != nil {
		askers = append(askers, kuboAsker{node})
	}
	ck := &checker{
		dir: o.dir, gateways: clients, askers: askers, router: rc, workers: o.checkWorkers,
		idleFound: o.idleFound, idleNobody: o.idleNobody, out: out,
	}
	checks, err := ck.run(ctx, p.targets, o.recheck)
	if err != nil {
		return err
	}

	sel := selectTargets(p, checks, o.maxSize)
	printSelection(out, sel, o)
	if err := writeOthers(o.dir, p, checks); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	m, err := manifest.Open(o.dir)
	if err != nil {
		return err
	}
	var bres *backup.Result
	if !o.checkOnly {
		if err := checkSpace(o.dir, sel); err != nil {
			return err
		}
		if err := addPins(m, sel); err != nil {
			return err
		}
		res, err := runStage(ctx, o, m, sel, clients, node, out)
		if err != nil {
			return err
		}
		bres = &res
	}

	nf := &namer{dir: o.dir, m: m, p: p, checks: checks, sel: sel, web: o.web && !o.checkOnly, maxSize: o.maxSize, out: out}
	rows, err := nf.run(ctx)
	if err != nil {
		return err
	}
	if err := writeIndex(o.dir, rows); err != nil {
		return err
	}
	rep := buildReport(p, checks, sel, rows, m, bres, o)
	if err := writeReport(o.dir, rep); err != nil {
		return err
	}
	fmt.Fprintln(out)
	io.WriteString(out, rep)
	return nil
}

// selection is what the check decided for each target.
type selection struct {
	// state per target key: one of the sel* values.
	state map[string]string
	// end is the canonical CID at the target's end, for targets found.
	end map[string]string
	// backup lists the distinct CIDs to back up, in the order first met,
	// with the DAG size the root block declares.
	backup []pinPlan
}

type pinPlan struct {
	CID  string
	Size int64
}

const (
	selBackup   = "back up"
	selNotFound = "not found"
	selLimited  = "not answered"
	selPath     = "path not followed"
	selTooLarge = "over the size limit"
	selListed   = "listed for you to decide"
	selNotFile  = "not a file or folder"
)

func selectTargets(p *bplan, checks map[string]*checkRec, maxSize int64) *selection {
	s := &selection{state: map[string]string{}, end: map[string]string{}}
	seen := map[string]bool{}
	for _, t := range p.targets {
		r := checks[t.Key]
		switch {
		case r == nil || r.Limited:
			s.state[t.Key] = selLimited
			continue
		case r.PathError != "":
			s.state[t.Key] = selPath
			continue
		case !r.Found:
			s.state[t.Key] = selNotFound
			continue
		}
		end, err := cid.Decode(r.End)
		if err != nil {
			s.state[t.Key] = selNotFound
			continue
		}
		s.end[t.Key] = canonical(end)
		switch {
		case !t.asked:
			s.state[t.Key] = selListed
		case r.Kind != "file" && r.Kind != "directory" && r.Kind != "directory, sharded":
			s.state[t.Key] = selNotFile
		case maxSize > 0 && r.DAGBytes > uint64(maxSize):
			s.state[t.Key] = selTooLarge
		default:
			s.state[t.Key] = selBackup
			if !seen[canonical(end)] {
				seen[canonical(end)] = true
				s.backup = append(s.backup, pinPlan{CID: r.End, Size: int64(min(r.DAGBytes, math.MaxInt64))})
			}
		}
	}
	return s
}

func printSelection(out io.Writer, s *selection, o bkOptions) {
	counts := map[string]int{}
	for _, v := range s.state {
		counts[v]++
	}
	var total int64
	for _, b := range s.backup {
		total += b.Size
	}
	fmt.Fprintf(out, "\nTo back up: %d distinct CIDs, %s by their root blocks.\n", len(s.backup), human(total))
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(out, "  targets %s: %d\n", k, counts[k])
	}
	if o.maxSize > 0 {
		fmt.Fprintf(out, "Content over %s is left out and listed in %s and %s.\n", human(o.maxSize), indexName, reportName)
	}
}

func checkSpace(dir string, s *selection) error {
	var need int64
	for _, b := range s.backup {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(manifest.CARPath(b.CID)))); err == nil {
			continue
		}
		need += b.Size
	}
	free, err := diskfree.Free(dir)
	if err != nil {
		return nil
	}
	// The named files take as much again as the CARs.
	if need*2 > int64(free) {
		return fmt.Errorf("the backups and named files need about %s and the disk has %s free", human(need*2), human(int64(free)))
	}
	return nil
}

// addPins puts every CID to back up into the backup stage's manifest, in
// the order the check met them. A wallet's CIDs have no Blockfrost state.
// A CID already there under its other form (CIDv0 or CIDv1) is not added
// again: the selection takes the form the manifest holds.
func addPins(m *manifest.Manifest, s *selection) error {
	return m.Update(func(m *manifest.Manifest) error {
		now := time.Now().UTC()
		have := map[string]*manifest.Pin{}
		for _, p := range m.Pins {
			if c, err := cid.Decode(p.CID); err == nil {
				have[canonical(c)] = p
			}
		}
		for i, b := range s.backup {
			c, err := cid.Decode(b.CID)
			if err != nil {
				return err
			}
			if p := have[canonical(c)]; p != nil {
				p.Size = b.Size
				s.backup[i].CID = p.CID
				continue
			}
			p := &manifest.Pin{CID: b.CID, State: "wallet", Size: b.Size, FirstSeen: now}
			m.Add(p)
			have[canonical(c)] = p
		}
		return nil
	})
}

// runStage backs up this run's selection only: pins an earlier run added
// under other choices (-other, a higher -max-size) are left as they are.
// No CID is accepted past -max-size, whatever its root block declared.
func runStage(ctx context.Context, o bkOptions, m *manifest.Manifest, sel *selection, clients []*gateway.Client, node *kubo.Client, out io.Writer) (backup.Result, error) {
	sources := []backup.Source{localSource{dir: filepath.Join(o.dir, blocksDirName)}}
	for _, g := range clients {
		sources = append(sources, backup.GatewaySource{G: g})
	}
	if node != nil {
		sources = append(sources, backup.KuboSource{K: node})
	}
	chosen := map[string]bool{}
	for _, b := range sel.backup {
		chosen[b.CID] = true
	}
	started := time.Now()
	res, err := backup.Run(ctx, m, backup.Config{
		Sources:       sources,
		Concurrency:   o.concurrency,
		SetAsideAfter: 5,
		Select:        func(p *manifest.Pin) bool { return chosen[p.CID] },
		MaxBytes:      max(o.maxSize, 0),
		OnEvent:       func(e backup.Event) { showBackupEvent(out, e) },
	})
	fmt.Fprintf(out, "Backup: %d already done, %d backed up, %d failed, %d not reached, in %s.\n",
		res.AlreadyDone, res.BackedUp, res.Failed, res.Remaining, time.Since(started).Round(time.Second))
	if res.Stopped != nil {
		fmt.Fprintln(out, "The backup stopped early:", res.Stopped)
	}
	return res, err
}

func showBackupEvent(out io.Writer, e backup.Event) {
	switch e.Kind {
	case backup.EvBackedUp:
		fmt.Fprintf(out, "backup %d/%d saved %s from %s\n", e.Done, e.Total, e.CID, e.Source)
	case backup.EvFailed:
		again := ""
		if e.Again {
			again = " (asked again later in this run)"
		}
		fmt.Fprintf(out, "backup %d/%d NOT SAVED %s: %v%s\n", e.Done, e.Total, e.CID, e.Err, again)
	case backup.EvSetAside:
		fmt.Fprintf(out, "backup: %s set aside after failing several CIDs in a row\n", e.Source)
	case backup.EvRetrying:
		fmt.Fprintf(out, "backup: asking the sources again for %d CIDs\n", e.Total)
	case backup.EvSlowed:
		fmt.Fprintf(out, "backup: %s asked for fewer requests; waiting %s\n", e.Source, e.Wait.Round(time.Second))
	}
}

// human writes a byte count in decimal units.
func human(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.2f GB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.1f kB", float64(n)/1e3)
	}
	return fmt.Sprintf("%d bytes", n)
}

// copyFile copies src over dst through a file beside it.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, in); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return fsutil.Rename(tmp, dst)
}

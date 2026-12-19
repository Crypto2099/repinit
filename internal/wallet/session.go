package wallet

// A Session is one backup of a wallet's files in one working folder, run as
// steps a caller takes one at a time: read or make the scan, check what it
// names, select, back up, name the files and write the report. The command
// takes them in a row; the wizard asks the user something between them.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/backup"
	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/koios"
	"github.com/crypto2099/repinit/internal/kubo"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/routing"
	"github.com/crypto2099/repinit/internal/tokenmeta"
)

// CheckEvent is the outcome of the check of one target.
type CheckEvent struct {
	Done, Total int
	Root, Path  string
	Found       bool
	// Limited says a gateway refused for coming too soon, could not be reached, or had a server error.
	Limited   bool
	PathError string
	Kind      string
	Bytes     uint64
}

// ScanOptions says what to scan. Exactly one of Policy and Addresses is set.
type ScanOptions struct {
	// Policy is a policy ID in hex, in either case.
	Policy      string
	Prefix      string
	Limit       int
	Addresses   []string
	AddressOnly bool
	History     int
	// Token says a Koios token is in use.
	Token bool
}

func (so ScanOptions) options() (options, error) {
	policy := strings.ToLower(strings.TrimSpace(so.Policy))
	switch {
	case policy == "" && len(so.Addresses) == 0:
		return options{}, errors.New("nothing to scan: give a policy ID or addresses")
	case policy != "" && len(so.Addresses) > 0:
		return options{}, errors.New("give either a policy ID or addresses, not both")
	}
	if policy != "" {
		if b, err := hex.DecodeString(policy); err != nil || len(b) != 28 {
			return options{}, errors.New("a policy ID is 56 hex digits")
		}
	}
	o := options{policy: policy, prefix: so.Prefix, limit: so.Limit, addressOnly: so.AddressOnly, history: so.History, token: so.Token}
	seen := map[string]bool{}
	for i, w := range so.Addresses {
		a, err := parseAddress(w)
		if err != nil {
			return o, fmt.Errorf("the %s entry %s", ordinal(i+1), err)
		}
		if !seen[a.text] {
			seen[a.text] = true
			o.addresses = append(o.addresses, a)
		}
	}
	return o, nil
}

// Route sorts the addresses of so into the stake addresses and payment
// addresses a scan sends, and says in sent which addresses go out and in
// notes what to tell the user about the choice. The notes name stake
// addresses in full: show them, do not log them.
func Route(so ScanOptions) (stakes, payments, sent, notes []string, err error) {
	o, err := so.options()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	stakes, payments, sent, notes = route(o)
	return stakes, payments, sent, notes, nil
}

// ScanResult says what a scan found.
type ScanResult struct {
	Assets   int
	Requests int64
}

// Counts is what the scan holds.
type Counts struct {
	Assets, References, Targets int
}

// CheckSummary counts the checked targets by what the check found.
type CheckSummary struct {
	Targets         int
	Found           int
	NotFound        int
	NotAnswered     int
	PathNotFollowed int
	NotChecked      int
	FoundBytes      int64
	// OverLimit counts found targets to back up that are over the size
	// limit.
	OverLimit      int
	OverLimitBytes int64
	// Listed counts the targets only referenced outside image, files and
	// logo.
	Listed int
	// OtherFound and OtherBytes count the listed targets that were found
	// and their size by root blocks; OtherOver and OtherOverBytes those of
	// them over the limit.
	OtherFound     int
	OtherBytes     int64
	OtherOver      int
	OtherOverBytes int64
	// OverDrive counts the found targets to back up that no single file of
	// the drive's format can hold, with their size; OverDrive counts the
	// ones over the limit too only once, as over the limit.
	OverDrive      int
	OverDriveBytes int64
}

// Selection says what the check decided to back up.
type Selection struct {
	Distinct int
	Bytes    int64
	// Counts is the number of targets in each state, by the state's words.
	Counts map[string]int
}

// CheckOptions are the answers the check needs.
type CheckOptions struct {
	// Node is the user's own IPFS node, asked after the gateways and used by
	// the backup, or nil.
	Node *kubo.Client
	// Recheck asks again about the targets an earlier check did not find.
	Recheck bool
}

// Choices are what the user decided about size and about the references
// outside image, files and logo.
type Choices struct {
	// Cap is the largest content, in bytes, saved when an image, file or
	// logo names it; 0 sets no limit.
	Cap int64
	// OtherCap is the same for content only named by other references.
	OtherCap int64
	// MaxFile is the largest content the drive can hold in one file, in
	// bytes; 0 sets no bound. Content over it is left out with that reason,
	// whatever Cap says.
	MaxFile int64
	// Other says whether the reference with this key (a target, or the
	// value of a data: or web reference) is to be saved; nil saves none.
	Other func(key string) bool
}

// BackupOptions are the answers the backup needs.
type BackupOptions struct {
	// IgnoreSpace starts the backup though Space says the disk is too full.
	IgnoreSpace bool
	// Node is the user's own IPFS node, asked after the gateways; nil keeps
	// the node given to Check.
	Node *kubo.Client
}

// Session is one run in one working folder. It holds the folder's lock
// until Close.
type Session struct {
	o      Options
	out    io.Writer
	lock   *fsutil.Lock
	locked bool // the session took the lock and releases it

	records []record
	p       *bplan
	checks  map[string]*checkRec
	sel     *selection
	m       *manifest.Manifest
	bres    *backup.Result
	rows    []indexRow
	clients []*gateway.Client
	rc      *routing.Client
	node    *kubo.Client
	askers  []blockAsker
}

// OpenSession creates the working folder if it is missing and locks it. A
// caller that already holds the folder's lock passes it, and the session
// leaves it held at Close; with a nil lock the session takes one.
func OpenSession(o Options, out io.Writer, held *fsutil.Lock) (*Session, error) {
	if err := os.MkdirAll(o.Dir, 0o755); err != nil {
		return nil, err
	}
	if held != nil {
		return &Session{o: o, out: out, lock: held}, nil
	}
	lock, err := fsutil.TryLock(filepath.Join(o.Dir, lockName))
	if err != nil {
		return nil, fmt.Errorf("another run is using %s: %w", o.Dir, err)
	}
	return &Session{o: o, out: out, lock: lock, locked: true}, nil
}

// Close releases the folder, if the session took its lock.
func (s *Session) Close() {
	if s.locked {
		s.lock.Unlock()
	}
}

// reset forgets what was built on an earlier scan.
func (s *Session) reset() {
	s.records, s.p, s.checks, s.sel, s.rows, s.bres = nil, nil, nil, nil, nil, nil
}

// Scan asks Koios for the assets and their metadata and keeps the records
// as scan.jsonl in the folder, and the asset table and summary as scan.txt.
// Each is written beside its final name and renamed into place when the scan
// is complete, so a stopped scan leaves an earlier file as it was. Nothing
// about the addresses reaches either file except what the records hold. A
// scan that completes replaces the plan the session works on: call ReadScan
// next.
func (s *Session) Scan(ctx context.Context, c *koios.Client, so ScanOptions) (ScanResult, error) {
	o, err := so.options()
	if err != nil {
		return ScanResult{}, err
	}
	var stakes, payments []string
	if o.policy == "" {
		stakes, payments, _, _ = route(o)
	}
	var files []*os.File
	var finals []string
	defer func() {
		for _, f := range files {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	open := func(name string) (*os.File, error) {
		f, err := os.OpenFile(filepath.Join(s.o.Dir, name+".new"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
		finals = append(finals, filepath.Join(s.o.Dir, name))
		return f, nil
	}
	jsonl, err := open(scanCopyName)
	if err != nil {
		return ScanResult{}, err
	}
	txt, err := open(scanTextName)
	if err != nil {
		return ScanResult{}, err
	}
	outs := outputs{stdout: txt, stderr: s.out, jsonl: jsonl}
	// The scan's notes go to scan.txt only while it runs.
	was := c.Note
	defer func() { c.Note = was }()
	st, err := scan(ctx, c, o, outs, stakes, payments)
	if err != nil {
		return ScanResult{}, err
	}
	for i, f := range files {
		if err := f.Close(); err != nil {
			return ScanResult{}, err
		}
		if err := fsutil.Rename(f.Name(), finals[i]); err != nil {
			return ScanResult{}, err
		}
	}
	files = nil
	s.reset()
	return ScanResult{Assets: st.assets, Requests: st.requests}, nil
}

// ReadScan reads scan.jsonl, first copying o.In over it if that is set,
// plans the targets to check and reads the answers earlier checks kept in
// check.jsonl, so Summarize works before Check.
func (s *Session) ReadScan() (Counts, error) {
	scanCopy := filepath.Join(s.o.Dir, scanCopyName)
	if s.o.In != "" {
		if err := copyFile(s.o.In, scanCopy); err != nil {
			return Counts{}, fmt.Errorf("could not keep the scan in the folder: %w", err)
		}
	}
	records, err := readRecords(scanCopy)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Counts{}, errors.New("the folder holds no scan yet; give -in")
		}
		return Counts{}, err
	}
	checks, err := readChecks(filepath.Join(s.o.Dir, checkName))
	if err != nil {
		return Counts{}, err
	}
	s.reset()
	s.records, s.checks = records, checks
	s.p = buildPlan(records, func(string) bool { return false })
	return Counts{Assets: len(records), References: len(s.p.refs), Targets: len(s.p.targets)}, nil
}

// setup makes the clients the check and the backup share.
func (s *Session) setup() {
	if s.clients != nil || s.rc != nil {
		return
	}
	o := s.o
	clients := make([]*gateway.Client, len(o.Gateways))
	for i, g := range o.Gateways {
		clients[i] = gateway.New(g)
		if testPace != nil {
			clients[i].Pace, clients[i].Backoff = *testPace, *testPace
			clients[i].Patience = 2 * time.Second
		} else if o.NoPace {
			clients[i].Pace, clients[i].Backoff = 0, 0
			clients[i].Patience = 2 * time.Second
		}
	}
	var rc *routing.Client
	if o.Router != "" {
		rc = routing.New(o.Router)
		if testPace != nil {
			rc.Pace = *testPace
		} else if o.NoPace {
			rc.Pace = 0
		}
	}
	s.clients, s.rc = clients, rc
}

// Check asks about every target of the scan that has no answer yet, keeping
// the answers in check.jsonl.
func (s *Session) Check(ctx context.Context, co CheckOptions) error {
	if s.p == nil {
		return errors.New("the scan has not been read")
	}
	s.setup()
	var askers []blockAsker
	for _, g := range s.clients {
		askers = append(askers, gatewayAsker{g})
	}
	if co.Node != nil {
		askers = append(askers, kuboAsker{co.Node})
	}
	s.node, s.askers = co.Node, askers
	ck := &checker{
		dir: s.o.Dir, gateways: s.clients, askers: s.askers, router: s.rc, workers: s.o.CheckWorkers,
		idleFound: s.o.IdleFound, idleNobody: s.o.IdleNobody, out: s.out, onCheck: s.o.OnCheck,
	}
	checks, err := ck.run(ctx, s.p.targets, co.Recheck)
	if err != nil {
		return err
	}
	s.checks = checks
	return nil
}

// Summarize counts what the check found, before anything is selected. It
// counts the targets as Choices with no limit and no other reference chosen
// would; a size over limit is counted against the limit passed.
func (s *Session) Summarize(limit int64) CheckSummary { return s.SummarizeFor(limit, 0) }

// SummarizeFor is Summarize for a drive whose files cannot be larger than
// maxFile bytes, 0 for no bound.
func (s *Session) SummarizeFor(limit, maxFile int64) CheckSummary {
	var c CheckSummary
	if s.p == nil {
		return c
	}
	sel := selectTargetsHave(s.p, s.checks, limit, limit, maxFile, s.saved())
	s.leaveOutBigger(sel, limit, limit, maxFile)
	c.Targets = len(s.p.targets)
	for _, t := range s.p.targets {
		r := s.checks[t.Key]
		switch {
		case r == nil:
			c.NotChecked++
		case r.Limited:
			c.NotAnswered++
		case r.PathError != "":
			c.PathNotFollowed++
		case !r.Found:
			c.NotFound++
		default:
			c.Found++
			c.FoundBytes = addSat(c.FoundBytes, satSize(r.DAGBytes))
		}
		switch sel.state[t.Key] {
		case selTooLarge:
			c.OverLimit++
			size := r.DAGBytes
			if sel.bigger[t.Key] && limit > 0 && size <= uint64(limit) {
				size = uint64(limit) + 1
			}
			c.OverLimitBytes = addSat(c.OverLimitBytes, satSize(size))
		case selTooBig:
			c.OverDrive++
			c.OverDriveBytes = addSat(c.OverDriveBytes, satSize(r.DAGBytes))
		case selListed:
			c.Listed++
			c.OtherFound++
			c.OtherBytes = addSat(c.OtherBytes, satSize(r.DAGBytes))
			if limit > 0 && r.DAGBytes > uint64(limit) {
				c.OtherOver++
				c.OtherOverBytes = addSat(c.OtherOverBytes, satSize(r.DAGBytes))
			}
		}
	}
	return c
}

// saved is the set of CIDs (canonical) whose verified backup is on disk.
func (s *Session) saved() map[string]bool {
	have := map[string]bool{}
	m, err := s.manifest()
	if err != nil {
		return have
	}
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if p.Backup != nil && p.Backup.Status == manifest.BackupOK {
				if c, err := cid.Decode(p.CID); err == nil {
					have[canonical(c)] = true
				}
			}
		}
	})
	return have
}

// leaveOutBigger leaves out the content an earlier run stopped on because it
// was larger than its first block said: asking for it again under the same
// limit would download the same bytes and stop at the same place. It is
// taken again when the limit is lifted.
func (s *Session) leaveOutBigger(sel *selection, capBase, capOther, maxFile int64) {
	m, err := s.manifest()
	if err != nil {
		return
	}
	bigger := map[string]bool{}
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if p.Backup == nil || p.Backup.Status == manifest.BackupOK {
				continue
			}
			for _, a := range p.Backup.Attempts {
				if strings.Contains(a.Error, carfile.ErrSpoolFull.Error()) {
					if c, err := cid.Decode(p.CID); err == nil {
						bigger[canonical(c)] = true
					}
				}
			}
		}
	})
	if len(bigger) == 0 {
		return
	}
	sel.bigger = map[string]bool{}
	for _, t := range s.p.targets {
		if sel.state[t.Key] != selBackup || !bigger[sel.end[t.Key]] {
			continue
		}
		switch {
		case limit(t, capBase, capOther) > 0:
			sel.state[t.Key] = selTooLarge
		case maxFile > 0:
			sel.state[t.Key] = selTooBig
		default:
			continue
		}
		sel.bigger[t.Key] = true
	}
	keep := map[string]bool{}
	for _, t := range s.p.targets {
		if sel.state[t.Key] == selBackup {
			keep[sel.end[t.Key]] = true
		}
	}
	kept := sel.backup[:0]
	for _, b := range sel.backup {
		if c, err := cid.Decode(b.CID); err == nil && keep[canonical(c)] {
			kept = append(kept, b)
		} else {
			delete(sel.limitOf, canonical(c))
		}
	}
	sel.backup = kept
}

// Select decides what to back up from the check and the user's choices,
// prints it and lists the references outside image, files and logo in
// others.csv.
func (s *Session) Select(ctx context.Context, ch Choices) (Selection, error) {
	if s.p == nil || s.checks == nil {
		return Selection{}, errors.New("the check has not run")
	}
	other := ch.Other
	if other == nil {
		other = func(string) bool { return false }
	}
	// Content an earlier run saved and verified stays chosen whatever this
	// run's answers are: it is on disk, so the report counts it.
	have := s.saved()
	{
		asked := other
		other = func(k string) bool {
			if asked(k) {
				return true
			}
			if c := s.checks[k]; c != nil && c.Found {
				if e, err := cid.Decode(c.End); err == nil {
					return have[canonical(e)]
				}
			}
			return false
		}
	}
	s.p = buildPlan(s.records, other)
	s.rows, s.bres = nil, nil
	s.sel = selectTargetsHave(s.p, s.checks, ch.Cap, ch.OtherCap, ch.MaxFile, have)
	s.leaveOutBigger(s.sel, ch.Cap, ch.OtherCap, ch.MaxFile)
	printSelection(s.out, s.sel)
	if err := writeOthers(s.o.Dir, s.p, s.checks); err != nil {
		return Selection{}, err
	}
	if ctx.Err() != nil {
		return Selection{}, ctx.Err()
	}
	out := Selection{Distinct: len(s.sel.backup), Counts: map[string]int{}}
	for _, b := range s.sel.backup {
		out.Bytes = addSat(out.Bytes, b.Size)
	}
	for _, v := range s.sel.state {
		out.Counts[v]++
	}
	return out, nil
}

func (s *Session) manifest() (*manifest.Manifest, error) {
	if s.m == nil && s.o.Manifest != nil {
		s.m = s.o.Manifest
	}
	if s.m == nil {
		m, err := manifest.Open(s.o.Dir)
		if err != nil {
			return nil, err
		}
		s.m = m
	}
	return s.m, nil
}

// Space says how much disk the selected backup and its named files still
// need and how much is free, so the caller can ask before starting. A free
// figure that cannot be read is an error.
func (s *Session) Space() (need, free int64, err error) {
	if s.sel == nil {
		return 0, 0, errors.New("nothing has been selected")
	}
	return spaceNeeded(s.o.Dir, s.sel, s.o.FreeSpace)
}

// Backup saves a verified CAR of every selected CID, unless the session is
// only to check. Without IgnoreSpace it refuses when Space says the disk is
// too full. The result says how the backup ended, a stop included, which is
// not an error.
func (s *Session) Backup(ctx context.Context, bo BackupOptions) (backup.Result, error) {
	if s.sel == nil {
		return backup.Result{}, errors.New("nothing has been selected")
	}
	m, err := s.manifest()
	if err != nil {
		return backup.Result{}, err
	}
	if s.o.CheckOnly {
		return backup.Result{}, nil
	}
	if !bo.IgnoreSpace {
		// A free figure that cannot be read does not stop the backup.
		if need, free, err := s.Space(); err == nil && need > free {
			return backup.Result{}, fmt.Errorf("the backups and named files need about %s and the disk has %s free", human(need), human(free))
		}
	}
	s.setup()
	if bo.Node != nil {
		s.node = bo.Node
	}
	if err := addPins(m, s.sel); err != nil {
		return backup.Result{}, err
	}
	res, err := runStage(ctx, s.o, m, s.sel, s.clients, s.node, s.out)
	if err != nil {
		return res, err
	}
	s.bres = &res
	return res, nil
}

// NameFiles writes the files under media/ named by fingerprint, and the
// index.
func (s *Session) NameFiles(ctx context.Context) error {
	if s.sel == nil {
		return errors.New("nothing has been selected")
	}
	m, err := s.manifest()
	if err != nil {
		return err
	}
	nf := &namer{dir: s.o.Dir, m: m, p: s.p, checks: s.checks, sel: s.sel, web: s.o.Web && !s.o.CheckOnly, out: s.out}
	rows, err := nf.run(ctx)
	if err != nil {
		return err
	}
	if err := writeIndex(s.o.Dir, rows); err != nil {
		return err
	}
	s.rows = rows
	return nil
}

// Report writes report.txt and returns its text, with the next steps in the
// words of adv; empty fields of adv take the command's words.
func (s *Session) Report(adv Advice) (string, error) {
	if s.sel == nil {
		return "", errors.New("the files have not been named")
	}
	m, err := s.manifest()
	if err != nil {
		return "", err
	}
	rep := buildReport(s.p, s.checks, s.sel, s.rows, m, s.bres, s.o.Dir, adv)
	if err := writeReport(s.o.Dir, rep); err != nil {
		return "", err
	}
	return rep, nil
}

// TokenSummary counts what the scan found, in the terms the wizard tells the
// user. Each count is of tokens, except Files.
type TokenSummary struct {
	Tokens   int
	Policies int
	// WithIPFS are the tokens that point at least one file on IPFS, and
	// Files the distinct IPFS files they point at (a CIDv0 and the CIDv1
	// with the same hash count once, and a path into a folder counts as the
	// folder).
	WithIPFS int
	Files    int
	// OnChain, Web and Arweave are the tokens that keep at least one file
	// inline (data:), on the web or on Arweave, whatever else they point at.
	OnChain int
	Web     int
	Arweave int
	// RegistryOnly are the tokens with only a token registry entry, and
	// NoMetadata those with no metadata at all.
	RegistryOnly int
	NoMetadata   int
	// Guesses are the tokens whose metadata was found through a form no
	// standard defines.
	Guesses int
}

// Summary counts the tokens of the scan ReadScan read.
func (s *Session) Summary() TokenSummary {
	var t TokenSummary
	policies := map[string]bool{}
	files := map[string]bool{}
	for _, r := range s.records {
		t.Tokens++
		policies[r.PolicyID] = true
		var data, web, arweave bool
		for _, ref := range r.References {
			switch tokenmeta.Class(ref.Class) {
			case tokenmeta.ClassData:
				data = true
			case tokenmeta.ClassWeb:
				web = true
			case tokenmeta.ClassArweave:
				arweave = true
			case tokenmeta.ClassIPFS:
				if c, err := cid.Decode(ref.CID); err == nil {
					files[fmt.Sprint(c.Type())+"/"+string(c.Hash())] = true
				}
			}
		}
		for _, b := range []struct {
			on bool
			n  *int
		}{{data, &t.OnChain}, {web, &t.Web}, {arweave, &t.Arweave}, {r.Outcome == outcomeIPFS, &t.WithIPFS}, {r.Guess != "", &t.Guesses}} {
			if b.on {
				*b.n++
			}
		}
		switch {
		case r.Source == sourceRegistry:
			t.RegistryOnly++
		case r.Outcome == outcomeNoMetadata:
			t.NoMetadata++
		}
	}
	t.Policies, t.Files = len(policies), len(files)
	return t
}

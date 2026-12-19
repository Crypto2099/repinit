package wallet

// A Session is one backup of a wallet's files in one working folder, run as
// steps a caller takes one at a time: read or make the scan, check what it
// names, select, back up, name the files and write the report. The command
// takes them in a row; the wizard asks the user something between them.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/crypto2099/repinit/internal/backup"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/gateway"
	"github.com/crypto2099/repinit/internal/koios"
	"github.com/crypto2099/repinit/internal/kubo"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/routing"
)

// CheckEvent is the outcome of the check of one target.
type CheckEvent struct {
	Done, Total int
	Root, Path  string
	Found       bool
	// Limited says the gateways refused for coming too soon.
	Limited   bool
	PathError string
	Kind      string
	Bytes     uint64
}

// ScanOptions says what to scan. Exactly one of Policy and Addresses is set.
type ScanOptions struct {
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
	o := options{policy: so.Policy, prefix: so.Prefix, limit: so.Limit, addressOnly: so.AddressOnly, history: so.History, token: so.Token}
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
// notes what to tell the user about the choice.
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
}

// Selection says what the check decided to back up.
type Selection struct {
	Distinct int
	Bytes    int64
	// Counts is the number of targets in each state, by the state's words.
	Counts map[string]int
}

// Session is one run in one working folder. It holds the folder's lock
// until Close.
type Session struct {
	o    Options
	out  io.Writer
	lock *fsutil.Lock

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

// OpenSession creates the working folder if it is missing and locks it.
func OpenSession(o Options, out io.Writer) (*Session, error) {
	if err := os.MkdirAll(o.Dir, 0o755); err != nil {
		return nil, err
	}
	lock, err := fsutil.TryLock(filepath.Join(o.Dir, lockName))
	if err != nil {
		return nil, fmt.Errorf("another run is using %s: %w", o.Dir, err)
	}
	return &Session{o: o, out: out, lock: lock}, nil
}

// Close releases the folder.
func (s *Session) Close() { s.lock.Unlock() }

// Scan asks Koios for the assets and their metadata and keeps the records
// as scan.jsonl in the folder, and the asset table and summary as scan.txt.
// Each is written beside its final name and renamed into place when the scan
// is complete, so a stopped scan leaves an earlier file as it was. Nothing
// about the addresses reaches either file except what the records hold.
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
	return ScanResult{Assets: st.assets, Requests: st.requests}, nil
}

// ReadScan reads scan.jsonl, first copying o.In over it if that is set, and
// plans the targets to check.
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
	choose, err := otherChoice(s.o.Other)
	if err != nil {
		return Counts{}, err
	}
	s.p = buildPlan(records, choose)
	fmt.Fprintf(s.out, "%d assets, %d references, %d distinct IPFS targets.\n", len(records), len(s.p.refs), len(s.p.targets))
	return Counts{Assets: len(records), References: len(s.p.refs), Targets: len(s.p.targets)}, nil
}

// setup makes the clients the check and the backup share.
func (s *Session) setup() error {
	if s.clients != nil || s.askers != nil {
		return nil
	}
	o := s.o
	s.clients = make([]*gateway.Client, len(o.Gateways))
	for i, g := range o.Gateways {
		s.clients[i] = gateway.New(g)
		if testPace != nil {
			s.clients[i].Pace, s.clients[i].Backoff = *testPace, *testPace
		}
	}
	if o.Router != "" {
		s.rc = routing.New(o.Router)
		if testPace != nil {
			s.rc.Pace = *testPace
		}
	}
	if o.Kubo != "" {
		node, err := kubo.New(o.Kubo)
		if err != nil {
			return fmt.Errorf("-kubo: %w", err)
		}
		s.node = node
	}
	for _, g := range s.clients {
		s.askers = append(s.askers, gatewayAsker{g})
	}
	if s.node != nil {
		s.askers = append(s.askers, kuboAsker{s.node})
	}
	return nil
}

// Check asks about every target of the scan that has no answer yet, keeping
// the answers in check.jsonl.
func (s *Session) Check(ctx context.Context) error {
	if s.p == nil {
		return errors.New("the scan has not been read")
	}
	if err := s.setup(); err != nil {
		return err
	}
	ck := &checker{
		dir: s.o.Dir, gateways: s.clients, askers: s.askers, router: s.rc, workers: s.o.CheckWorkers,
		idleFound: s.o.IdleFound, idleNobody: s.o.IdleNobody, out: s.out, onCheck: s.o.OnCheck,
	}
	checks, err := ck.run(ctx, s.p.targets, s.o.Recheck)
	if err != nil {
		return err
	}
	s.checks = checks
	return nil
}

// Summarize counts what the check found, before anything is selected.
func (s *Session) Summarize() CheckSummary {
	var c CheckSummary
	if s.p == nil {
		return c
	}
	sel := selectTargets(s.p, s.checks, s.o.MaxSize)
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
			c.FoundBytes += int64(r.DAGBytes)
		}
		switch sel.state[t.Key] {
		case selTooLarge:
			c.OverLimit++
			c.OverLimitBytes += int64(r.DAGBytes)
		case selListed:
			c.Listed++
		}
	}
	return c
}

// Select decides what to back up from the check, prints it and lists the
// references outside image, files and logo in others.csv.
func (s *Session) Select(ctx context.Context) (Selection, error) {
	if s.p == nil || s.checks == nil {
		return Selection{}, errors.New("the check has not run")
	}
	s.sel = selectTargets(s.p, s.checks, s.o.MaxSize)
	printSelection(s.out, s.sel, s.o)
	if err := writeOthers(s.o.Dir, s.p, s.checks); err != nil {
		return Selection{}, err
	}
	if ctx.Err() != nil {
		return Selection{}, ctx.Err()
	}
	out := Selection{Distinct: len(s.sel.backup), Counts: map[string]int{}}
	for _, b := range s.sel.backup {
		out.Bytes += b.Size
	}
	for _, v := range s.sel.state {
		out.Counts[v]++
	}
	return out, nil
}

func (s *Session) manifest() (*manifest.Manifest, error) {
	if s.m == nil {
		m, err := manifest.Open(s.o.Dir)
		if err != nil {
			return nil, err
		}
		s.m = m
	}
	return s.m, nil
}

// Backup saves a verified CAR of every selected CID, unless the session is
// only to check.
func (s *Session) Backup(ctx context.Context) error {
	if s.sel == nil {
		return errors.New("nothing has been selected")
	}
	m, err := s.manifest()
	if err != nil {
		return err
	}
	if s.o.CheckOnly {
		return nil
	}
	if err := checkSpace(s.o.Dir, s.sel); err != nil {
		return err
	}
	if err := addPins(m, s.sel); err != nil {
		return err
	}
	res, err := runStage(ctx, s.o, m, s.sel, s.clients, s.node, s.out)
	if err != nil {
		return err
	}
	s.bres = &res
	return nil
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
	nf := &namer{dir: s.o.Dir, m: m, p: s.p, checks: s.checks, sel: s.sel, web: s.o.Web && !s.o.CheckOnly, maxSize: s.o.MaxSize, out: s.out}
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
// words of adv.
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

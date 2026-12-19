package restore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/mediatype"
	"github.com/crypto2099/repinit/internal/netutil"
	"github.com/crypto2099/repinit/internal/pinata"
	"github.com/crypto2099/repinit/internal/rebuild"
)

// Pinata's free plan, from its pricing page as read on 2026-12-08.
const (
	PinataFreeFiles = 500
	PinataFreeBytes = 1_000_000_000
)

// LargeFile is the size past which a file is not sent to a pinning service
// unless the user says so: 100 MB of file content, the most one upload to
// Pinata takes (larger files need its resumable upload, which this version
// does not do). BackupSize is the one measure of size compared with it.
const LargeFile = 100_000_000

// BackupSize reads the root block of the backup at carPath and returns the
// measure of size compared with LargeFile: a file's content as its root
// declares it, or for anything else the size of the whole DAG as its root's
// links declare it. file reports which. Only the header and the root block
// are read.
func BackupSize(carPath string, c cid.Cid) (size int64, file bool, err error) {
	data, err := carfile.ReadRoot(carPath, c)
	if err != nil {
		return 0, false, err
	}
	size, file = sizeOf(c, data)
	return size, file, nil
}

// sizeOf is BackupSize's measure, from the root block.
func sizeOf(c cid.Cid, root []byte) (int64, bool) {
	kind, size, dagBytes, _ := carfile.Describe(c, root)
	if kind == carfile.KindFile {
		return clampInt64(size), true
	}
	return clampInt64(dagBytes), false
}

func clampInt64(n uint64) int64 {
	if n > 1<<62 {
		return 1 << 62
	}
	return int64(n)
}

// NotSentError says why Put sent nothing for a CID, without having made a
// request. It is not a failure: the destination cannot take the CID by any
// route this version offers, or the user chose to keep it out. Reason is
// one of manifest's NotSent codes, and Text says it in plain words.
type NotSentError struct {
	Reason string
	Text   string
}

func (e *NotSentError) Error() string { return e.Text }

// ErrNotSent matches any NotSentError.
var ErrNotSent = errors.New("not sent")

func (e *NotSentError) Is(target error) bool { return target == ErrNotSent }

// ErrWrongCID marks a CID Pinata answered with another CID than the
// original. The CID is recorded as failed and the run goes on.
var ErrWrongCID = errors.New("stored under another CID")

// errAccountUnknown means the account's file list could not be read to the
// end, so on a free plan the room left is not known.
var errAccountUnknown = errors.New("the list of the files in your Pinata account could not be read to the end")

// errNotThisFile marks bytes read back through the gateway that are not the
// file.
var errNotThisFile = errors.New("the bytes your Pinata gateway served are not this file")

// breakerLimit is how many counted answer failures in a row stop the run.
// Each one may be about its own file; this many in a row most likely are
// not.
const breakerLimit = 3

// servedLimit is how many read-back refusals in a row stop the run once
// the gateway has served a file in it. A gateway that served the
// account's files may still refuse some of them for reasons of their own,
// so it takes more of them to show that it stopped serving them all.
const servedLimit = 10

// failKind says what an answer failure was, which decides whether it
// counts toward breakerLimit.
type failKind int

const (
	// failUpload is an upload Pinata refused or failed on. It counts.
	failUpload failKind = iota
	// failOutage is a read-back the gateway answered with a server error
	// after the retries. It always counts: that is an outage.
	failOutage
	// failRefusal is a read-back the gateway refused, or answered with
	// other bytes than the file. Until some CID has been checked through
	// the gateway in this run it counts toward breakerLimit. After that the
	// gateway is known to serve the account's files, so a refusal is most
	// likely about its file, and it counts toward servedLimit instead: only
	// a long run of them shows the gateway stopped serving files.
	failRefusal
	// failHTML is a refusal for a file whose own bytes are HTML. Pinata's
	// gateway answers HTTP 403 for HTML from a *.mypinata.cloud address
	// and asks for a custom domain. It never counts.
	failHTML
)

// answerFailure is an answer from Pinata that may be about one file only:
// an upload refused, or a read-back through the gateway that failed or
// gave other bytes. It is recorded against the CID, also when the run is
// already stopping, and the run goes on until breakerLimit counted ones
// come in a row.
type answerFailure struct {
	kind   failKind
	answer string // Pinata's answer, cleaned
	err    error
}

func (e *answerFailure) Error() string { return e.err.Error() }
func (e *answerFailure) Unwrap() error { return e.err }

// answered reports that err is Pinata's answer about the CID itself, so
// it is recorded even when the run is stopping.
func (e *answerFailure) answered() bool { return true }

// note says why the run stopped after n answer failures in a row, the
// last of them e, and what most likely causes that many.
func (e *answerFailure) note(n int) string {
	switch e.kind {
	case failUpload:
		return fmt.Sprintf("Pinata refused or failed %d uploads in a row, so pinning there stopped. Its\n"+
			"last answer:\n"+
			"  %s\n"+
			"This usually means the key lacks the Files write permission, or the account\n"+
			"has reached its plan's limit, or Pinata's upload service is having trouble.\n"+
			"Check the first two in Pinata's console, then run the program again with the\n"+
			"same folder. It tries the other files first.", n, e.answer)
	case failOutage:
		return fmt.Sprintf("Your Pinata gateway answered with a server error for %d files in a row, so\n"+
			"pinning there stopped. The last answer:\n"+
			"  %s\n"+
			"Pinata's gateway is most likely having trouble. Run the program again later\n"+
			"with the same folder. It tries the other files first.", n, e.answer)
	}
	return fmt.Sprintf("%d files in a row could not be read back through your Pinata gateway, so\n"+
		"pinning there stopped. The last answer:\n"+
		"  %s\n"+
		"Either the gateway is not serving your account's files, for example because\n"+
		"it has access controls set, or these files are of a kind the gateway does\n"+
		"not serve. Check the gateway in Pinata's console. Running the program again\n"+
		"with the same folder tries the other files first.", n, e.answer)
}

// Pinata's calls that get no answer, or an answer that it is limiting
// requests or briefly unavailable, are made up to pinataAttempts times.
// The pauses between add up to 92 seconds, past the minute over which
// Pinata counts its request limit, unless Retry-After asks for longer.
const pinataAttempts = 6

// uploadSends is how many times in all one file is sent once Pinata's
// upload host has answered it with a server error: often enough to ride
// out a brief fault, not so often that one file Pinata keeps failing on
// holds up the rest.
const uploadSends = 3

func pinataWait(attempt int) time.Duration {
	return time.Duration(min(4<<(attempt-1), 32)) * time.Second
}

// pinataRetryable reports whether a call to Pinata is worth making again:
// no answer came, Pinata answered that it is limiting requests, or any of
// its hosts answered with a server error. Sending a file again is safe,
// because Pinata answers the same bytes again with the file it already
// holds.
func pinataRetryable(err error) bool {
	if errors.Is(err, pinata.ErrUnreachable) || pinata.Busy(err) {
		return true
	}
	var e *pinata.Error
	return errors.As(err, &e) && e.Status/100 == 5
}

func pinataRetry[T any](ctx context.Context, d *Pinata, fn func() (T, error)) (T, error) {
	return pinataRetryIf(ctx, d, func(_ int, err error) bool { return pinataRetryable(err) }, fn)
}

// pinataRetryIf makes fn up to pinataAttempts times while again says its
// error after that many attempts is worth another. Before each pause it
// tells OnWait why and for how long.
func pinataRetryIf[T any](ctx context.Context, d *Pinata, again func(attempt int, err error) bool, fn func() (T, error)) (T, error) {
	wait := d.Wait
	if wait == nil {
		wait = pinataWait
	}
	for attempt := 1; ; attempt++ {
		v, err := fn()
		if err == nil || attempt == pinataAttempts || !again(attempt, err) {
			return v, err
		}
		pause := wait(attempt)
		if ra := retryAfter(err); ra > pause {
			pause = min(ra, maxRetryAfter)
		}
		if d.OnWait != nil {
			d.OnWait(waitReason(err), pause)
		}
		t := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			t.Stop()
			return v, err
		case <-t.C:
		}
	}
}

// waitReason says in plain words why a call is made again. It holds no
// text from the answer.
func waitReason(err error) string {
	var e *pinata.Error
	switch {
	case errors.As(err, &e) && e.Status == http.StatusTooManyRequests:
		return "Pinata asked this program to slow down"
	case errors.As(err, &e):
		return fmt.Sprintf("Pinata answered with a server error (HTTP %d)", e.Status)
	case errors.Is(err, pinata.ErrUnreachable):
		return "Pinata did not answer"
	}
	return "Pinata's answer could not be used"
}

// serverError reports whether Pinata's API or upload host answered with a
// server error.
func serverError(err error) bool {
	var e *pinata.Error
	return errors.As(err, &e) && !e.Gateway && e.Status/100 == 5
}

// Pinata pins backups in one Pinata account. Each backed-up file's bytes
// are uploaded with the one of Pinata's import profiles that reproduces the
// file's CID locally, and an upload counts only when Pinata answers with
// the original CID (the same codec and multihash). A CID counts as pinned
// once the file list shows it in the account and its bytes, read back
// through the account's dedicated gateway and re-chunked, give the CID
// again. The gateway serves only a file's bytes, never a CAR or a raw block
// (live check, 2026-12-09), so re-chunking is the read-back's check.
//
// Only a single UnixFS file of at most LargeFile bytes made with one of
// Pinata's profiles can go this way, and on a free plan only while the
// account has room. Put sends nothing for anything else and returns a
// NotSentError.
//
// An answer that may be about one file (an upload refused, a read-back
// that fails or gives other bytes) is recorded against that CID, and the
// run goes on until breakerLimit of them come in a row. An upload answered
// with another CID is recorded as failed, and no later file is sent with
// the profile it used, unless the answer said the account already held
// those bytes.
//
// The only thing it ever deletes at Pinata is an upload it just made that
// came back under another CID, and only when every check in deleteAllowed
// passes.
//
// Make one with NewPinata, once per run: it keeps what the run learned
// about the account.
type Pinata struct {
	C *pinata.Client
	// Gateway is the base URL of the account's dedicated gateway.
	Gateway string
	// Free keeps the account inside Pinata's free plan: Put sends nothing
	// that would take it past PinataFreeFiles or PinataFreeBytes.
	Free bool
	// Wait, if set, replaces the pause before each retry of a call Pinata
	// asked to slow down, for tests.
	Wait func(attempt int) time.Duration
	// Settle, if set, replaces the pause before reading a file back again
	// when the gateway said the account does not hold it, for tests.
	Settle func(attempt int) time.Duration
	// OnWait, if set, is told before each pause in which a call to Pinata
	// waits to be made again: why, in words that hold no text from the
	// answer, and for how long. It may be called from several workers at
	// once.
	OnWait func(why string, wait time.Duration)

	walkMu sync.Mutex
	walked bool
	acct   pinataAccount

	mu         sync.Mutex
	files      int64 // files in the account: the walk's, and this run's new ones
	bytes      int64
	resFiles   int64 // reserved by uploads under way
	resBytes   int64
	counted    map[string]int64  // ids this run counted as new files, with their sizes
	good       map[string]bool   // ids of this run's uploads under the right CID
	keep       map[string]bool   // content keys of this run's uploads under the right CID
	texts      map[string]string // content key to the CID text Pinata lists it under
	profiles   map[string]profile
	sizes      map[string]int64   // content key to the file's length
	uploaded   map[string]bool    // content keys this run uploaded
	mimes      map[string]string  // content key to the type its bytes show
	sorted     map[string]*sorted // CID text to what sortFile found
	stopped    map[string]string  // profile name to the CID it gave another CID
	inRow      int                // answer failures in a row counted toward breakerLimit
	refusedRow int                // read-back refusals in a row since the gateway served a file
	served     bool               // some CID was checked through the gateway

	// force, if set, makes Put upload with this cid_version whatever
	// reproduces the CID, so the wrong-CID path can be tried on a real
	// account. Only tests set it.
	force string
}

// NewPinata returns a destination for the account c's key belongs to, read
// back through the gateway at gatewayBase.
func NewPinata(c *pinata.Client, gatewayBase string) *Pinata {
	return &Pinata{C: c, Gateway: gatewayBase,
		counted: map[string]int64{}, good: map[string]bool{}, keep: map[string]bool{}, texts: map[string]string{},
		profiles: map[string]profile{}, sizes: map[string]int64{}, uploaded: map[string]bool{},
		mimes: map[string]string{}, sorted: map[string]*sorted{}, stopped: map[string]string{}}
}

// The ID is the same for every account, as with Filebase: each run first
// asks about the pins an earlier run made, so a key for another account
// finds them missing and pins them again there.
func (d *Pinata) ID() string      { return manifest.KindPinata }
func (d *Pinata) Kind() string    { return manifest.KindPinata }
func (d *Pinata) Address() string { return d.C.API }

// PinataAccount is what one walk of the account's file list found.
type PinataAccount struct {
	// Files and Bytes are the files listed and their DAG sizes added up,
	// which is what Pinata counts toward a plan.
	Files int64
	Bytes int64
	// Complete is set when the walk reached the end of the list; Why says
	// why it did not.
	Complete bool
	Why      string
}

type pinataAccount struct {
	PinataAccount
	ids     map[string]bool   // every file id listed
	content map[string]string // content key to a CID text listed
}

// maxWalkPages bounds one walk of the whole file list.
const maxWalkPages = 2000

// Walk lists every file in the account, following the page tokens, also
// from a page with no files, and keeps what it found: Put skips files the
// account already holds and counts room from it, Pinned answers from it,
// and the delete check needs the ids it listed. The walk is made once;
// later calls return what it found. A page that cannot be read after the
// first, a token or file id given twice, or more than maxWalkPages pages
// leave the walk incomplete.
func (d *Pinata) Walk(ctx context.Context) (PinataAccount, error) {
	d.walkMu.Lock()
	defer d.walkMu.Unlock()
	if d.walked {
		return d.acct.PinataAccount, nil
	}
	a := pinataAccount{ids: map[string]bool{}, content: map[string]string{}}
	used := map[string]bool{}
	token := ""
	for page := 1; ; page++ {
		files, next, err := d.page(ctx, "", token)
		if err != nil {
			if page == 1 {
				return PinataAccount{}, d.listTrouble(err)
			}
			a.Why = fmt.Sprintf("page %d could not be read: %v", page, err)
			break
		}
		repeated := false
		for _, f := range files {
			if f.ID != "" && a.ids[f.ID] {
				repeated = true
			}
			a.ids[f.ID] = true
			a.Files++
			a.Bytes += f.Size
			if fc, err := cid.Decode(f.CID); err == nil {
				if _, ok := a.content[contentKey(fc)]; !ok {
					a.content[contentKey(fc)] = f.CID
				}
			}
		}
		switch {
		case next == "":
			a.Complete = true
		case used[next]:
			a.Why = fmt.Sprintf("page %d gave a page token already used", page)
		case repeated:
			a.Why = fmt.Sprintf("page %d listed a file already listed", page)
		case page == maxWalkPages:
			a.Why = fmt.Sprintf("the list goes on past %d pages", maxWalkPages)
		default:
			used[next] = true
			token = next
			continue
		}
		break
	}
	d.acct, d.walked = a, true
	d.mu.Lock()
	d.files, d.bytes = a.Files, a.Bytes
	for k, text := range a.content {
		if _, ok := d.texts[k]; !ok {
			d.texts[k] = text
		}
	}
	d.mu.Unlock()
	return a.PinataAccount, nil
}

// Holds reports whether the walk found c's content in the account, under
// any CID text.
func (d *Pinata) Holds(c cid.Cid) bool {
	d.walkMu.Lock()
	defer d.walkMu.Unlock()
	_, ok := d.acct.content[contentKey(c)]
	return ok
}

// contentKey names a CID's content: its codec and multihash, whatever the
// CID version and text.
func contentKey(c cid.Cid) string {
	return fmt.Sprintf("%d:%s", c.Type(), c.Hash())
}

// profile is one of the import profiles Pinata's upload offers, as the
// rebuild profile that makes the same DAG.
type profile struct {
	name    string // the cid_version value Pinata takes
	version uint64
	p       rebuild.Profile
}

func (p profile) builder() cid.Prefix {
	return cid.Prefix{Version: p.version, Codec: cid.DagProtobuf, MhType: multihash.SHA2_256, MhLength: 32}
}

// pinataProfiles are Pinata's import profiles, from its upload reference
// (read 2026-12-08): v0 matches `ipfs add --cid-version=0`, the first
// CIDv0 profile of package rebuild; v1 matches `ipfs add --cid-version=1`,
// raw leaves, 256 KiB chunks and 174 links, the first CIDv1 profile; and
// unixfs-v1-2025 is raw leaves, 1 MiB chunks and 1024 links, the second.
// Every one hashes with sha2-256 and uses the balanced layout.
var pinataProfiles = func() []profile {
	v0 := rebuild.Profiles(tokenCheckCID)
	v1 := rebuild.Profiles(cid.NewCidV1(cid.DagProtobuf, tokenCheckCID.Hash()))
	var out []profile
	find := func(name string, version uint64, ps []rebuild.Profile, raw bool, chunk int64, links int) {
		for _, p := range ps {
			if !p.Trickle && p.RawLeaves == raw && p.ChunkSize == chunk && p.MaxLinks == links {
				out = append(out, profile{name: name, version: version, p: p})
				return
			}
		}
		panic("rebuild has no profile for Pinata's " + name)
	}
	find("v0", 0, v0, false, 256<<10, 174)
	find("v1", 1, v1, true, 256<<10, 174)
	find("unixfs-v1-2025", 1, v1, true, 1<<20, 1024)
	return out
}()

// profilesFor lists the profiles that could reproduce c's content, those
// of c's CID version first, and none for a hash other than sha2-256. A
// profile of the other version can still give the same content: a CIDv1
// written for a DAG that `ipfs add` made as CIDv0 is the v0 profile's
// root under another text.
func profilesFor(c cid.Cid) []profile {
	if c.Prefix().MhType != multihash.SHA2_256 {
		return nil
	}
	var same, other []profile
	for _, p := range pinataProfiles {
		if p.version == c.Version() {
			same = append(same, p)
		} else {
			other = append(other, p)
		}
	}
	return append(same, other...)
}

func profileNamed(name string) (profile, bool) {
	for _, p := range pinataProfiles {
		if p.name == name {
			return p, true
		}
	}
	return profile{}, false
}

// sorted is what sortFile found about one backup: the profile that
// reproduces its CID and the sizes, or why it cannot be sent.
type sorted struct {
	prof     profile
	size     int64 // the file's length
	dagBytes int64 // the DAG's size, which Pinata counts
	mime     string
	notSent  *NotSentError
}

// prepared is what Put learned about a backup before sending anything.
type prepared struct {
	store *carfile.Store
	sorted
	forced bool
}

// PinataFit is what Classify found about one backup.
type PinataFit struct {
	// NotSent is set when Put would send nothing for the backup, with why.
	NotSent *NotSentError
	// Size is the file's length, and DAGBytes the size of its DAG, which
	// is what Pinata counts toward a plan.
	Size, DAGBytes int64
}

// Classify decides, as Put does and without any request, whether the
// upload route can take the backup of c at carPath, and keeps what it
// found so that Put does not work it out again. The wizard shows the
// numbers this gives before anything is sent.
func (d *Pinata) Classify(ctx context.Context, c cid.Cid, carPath string) (PinataFit, error) {
	pr, err := d.prepare(ctx, c, carPath)
	var ns *NotSentError
	switch {
	case errors.As(err, &ns):
		return PinataFit{NotSent: ns}, nil
	case err != nil:
		return PinataFit{}, err
	}
	pr.store.Close()
	return PinataFit{Size: pr.size, DAGBytes: pr.dagBytes}, nil
}

// prepare reads the backup and decides, without any request, whether the
// upload route can take it, and with which profile. What it decides for a
// CID is kept for the run: it depends only on the content, which the
// restore stage checks against the CID before each Put.
func (d *Pinata) prepare(ctx context.Context, c cid.Cid, carPath string) (*prepared, error) {
	store, _, err := carfile.IndexCAR(carPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadBackup, err)
	}
	d.mu.Lock()
	known := d.sorted[c.String()]
	d.mu.Unlock()
	if d.force != "" {
		known = nil
	}
	if known == nil {
		if known, err = d.sortFile(ctx, c, store); err != nil {
			store.Close()
			return nil, err
		}
		if d.force == "" {
			d.mu.Lock()
			d.sorted[c.String()] = known
			d.mu.Unlock()
		}
	}
	if known.notSent != nil {
		store.Close()
		return nil, known.notSent
	}
	return &prepared{store: store, sorted: *known, forced: d.force != ""}, nil
}

// sortFile works out from the blocks in store whether the upload route can
// take c, and with which profile.
func (d *Pinata) sortFile(ctx context.Context, c cid.Cid, store *carfile.Store) (*sorted, error) {
	root, err := store.Get(c)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadBackup, err)
	}
	size, file := sizeOf(c, root)
	if !file {
		what := "not a single file"
		if kind, _, _, _ := carfile.Describe(c, root); kind == carfile.KindDir || kind == carfile.KindShardedDir {
			what = "a folder"
		}
		return &sorted{notSent: &NotSentError{Reason: manifest.NotSentNotFile,
			Text: "not sent: it is " + what + ", and Pinata's upload takes one file at a time"}}, nil
	}
	if size > LargeFile {
		return &sorted{notSent: &NotSentError{Reason: manifest.NotSentLarge,
			Text: fmt.Sprintf("not sent: the file is %d bytes, over the 100 MB that one upload to Pinata takes", size)}}, nil
	}
	fr, err := carfile.NewFileReaderContext(ctx, c, store)
	if err != nil {
		return d.unreadable(ctx, err)
	}
	head := make([]byte, mediatype.HeadSize)
	n, err := io.ReadFull(fr, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return d.unreadable(ctx, err)
	}
	s := &sorted{size: fr.Size()}
	switch s.mime = mediatype.Detect(head[:n]); {
	case s.mime != "":
	case mediatype.IsXHTML(head[:n]):
		s.mime = "application/xhtml+xml"
	default:
		s.mime = http.DetectContentType(head[:n])
	}
	candidates := profilesFor(c)
	if d.force != "" {
		p, ok := profileNamed(d.force)
		if !ok {
			return nil, fmt.Errorf("no Pinata profile named %q", d.force)
		}
		candidates = []profile{p}
	}
	for _, p := range candidates {
		fr, err := carfile.NewFileReaderContext(ctx, c, store)
		if err != nil {
			return d.unreadable(ctx, err)
		}
		got, st, err := rebuild.Root(ctx, fr, p.builder(), p.p)
		if err != nil {
			return d.unreadable(ctx, err)
		}
		if sameContent(got, c) || d.force != "" {
			s.prof, s.dagBytes = p, st.Bytes
			return s, nil
		}
	}
	return &sorted{notSent: &NotSentError{Reason: manifest.NotSentNoProfile,
		Text: "not sent: none of the settings Pinata's upload offers (v0, v1, unixfs-v1-2025) reproduces this CID, so an upload would give it another CID"}}, nil
}

// unreadable says a file could not be read out of its backup. A file
// whose nodes disagree about its size cannot be reproduced by any import
// profile, so it is not sent; anything else is a bad backup.
func (d *Pinata) unreadable(ctx context.Context, err error) (*sorted, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, carfile.ErrBadFile) {
		return &sorted{notSent: &NotSentError{Reason: manifest.NotSentNoProfile,
			Text: "not sent: the file's blocks do not form a file Pinata's upload could reproduce (" + netutil.Clean(err.Error(), 200) + ")"}}, nil
	}
	return nil, fmt.Errorf("%w: reading the file out of it: %v", errBadBackup, err)
}

// localRead notes the first error reading the backup while it is sent, so
// that a local failure is not taken for one of the connection. The file
// reader holds every node to its declared size and reports a backup cut
// short as an error, never as the end of the file.
type localRead struct {
	r   io.Reader
	mu  sync.Mutex
	err error
}

func (l *localRead) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	if err != nil && err != io.EOF {
		l.mu.Lock()
		if l.err == nil {
			l.err = err
		}
		l.mu.Unlock()
	}
	return n, err
}

func (l *localRead) failed() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

// Put uploads the file under c, if the account does not hold it already.
func (d *Pinata) Put(ctx context.Context, c cid.Cid, carPath string) error {
	err := d.put(ctx, c, carPath)
	return d.tally(err)
}

func (d *Pinata) put(ctx context.Context, c cid.Cid, carPath string) error {
	pr, err := d.prepare(ctx, c, carPath)
	if err != nil {
		return err
	}
	defer pr.store.Close()
	acct, err := d.Walk(ctx)
	if err != nil {
		return err
	}
	if d.Free && !acct.Complete {
		return fmt.Errorf("%w (%s), so the room left on the free plan is not known", errAccountUnknown, acct.Why)
	}
	key := contentKey(c)
	d.mu.Lock()
	d.profiles[key] = pr.prof
	d.sizes[key] = pr.size
	d.mimes[key] = pr.mime
	if _, held := d.texts[key]; held && !pr.forced {
		// Check decides whether the account still holds it.
		d.mu.Unlock()
		return nil
	}
	if by := d.stopped[pr.prof.name]; by != "" && !pr.forced {
		d.mu.Unlock()
		return &NotSentError{Reason: manifest.NotSentProfileStopped,
			Text: fmt.Sprintf("not sent: this file needs Pinata's %s setting, which gave another file in this run (%s) a different CID than its original, so no more files were sent with it; running the program again tries it again", pr.prof.name, by)}
	}
	if d.Free && (d.files+d.resFiles+1 > PinataFreeFiles || d.bytes+d.resBytes+pr.dagBytes > PinataFreeBytes) {
		d.mu.Unlock()
		return &NotSentError{Reason: manifest.NotSentNoRoom,
			Text: "not sent: it does not fit in Pinata's free plan (500 files and 1 GB), counting what your account holds and what this run sends"}
	}
	d.resFiles++
	d.resBytes += pr.dagBytes
	d.mu.Unlock()

	// lost is set once an attempt went out without a usable answer: a file
	// may have been made then, so unless an answer names its id later,
	// the room it took stays taken.
	lost := false
	began := time.Now()
	sends := 0
	again := func(attempt int, err error) bool {
		if serverError(err) {
			return attempt < uploadSends
		}
		return pinataRetryable(err)
	}
	up, err := pinataRetryIf(ctx, d, again, func() (pinata.Uploaded, error) {
		sends++
		fr, err := carfile.NewFileReaderContext(ctx, c, pr.store)
		if err != nil {
			return pinata.Uploaded{}, fmt.Errorf("%w: reading the file out of it: %v", errBadBackup, err)
		}
		src := &localRead{r: fr}
		up, err := d.C.Upload(ctx, c.String(), pr.prof.name, pr.mime, src, pr.size)
		if lerr := src.failed(); err != nil && lerr != nil && ctx.Err() == nil {
			lost = true
			return up, fmt.Errorf("%w: reading the file out of it while sending it: %v", errBadBackup, lerr)
		}
		if noUsableAnswer(err) {
			lost = true
		}
		return up, err
	})
	answered := time.Now()
	if err != nil {
		if !lost {
			d.release(pr.dagBytes)
		}
		if ctx.Err() != nil && pinataRetryable(err) {
			// The run stopped while this upload waited to be sent again,
			// so its last answer is not the end of it.
			return err
		}
		return d.uploadTrouble(err, c, sends)
	}
	d.place(up.ID, pr.dagBytes)
	got, perr := cid.Decode(up.CID)
	if perr == nil && sameContent(got, c) {
		d.mu.Lock()
		d.good[up.ID] = true
		d.keep[key] = true
		d.texts[key] = up.CID
		d.uploaded[key] = true
		d.mu.Unlock()
		return nil
	}
	if up.Duplicate != nil && *up.Duplicate {
		return fmt.Errorf("%w: Pinata answered that your account already holds these bytes, under %q, so it does not hold them under the original CID. Nothing was deleted",
			ErrWrongCID, netutil.Clean(up.CID, 120))
	}
	return d.wrongCID(ctx, c, up, got, perr, pr, began, answered)
}

// noUsableAnswer reports whether an upload attempt ended without an answer
// that says no file was made: no answer at all, a success that could not
// be read, or a server error.
func noUsableAnswer(err error) bool {
	if errors.Is(err, pinata.ErrUnreachable) || errors.Is(err, pinata.ErrUploadAnswer) {
		return true
	}
	var e *pinata.Error
	return errors.As(err, &e) && e.Status/100 == 5
}

// uploadTrouble sorts a failed upload, sent sends times. Trouble that
// cannot be about one file stops the run: no answer, a redirect, a key
// Pinata does not accept or that lacks a permission, or a request limit
// that outlasted the retries. Any other refusal, and a server error after
// uploadSends sends, may be about the file, and is recorded against it.
func (d *Pinata) uploadTrouble(err error, c cid.Cid, sends int) error {
	var e *pinata.Error
	switch {
	case errors.Is(err, pinata.ErrUploadAnswer):
		return fmt.Errorf("%w; a file named %s may be in your Pinata account", err, c)
	case !errors.As(err, &e):
		return err
	case e.Status/100 == 3, e.Status == http.StatusUnauthorized, pinata.NoScope(err), e.Status == http.StatusTooManyRequests:
		return err
	}
	answer := fmt.Sprintf("HTTP %d", e.Status)
	if e.Message != "" {
		answer += ", " + e.Message
	}
	if e.Status/100 == 5 {
		return &answerFailure{kind: failUpload, answer: answer,
			err: fmt.Errorf("Pinata's upload service failed on this file: it answered %s, a server error, the last of the %d times it was sent", answer, sends)}
	}
	return &answerFailure{kind: failUpload, answer: answer,
		err: fmt.Errorf("Pinata did not accept the upload: it answered %s", answer)}
}

// noteAfterServed says why the run stopped after n read-back refusals in a
// row, the last of them e, once the gateway had served files in the run.
func (e *answerFailure) noteAfterServed(n int) string {
	return fmt.Sprintf("Your Pinata gateway served files earlier in this run, then could not be read\n"+
		"through for %d files in a row, so pinning there stopped. The last answer:\n"+
		"  %s\n"+
		"It may have stopped serving your files. One possible cause is that the\n"+
		"account's gateway allowance for the month is used up. Check the gateway and\n"+
		"the account's usage in Pinata's console. Running the program again with the\n"+
		"same folder tries the other files first.", n, e.answer)
}

// tally counts answer failures in a row, across workers, as their kind
// says: read-back refusals once the gateway has served a file in this run
// toward servedLimit, the others toward breakerLimit. The one that makes a
// limit is returned as a StopAfterError, which is recorded and then stops
// the run. Other errors, a wrong CID among them, neither count nor end a
// run of them; only a CID checked in full does.
func (d *Pinata) tally(err error) error {
	var af *answerFailure
	if !errors.As(err, &af) || af.kind == failHTML {
		return err
	}
	d.mu.Lock()
	if af.kind == failRefusal && d.served {
		d.refusedRow++
		n := d.refusedRow
		d.mu.Unlock()
		if n < servedLimit {
			return err
		}
		return &StopAfterError{Err: err, Note: af.noteAfterServed(n)}
	}
	d.inRow++
	n := d.inRow
	d.mu.Unlock()
	if n < breakerLimit {
		return err
	}
	return &StopAfterError{Err: err, Note: af.note(n)}
}

// release gives back an upload's reservation when no file was made.
func (d *Pinata) release(dagBytes int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resFiles--
	d.resBytes -= dagBytes
}

// place ends an upload's reservation once Pinata's answer named the file:
// a file whose id the walk did not list and this run has not counted
// takes room, whether or not the answer calls it a duplicate, and an id
// already known takes none.
func (d *Pinata) place(id string, dagBytes int64) {
	d.walkMu.Lock()
	listed := d.acct.ids[id]
	d.walkMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resFiles--
	d.resBytes -= dagBytes
	if _, ok := d.counted[id]; ok || listed {
		return
	}
	d.counted[id] = dagBytes
	d.files++
	d.bytes += dagBytes
}

// unplace takes a file this run counted out of the count, once it is
// deleted.
func (d *Pinata) unplace(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if n, ok := d.counted[id]; ok {
		delete(d.counted, id)
		d.files--
		d.bytes -= n
	}
}

// createdSlack is how much earlier than the upload began the answer's
// creation time may be, for clocks that disagree a little.
const createdSlack = 2 * time.Minute

// wrongCID handles an upload Pinata answered with another CID than the
// original and without calling it a duplicate. No later file is sent with
// the same profile in this run. It deletes that upload if deleteAllowed
// lets it, and returns an ErrWrongCID error that says what happened.
func (d *Pinata) wrongCID(ctx context.Context, c cid.Cid, up pinata.Uploaded, got cid.Cid, perr error, pr *prepared, began, answered time.Time) error {
	d.mu.Lock()
	if d.stopped[pr.prof.name] == "" {
		d.stopped[pr.prof.name] = c.String()
	}
	d.mu.Unlock()
	what := fmt.Sprintf("Pinata answered the upload with %q instead of the original CID", netutil.Clean(up.CID, 120))
	ok, why := d.deleteAllowed(up, got, perr, c.String(), began, answered)
	if !ok {
		return fmt.Errorf("%w: %s. Nothing was deleted, because %s; a file named %s may need removing by hand in Pinata's console",
			ErrWrongCID, what, why, c)
	}
	if err := d.deleteUpload(ctx, up); err != nil {
		return fmt.Errorf("%w: %s. Deleting that upload was not confirmed (%v); a file named %s may need removing by hand in Pinata's console",
			ErrWrongCID, what, err, c)
	}
	return fmt.Errorf("%w: %s, so that upload was deleted", ErrWrongCID, what)
}

// deleteUpload deletes the file an upload's answer named and confirms
// through the file list that it went. Only call it once deleteAllowed has
// passed.
func (d *Pinata) deleteUpload(ctx context.Context, up pinata.Uploaded) error {
	if _, err := pinataRetry(ctx, d, func() (struct{}, error) { return struct{}{}, d.C.Delete(ctx, up.ID) }); err != nil {
		return err
	}
	// The delete's answer is not relied on: the list shows whether the
	// file went.
	files, complete, err := d.listText(ctx, up.CID)
	switch {
	case err != nil:
		return err
	case !complete:
		return errors.New("the file list could not be read to the end afterwards")
	}
	for _, f := range files {
		if f.ID == up.ID {
			return errors.New("the file list still shows it afterwards")
		}
	}
	d.unplace(up.ID)
	return nil
}

// deleteAllowed decides whether an upload Pinata answered with another CID
// than the original may be deleted. It may only when the answer does not
// call it a duplicate, its id has the shape of an id, the walk before this
// run's uploads was complete and listed no file with that id and nothing
// under that CID, the id is none of this run's uploads under the right CID,
// the CID in the answer parses and is none this run keeps, the answer
// names the file with the name this upload sent, and its creation time is
// no earlier than shortly before this upload began. Anything it cannot
// tell forbids the delete.
//
// The walk lists public files only, so the last two tie the file to this
// upload with evidence from the answer itself. The creation time is
// compared with this computer's clock, and, when the answer has a Date
// header, with Pinata's clock too (its time of answering, less the time
// the upload took here); it must pass both, so neither a clock that is
// wrong here nor one that is wrong at Pinata can let an older file through.
//
// A missing duplicate flag does not forbid it: Pinata left the flag out of
// the answer to each new file in the live checks of 2026-12-09, and a
// duplicate is caught without the flag, because its id is the existing
// file's, which the walk would have listed, and its creation time is the
// existing file's.
func (d *Pinata) deleteAllowed(up pinata.Uploaded, got cid.Cid, perr error, sentName string, began, answered time.Time) (bool, string) {
	d.walkMu.Lock()
	acct := d.acct
	d.walkMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case up.Duplicate != nil && *up.Duplicate:
		return false, "Pinata's answer calls it a duplicate of a file the account held"
	case !pinata.ValidID(up.ID):
		return false, "the answer's file id does not have the shape of an id"
	case !acct.Complete:
		return false, "the list of the account's files before this run's uploads was not complete"
	case acct.ids[up.ID]:
		return false, "the account held a file with that id before this run's uploads"
	case d.good[up.ID]:
		return false, "that id is one of this run's uploads under the right CID"
	case perr != nil:
		return false, "the CID in the answer could not be read"
	}
	if _, held := acct.content[contentKey(got)]; held {
		return false, "the account held that CID before this run's uploads"
	}
	if d.keep[contentKey(got)] {
		return false, "that CID is one this run uploaded and keeps"
	}
	switch {
	case up.Name == "":
		return false, "Pinata's answer gives no file name"
	case up.Name != sentName:
		return false, "the file name in Pinata's answer is not the name this upload sent"
	case up.Created.IsZero():
		return false, "Pinata's answer gives no creation time that could be read"
	case up.Created.Before(began.Add(-createdSlack)):
		return false, "Pinata's answer says that file was made before this upload began, by this computer's clock"
	case !up.Date.IsZero() && up.Created.Before(up.Date.Add(-answered.Sub(began)).Add(-createdSlack)):
		return false, "Pinata's answer says that file was made before this upload began, by Pinata's own clock"
	}
	return true, ""
}

// maxListPages bounds one list of a CID.
const maxListPages = 5

// listText asks the file list for one CID text and follows the page
// tokens. complete is set when the list reached its end.
func (d *Pinata) listText(ctx context.Context, text string) (files []pinata.File, complete bool, err error) {
	used := map[string]bool{}
	ids := map[string]bool{}
	token := ""
	for page := 1; page <= maxListPages; page++ {
		got, next, err := d.page(ctx, text, token)
		if err != nil {
			return files, false, d.listTrouble(err)
		}
		repeated := false
		for _, f := range got {
			if ids[f.ID] {
				repeated = true
			}
			ids[f.ID] = true
		}
		files = append(files, got...)
		if next == "" {
			return files, true, nil
		}
		if used[next] || repeated {
			return files, false, nil
		}
		used[next] = true
		token = next
	}
	return files, false, nil
}

// listed returns the CID text the file list shows c's content under, or
// "" if it shows it under none. The list's filter matches the CID's text,
// so it is asked under each text form c can have, the one it was last
// seen under first, and stops at the first that lists it.
func (d *Pinata) listed(ctx context.Context, c cid.Cid) (string, error) {
	d.mu.Lock()
	first := d.texts[contentKey(c)]
	d.mu.Unlock()
	forms := textForms(c)
	if first != "" {
		forms = append([]string{first}, forms...)
	}
	seen := map[string]bool{}
	unsure := false
	for _, text := range forms {
		if seen[text] {
			continue
		}
		seen[text] = true
		files, complete, err := d.listTextFirst(ctx, text, c)
		if err != nil {
			return "", err
		}
		for _, f := range files {
			if fc, err := cid.Decode(f.CID); err == nil && sameContent(fc, c) {
				d.mu.Lock()
				d.texts[contentKey(c)] = f.CID
				d.mu.Unlock()
				return f.CID, nil
			}
		}
		unsure = unsure || !complete
	}
	if unsure {
		return "", errors.New("Pinata's file list could not be read to the end for it")
	}
	return "", nil
}

// listTextFirst is listText, but stops at the first page that shows c.
func (d *Pinata) listTextFirst(ctx context.Context, text string, c cid.Cid) ([]pinata.File, bool, error) {
	used := map[string]bool{}
	token := ""
	var all []pinata.File
	for page := 1; page <= maxListPages; page++ {
		got, next, err := d.page(ctx, text, token)
		if err != nil {
			return nil, false, d.listTrouble(err)
		}
		all = append(all, got...)
		for _, f := range got {
			if fc, err := cid.Decode(f.CID); err == nil && sameContent(fc, c) {
				return all, true, nil
			}
		}
		if next == "" {
			return all, true, nil
		}
		if used[next] {
			return all, false, nil
		}
		used[next] = true
		token = next
	}
	return all, false, nil
}

// page asks for one page of the file list, retried while Pinata asks to
// slow down or is briefly unavailable.
func (d *Pinata) page(ctx context.Context, text, token string) ([]pinata.File, string, error) {
	type answer struct {
		files []pinata.File
		next  string
	}
	a, err := pinataRetry(ctx, d, func() (answer, error) {
		files, next, err := d.C.ListPage(ctx, text, token)
		return answer{files, next}, err
	})
	return a.files, a.next, err
}

// listTrouble marks a server error from the file list, which does not
// depend on any CID, so that it stops the run instead of being recorded
// against one.
func (d *Pinata) listTrouble(err error) error {
	var e *pinata.Error
	if errors.As(err, &e) && e.Status >= 500 {
		return fmt.Errorf("%w: %w", ErrServiceTrouble, err)
	}
	return err
}

// textForms lists the text forms a CID's content can be listed under: the
// CID as it is, its CIDv0 form when it has one, and its CIDv1 form.
func textForms(c cid.Cid) []string {
	out := []string{c.String()}
	if c.Type() == cid.DagProtobuf && c.Prefix().MhType == multihash.SHA2_256 && c.Prefix().MhLength == 32 {
		out = append(out, cid.NewCidV0(c.Hash()).String())
	}
	out = append(out, cid.NewCidV1(c.Type(), c.Hash()).String())
	return out
}

// settleAttempts is how many times a file is read back while the gateway
// says the account does not hold it, or that it has nothing under the CID,
// which it may say for a while after an upload: its sense of what the
// account holds comes from another list than the file list.
const settleAttempts = 3

// Check confirms the file list shows c in the account, then reads its
// bytes back through the account's dedicated gateway and re-chunks them
// with the profile they were uploaded with: only the original CID's bytes
// give the original CID. It reads at most the file's length and one byte
// more; limit, if not zero, caps the bytes read when that length is not
// known. A CID checked in full ends a run of answer failures.
func (d *Pinata) Check(ctx context.Context, c cid.Cid, tmpDir string, limit int64) (carfile.Stats, error) {
	st, err := d.check(ctx, c, tmpDir, limit)
	if err != nil {
		return st, d.tally(err)
	}
	d.mu.Lock()
	d.inRow = 0
	d.refusedRow = 0
	d.served = true
	d.mu.Unlock()
	return st, nil
}

func (d *Pinata) check(ctx context.Context, c cid.Cid, tmpDir string, limit int64) (carfile.Stats, error) {
	text, err := d.listed(ctx, c)
	if err != nil {
		return carfile.Stats{}, err
	}
	if text == "" {
		return carfile.Stats{}, errors.New("Pinata's file list does not show it in your account")
	}
	d.mu.Lock()
	size, known := d.sizes[contentKey(c)]
	d.mu.Unlock()
	switch {
	case known:
		limit = size
	case limit <= 0 || limit > 2*LargeFile:
		limit = 2 * LargeFile
	}
	for attempt := 1; ; attempt++ {
		st, err := d.readBack(ctx, c, text, tmpDir, limit)
		if err != nil && ctx.Err() != nil && (attempt < settleAttempts && notThereYet(err) || pinataRetryable(err) || errors.Is(err, errNotThisFile)) {
			// The run stopped before this read-back could finish its
			// retries, or while the bytes came in: its answer is not the
			// end of it.
			return st, err
		}
		if !notThereYet(err) || attempt == settleAttempts {
			return st, d.readTrouble(err, c)
		}
		pause := time.Duration(5*attempt) * time.Second
		if d.Settle != nil {
			pause = d.Settle(attempt)
		}
		t := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			t.Stop()
			return st, err
		case <-t.C:
		}
	}
}

// notThereYet reports whether the gateway answered that the account does
// not hold the CID, or that it has nothing under it.
func notThereYet(err error) bool {
	var e *pinata.Error
	return pinata.NotInAccount(err) || (errors.As(err, &e) && e.Gateway && e.Status == http.StatusNotFound)
}

// readTrouble sorts a failed read-back. An answer from the gateway, other
// than a limit that outlasted the retries, and bytes that are not the
// file, may be about this file alone; they are recorded against it. A
// server error is an outage; anything else is a refusal, and a refusal
// for a file whose bytes are HTML is said to be one.
func (d *Pinata) readTrouble(err error, c cid.Cid) error {
	if err == nil {
		return nil
	}
	d.mu.Lock()
	where := "It is in your Pinata account"
	if d.uploaded[contentKey(c)] {
		where = "It was uploaded"
	}
	html := isHTML(d.mimes[contentKey(c)])
	d.mu.Unlock()
	var e *pinata.Error
	var answer string
	switch {
	case errors.As(err, &e) && e.Gateway && e.Status/100 == 5:
		answer = e.Error()
		return &answerFailure{kind: failOutage, answer: answer,
			err: fmt.Errorf("%s, but it could not be checked: your Pinata gateway failed with a server error. %s", where, answer)}
	case errors.As(err, &e) && e.Gateway && e.Status != http.StatusTooManyRequests:
		answer = e.Error()
		err = fmt.Errorf("%s, but it could not be checked: reading it back through your Pinata gateway failed. %s", where, answer)
	case errors.Is(err, errNotThisFile):
		answer = netutil.Clean(err.Error(), 300)
		err = fmt.Errorf("%s, but it could not be checked: %w", where, err)
	default:
		return err
	}
	if html {
		return &answerFailure{kind: failHTML, answer: answer,
			err: fmt.Errorf("It is in your Pinata account, but it could not be checked: this file is HTML, and Pinata's gateway refuses to serve HTML from a mypinata.cloud address (it answers HTTP 403 and asks for a custom domain), so the file could not be read back and is not counted as pinned. The gateway's answer: %s", answer)}
	}
	return &answerFailure{kind: failRefusal, answer: answer, err: err}
}

// isHTML reports whether a type, as mediatype.Detect names it from a
// file's bytes, is HTML.
func isHTML(mime string) bool {
	return mime == "text/html" || mime == "application/xhtml+xml"
}

// readBack reads text through the gateway and checks the bytes give c.
func (d *Pinata) readBack(ctx context.Context, c cid.Cid, text, tmpDir string, limit int64) (carfile.Stats, error) {
	body, err := pinataRetry(ctx, d, func() (io.ReadCloser, error) { return d.C.Read(ctx, d.Gateway, text) })
	if err != nil {
		return carfile.Stats{}, err
	}
	defer body.Close()
	in := &capReader{r: body, left: limit}
	d.mu.Lock()
	p, known := d.profiles[contentKey(c)]
	d.mu.Unlock()
	candidates := []profile{p}
	var src func() (io.Reader, error)
	if known {
		used := false
		src = func() (io.Reader, error) {
			if used {
				return nil, errors.New("read twice")
			}
			used = true
			return in, nil
		}
	} else {
		// Without the profile it was uploaded with, each one that could
		// reproduce c is tried, from a copy of the bytes on disk.
		candidates = profilesFor(c)
		f, err := os.CreateTemp(tmpDir, "spool-*.tmp")
		if err != nil {
			return carfile.Stats{}, err
		}
		defer func() {
			f.Close()
			os.Remove(f.Name())
		}()
		if _, err := io.Copy(f, in); err != nil {
			return carfile.Stats{}, d.readError(err, in)
		}
		if in.over {
			return carfile.Stats{}, d.tooLong(limit)
		}
		src = func() (io.Reader, error) {
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return nil, err
			}
			return f, nil
		}
	}
	var last cid.Cid
	for _, p := range candidates {
		r, err := src()
		if err != nil {
			return carfile.Stats{}, err
		}
		got, st, err := rebuild.Root(ctx, r, p.builder(), p.p)
		if err != nil {
			return carfile.Stats{}, d.readError(err, in)
		}
		if in.over {
			return carfile.Stats{}, d.tooLong(limit)
		}
		if sameContent(got, c) {
			return st, nil
		}
		last = got
	}
	if !last.Defined() {
		return carfile.Stats{}, errors.New("none of Pinata's upload settings could have made this CID")
	}
	return carfile.Stats{}, fmt.Errorf("%w: they give %s", errNotThisFile, last)
}

func (d *Pinata) tooLong(limit int64) error {
	return fmt.Errorf("%w: it sent more than the %d bytes this file has", errNotThisFile, limit)
}

func (d *Pinata) readError(err error, in *capReader) error {
	if in.over {
		return fmt.Errorf("%w: it sent more bytes than this file has", errNotThisFile)
	}
	return fmt.Errorf("reading the file back through your Pinata gateway: %s", d.C.Scrub(err.Error(), 300))
}

// capReader reads at most left bytes, and one more to note whether there
// was more.
type capReader struct {
	r    io.Reader
	left int64
	over bool
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		var one [1]byte
		if n, _ := c.r.Read(one[:]); n > 0 {
			c.over = true
		}
		return 0, io.EOF
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

// Pinned asks whether the account holds c. After a complete walk it
// answers from what the walk listed, which is the file list as this run
// found it, and from this run's own uploads; otherwise it asks the file
// list under c's text forms.
func (d *Pinata) Pinned(ctx context.Context, c cid.Cid) (bool, error) {
	d.walkMu.Lock()
	walked, complete := d.walked, d.acct.Complete
	d.walkMu.Unlock()
	if walked && complete {
		d.mu.Lock()
		_, held := d.texts[contentKey(c)]
		d.mu.Unlock()
		return held, nil
	}
	text, err := d.listed(ctx, c)
	return text != "", err
}

// ProbeTimeout covers a probe whose call is retried while Pinata is busy.
func (d *Pinata) ProbeTimeout() time.Duration { return 3 * time.Minute }

// Probe asks the file list about a CID nobody pins, which needs the key and
// its permission to read files: a good key gets an empty list.
func (d *Pinata) Probe(ctx context.Context) error {
	_, _, err := d.listText(ctx, tokenCheckCID.String())
	return err
}

// Fatal is true when every further CID would most likely fail the same
// way: Pinata cannot be reached; the API or upload host answers with a
// redirect, refuses the key (401) or a permission it lacks (403
// NO_SCOPES_FOUND), or refuses a call other than an upload; Pinata is
// still limiting requests after the retries, or its API host unavailable;
// its file list fails; on a free plan, the account's list could not be
// read to the end; or breakerLimit answer failures came in a row. An
// answer failure on its own is not fatal; an upload answered with a
// server error after uploadSends sends is one.
func (d *Pinata) Fatal(err error) bool {
	var last *StopAfterError
	var af *answerFailure
	switch {
	case errors.As(err, &last):
		return true
	case errors.As(err, &af):
		return false
	case errors.Is(err, pinata.ErrUnreachable), errors.Is(err, ErrServiceTrouble), errors.Is(err, errAccountUnknown):
		return true
	case pinata.Refused(err), pinata.Busy(err):
		return true
	}
	var e *pinata.Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Status/100 == 3 || (!e.Gateway && (e.Status == http.StatusPaymentRequired || e.Status == http.StatusRequestEntityTooLarge))
}

// AccountUnknown reports whether err says the account's file list could
// not be read to the end on a free plan.
func AccountUnknown(err error) bool { return errors.Is(err, errAccountUnknown) }

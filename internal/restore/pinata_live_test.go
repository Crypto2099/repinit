//go:build live

package restore_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/rebuild"
	"github.com/crypto2099/repinit/internal/testutil"
)

// TestPinataLive checks, on the Pinata account that REPINIT_PINATA_TOKEN
// (a JWT) belongs to, what a Pinata destination would rely on, and logs
// Pinata's raw answers. It reads the backup folder in REPINIT_PINATA_CARS
// and never writes to it. On the account it:
//
//   - uploads three backed-up files with the cid_version that reproduces
//     their CIDs locally, and keeps them;
//   - uploads the first of them a second time, to see whether Pinata makes
//     a second file, and keeps whatever it makes;
//   - uploads the first file once more with cid_version v1, which gives
//     another CID, under the name repinit-live-check-delete-me-<that CID>,
//     and deletes that upload by its id, but only if the account held no
//     file with that CID before, the file list's CID filter was shown to
//     work, the answer does not call it a duplicate, and the id was not
//     seen earlier in the run;
//   - asks Pinata to pin one other backed-up CID by CID, and leaves the
//     request to finish or expire.
//
// That delete is the only one it makes. Before the first upload it reads
// the account's totals and stops if the free plan's limits are near.
// Requests are paced to fewer than one a second, and a 429 or plan-limit
// answer stops the run. A refusal of a feature the plan does not offer is
// recorded and does not stop it. The JWT and the gateway key are removed from
// everything logged.
//
// REPINIT_PINATA_GATEWAY names the account's dedicated gateway, as a host
// name such as name.mypinata.cloud or as https:// and that host, when the
// API does not; anything else is refused without being shown.
// REPINIT_PINATA_GATEWAY_KEY is the gateway's access key, if it has one.
// REPINIT_PINATA_FILEBASE_LOG may name a Filebase live check log, whose
// picked CIDs are preferred for the pin by CID request.
// REPINIT_PINATA_API_URL and REPINIT_PINATA_UPLOAD_URL replace Pinata's
// addresses.
func TestPinataLive(t *testing.T) {
	token := os.Getenv("REPINIT_PINATA_TOKEN")
	dir := os.Getenv("REPINIT_PINATA_CARS")
	if token == "" || dir == "" {
		t.Skip("set REPINIT_PINATA_TOKEN and REPINIT_PINATA_CARS")
	}
	key := os.Getenv("REPINIT_PINATA_GATEWAY_KEY")
	gw, err := gatewayFromEnv(os.Getenv("REPINIT_PINATA_GATEWAY"), token, key)
	if err != nil {
		// The reason only: the value may be a key pasted in the wrong place.
		t.Fatalf("REPINIT_PINATA_GATEWAY is refused: %v", err)
	}
	cfg := pinataLiveConfig{
		token:       token,
		dir:         dir,
		api:         envOr("REPINIT_PINATA_API_URL", "https://api.pinata.cloud"),
		uploads:     envOr("REPINIT_PINATA_UPLOAD_URL", "https://uploads.pinata.cloud"),
		gateway:     gw,
		gatewayKey:  key,
		filebaseLog: os.Getenv("REPINIT_PINATA_FILEBASE_LOG"),
	}
	runPinataLive(t, cfg)
}

// gatewayFromEnv checks a gateway named by hand and returns its base URL,
// or "" if s is empty. Only a host name made of dot-separated labels, bare
// or after https:// with nothing but an optional :443 and / after it, is
// accepted. The error never contains s, which may be a key or a JWT pasted
// into the wrong prompt, or a URL carrying a gateway token in its query.
func gatewayFromEnv(s string, secrets ...string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	for _, x := range secrets {
		if x != "" && strings.Contains(s, x) {
			return "", errors.New("it contains the JWT or the gateway key")
		}
	}
	if len(s) > maxGatewayLen {
		return "", fmt.Errorf("at %d characters it is far too long for a host name", len(s))
	}
	host := s
	if strings.Contains(s, "://") {
		if !strings.HasPrefix(s, "https://") {
			return "", errors.New("only an https:// address is accepted")
		}
		host = strings.TrimSuffix(strings.TrimPrefix(s, "https://"), "/")
		host = strings.TrimSuffix(host, ":443")
	}
	if strings.ContainsAny(host, "/?#@:\\") {
		return "", errors.New("it has a path, query, user name or port; give the host name only")
	}
	if !strings.Contains(host, ".") || !isHostName(host) {
		return "", errors.New("it is not a host name such as name.mypinata.cloud")
	}
	if strings.HasPrefix(host, "eyJ") {
		// Base64 of a JSON object, as every JWT begins.
		return "", errors.New("it looks like a JWT, not a host name")
	}
	return "https://" + strings.ToLower(host), nil
}

// maxGatewayLen is the longest gateway value accepted. Pinata's gateway
// hosts are about 50 characters; a JWT is several hundred.
const maxGatewayLen = 120

var hostLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

func isHostName(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for _, l := range strings.Split(h, ".") {
		if !hostLabel.MatchString(l) {
			return false
		}
	}
	return true
}

// pinataLiveConfig is everything one run needs. Zero durations take the
// values meant for a real account.
type pinataLiveConfig struct {
	token, dir   string
	api, uploads string
	// gateway is a base URL already checked; gatewayKey is sent only to it
	// and to the gateways the API lists.
	gateway, gatewayKey string
	filebaseLog         string
	// observe, if set, receives every line the run logs or reports as an
	// error, after secrets are removed.
	observe func(string)

	pace        time.Duration // least time between the starts of two requests
	pollEvery   time.Duration // between pin by CID status checks
	pollFor     time.Duration // how long pin by CID is watched
	unknownWait time.Duration // timeout for the gateway asked for a CID nobody has
	callTimeout time.Duration
	sendTimeout time.Duration // timeout for an upload
	total       time.Duration
}

func (c *pinataLiveConfig) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	// The free plan allows 60 requests a minute; this stays well under.
	set(&c.pace, 1200*time.Millisecond)
	set(&c.pollEvery, 5*time.Second)
	set(&c.pollFor, 3*time.Minute)
	set(&c.unknownWait, 90*time.Second)
	set(&c.callTimeout, time.Minute)
	set(&c.sendTimeout, 3*time.Minute)
	// Up to 114 paced requests outside the pin watcher, two gateway
	// waits of up to 90 seconds and three minutes of watching take about
	// seven minutes at worst; the rest is margin for slow answers.
	set(&c.total, 12*time.Minute)
	c.api = strings.TrimRight(c.api, "/")
	c.uploads = strings.TrimRight(c.uploads, "/")
}

// A fixed made-up JWT and a made-up plain string, for the wrong-token
// checks. Neither is derived from the real token.
const (
	wrongJWT   = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJyZXBpbml0IGxpdmUgY2hlY2siLCJub3RlIjoibm90IGEgcmVhbCBrZXkifQ.bm90LWEtcmVhbC1zaWduYXR1cmUtZm9yLXJlcGluaXQ"
	wrongPlain = "repinit-live-check-not-a-real-token"
)

// The most a picked multi-block file may hold, so uploads stay small.
const maxPickSize = 5 << 20

// The free plan's limits, and the room the run needs under them: it adds
// at most six files, none over maxPickSize.
const (
	freeFiles    = 500
	freeBytes    = 1_000_000_000
	roomFiles    = 10
	roomBytes    = 50_000_000
	deleteMeName = "repinit-live-check-delete-me-"
)

// pinataItems names the open questions about Pinata the summary answers,
// one line each; 0 is the delete by id.
var pinataItems = [9]string{
	0: "delete by id of an upload under another CID",
	1: "upload returns the original CID",
	2: "what a free account may do",
	3: "wrong JWT, key without scopes",
	4: "reading back through the gateway",
	5: "file list by CID",
	6: "429 and Retry-After",
	7: "second upload of the same bytes",
	8: "pin by CID",
}

var errStopped = errors.New("the run was stopped by an earlier answer")

type liveRun struct {
	t       testing.TB
	cfg     pinataLiveConfig
	hc      *http.Client
	pace    *pacer
	secrets []string
	tmp     string

	stopped atomic.Bool
	mu      sync.Mutex
	stopMsg string
	notes   [9][]string
	console []string          // what the owner should look for in the console
	seen    map[string]bool   // file and request ids seen in any answer
	fb      map[string]bool   // CIDs the Filebase log names
	rate    map[string]string // rate-limit headers, last value seen

	// What this run has seen of the file list's CID filter.
	unknownEmpty bool // the list for a CID nobody holds came back complete and empty

	// flagSeen is set once an upload answer has carried a duplicate flag.
	// Until then each upload reads the account totals before it, so an
	// answer without the flag can be logged beside the totals either side.
	flagSeen atomic.Bool
}

// liveFile is one backed-up CID and what the run learned about it locally.
type liveFile struct {
	cid     cid.Cid
	carPath string
	state   string
	blocks  int
	size    int64
	data    string // the file's bytes, extracted to the temporary folder
	profile string // the rebuild profile that reproduced the CID
	pinata  string // Pinata's cid_version for that profile, if it has one
	mime    string
	why     string // why it cannot be uploaded, if it cannot
	listed  bool   // its own complete list after its upload found it
}

func runPinataLive(t testing.TB, cfg pinataLiveConfig) {
	cfg.defaults()
	r := &liveRun{
		t:   t,
		cfg: cfg,
		hc: &http.Client{
			// Redirects are logged, not followed: a custom header such as
			// the gateway key would be sent on to any host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		pace:    &pacer{every: cfg.pace},
		secrets: secretsFrom(cfg.token, cfg.gatewayKey),
		tmp:     t.TempDir(),
		seen:    map[string]bool{},
		rate:    map[string]string{},
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.total)
	defer cancel()
	var wg sync.WaitGroup
	defer func() {
		wg.Wait()
		r.summary()
	}()

	r.logf("token: %s", tokenShape(cfg.token))
	r.logf("pacing: one request every %s at most; pin by CID watched for %s; the run gives up after %s", cfg.pace, cfg.pollFor, cfg.total)
	r.note(3, "a key without the needed scopes: not checked, it needs a key made in the console for the purpose")
	r.note(8, "host_nodes: not checked, it needs a node reachable from the internet")

	r.fb = r.filebaseCIDs()
	files := r.scan(ctx)
	picks := r.pick(ctx, files)
	if len(picks) == 0 {
		r.fatalf("no backed-up file can be uploaded with a Pinata profile")
	}

	// Answers that need no upload.
	r.do(ctx, r.api("testAuthentication", "GET", "/data/testAuthentication", nil))
	for _, wrong := range []string{wrongJWT, wrongPlain} {
		c := r.api("testAuthentication, made-up token", "GET", "/data/testAuthentication", nil)
		c.auth = wrong
		a := r.do(ctx, c)
		r.note(3, "testAuthentication with a made-up %s: %s", tokenKind(wrong), r.short(a))
	}
	{
		c := r.api("file list, made-up JWT", "GET", "/v3/files/public?"+url.Values{"cid": {picks[0].cid.String()}}.Encode(), nil)
		c.auth = wrongJWT
		a := r.do(ctx, c)
		r.note(3, "file list with a made-up JWT: %s", r.short(a))
	}

	// The account's totals, before anything is uploaded.
	before := r.totals(ctx, "account totals before")
	switch {
	case !before.read:
		r.logf("account totals before: not read (%s); the free plan's limits are NOT checked, and the run goes on", before.text)
		r.note(2, "the account totals could not be read before the uploads (%s), so the free plan's limits were NOT checked", before.text)
		r.note(2, "the answers at the file-count, storage and 125 percent limits: not checked, and the run could not tell how near them the account was")
	case before.files > freeFiles-roomFiles || before.bytes > freeBytes-roomBytes:
		r.stop(fmt.Sprintf("the account holds %d files and %d bytes, within %d files or %d bytes of the free plan's %d files and %d bytes, so nothing was uploaded",
			before.files, before.bytes, roomFiles, roomBytes, freeFiles, freeBytes))
	default:
		r.note(2, "limits checked before the first upload: %s, which leaves room for at least %d files and %d bytes under the free plan's %d files and %d bytes",
			before.text, roomFiles, roomBytes, freeFiles, freeBytes)
		r.note(2, "the answers at the file-count, storage and 125 percent limits: not checked, the totals before the first upload left room and the run adds at most six files")
	}

	gwHosts := r.gateways(ctx)
	unknown := randomCID()
	r.logf("a CID nobody holds: %s", unknown)
	if l := r.listFiles(ctx, "file list, CID nobody holds", unknown.String(), false); l.read {
		r.unknownEmpty = l.complete() && len(l.files) == 0
		r.note(5, "a CID nobody holds: %s listed%s", nfiles(len(l.files)), l.caveat())
	}

	// Uploads with the matching profile, kept.
	var kept []*liveFile
	var firstID string
	for i, f := range picks {
		if r.stopped.Load() {
			break
		}
		name := fmt.Sprintf("pick %d", i)
		held := r.listFiles(ctx, name+": file list before upload", f.cid.String(), false)
		r.logf("%s: the account already holds %s with this CID%s", name, nfiles(countSame(held.files, f.cid)), held.caveat())
		up, a := r.upload(ctx, name+": upload", f, f.pinata, f.cid.String())
		r.see(up.id)
		if up.id == "" {
			r.note(1, "%s (%s): upload answered %s", name, f.describe(), r.short(a))
			continue
		}
		got, err := cid.Decode(up.cid)
		switch {
		case err != nil:
			r.errorf("%s: the upload answer's CID %q does not parse: %v", name, up.cid, err)
			r.note(1, "%s (%s): answer CID %q does not parse", name, f.describe(), up.cid)
		case sameContent(got, f.cid):
			r.logf("%s: same content: original %s, answer %s (%s)", name, cidForms(f.cid), up.cid, cidForms(got))
			r.note(1, "%s (%s, cid_version %s): the original CID, as %s", name, f.describe(), f.pinata, textForm(f.cid, up.cid))
			kept = append(kept, f)
			if i == 0 {
				firstID = up.id
			}
		default:
			r.errorf("%s: Pinata answered %s for %s: the upload route would not keep this CID", name, up.cid, f.cid)
			r.note(1, "%s (%s, cid_version %s): ANOTHER CID %s; left in the account as file id %s", name, f.describe(), f.pinata, up.cid, up.id)
			r.consoleCheck("file id %s, named %s, CID %s: Pinata gave another CID than the original; remove it if it is not wanted", up.id, f.cid, up.cid)
		}
		after := r.listFiles(ctx, name+": file list after upload", f.cid.String(), false)
		if after.read {
			n := countSame(after.files, f.cid)
			f.listed = after.complete() && n > 0
			r.note(5, "%s right after upload: %s listed when asked for %s, carrying %s%s", name, nfiles(n), f.cid, cidTexts(sameIn(after.files, f.cid)), after.caveat())
		}
	}
	if len(kept) > 0 && kept[0].cid.Version() == 0 {
		v1 := cid.NewCidV1(kept[0].cid.Type(), kept[0].cid.Hash())
		if l := r.listFiles(ctx, "file list by the CIDv1 form of pick 0", v1.String(), false); l.read {
			r.note(5, "a CIDv0 file asked for by its CIDv1 form %s: %s listed%s", v1, nfiles(countSame(l.files, kept[0].cid)), l.caveat())
		}
	}
	if !hasProfile(picks, "unixfs-v1-2025") {
		r.note(1, "unixfs-v1-2025: not checked, no picked file was made with it")
	}

	// The same bytes again: does Pinata make a second file? Nothing is
	// deleted here.
	if len(kept) > 0 && kept[0] == picks[0] && !r.stopped.Load() {
		f := kept[0]
		held := r.listFiles(ctx, "pick 0: file list before the second upload", f.cid.String(), false)
		r.logf("pick 0: the account holds %s with this CID before the second upload%s", nfiles(countSame(held.files, f.cid)), held.caveat())
		up, a := r.upload(ctx, "pick 0: second upload of the same bytes", f, f.pinata, f.cid.String())
		r.see(up.id)
		after := r.listFiles(ctx, "pick 0: file list after the second upload", f.cid.String(), false)
		same := map[bool]string{true: "the same as", false: "not"}[up.id == firstID && up.id != ""]
		r.note(7, "second upload answered %s, duplicate flag %s, id %s the first upload's; %s listed under the CID afterwards%s",
			r.short(a), up.dupText(), same, nfiles(countSame(after.files, f.cid)), after.caveat())
		if up.id != "" && up.id != firstID {
			r.logf("SECOND FILE: the second upload made file id %s (CID %s). Remove it in the Pinata console if it is not wanted.", up.id, up.cid)
			r.consoleCheck("file id %s, named %s, CID %s: a second file for the same bytes; one of the two can go", up.id, f.cid, up.cid)
		}
	} else {
		r.note(7, "not checked: the first upload did not keep its CID")
	}

	// An upload under another CID, then deleted: the one delete a Pinata
	// destination would make.
	r.mismatch(ctx, picks[0], kept)

	// Pin by CID, watched while the gateway is checked.
	if pc := r.pinCandidate(ctx, files, picks); pc != nil {
		r.pinByCID(ctx, pc, &wg)
	}

	r.gatewayChecks(ctx, gwHosts, kept, unknown)

	after := r.totals(ctx, "account totals after")
	r.note(2, "account totals before %s, after %s", before.text, after.text)
}

// scan reads every backup in the folder and checks it locally: the CAR
// verifies, and the DAG is one UnixFS file.
func (r *liveRun) scan(ctx context.Context) []*liveFile {
	m, err := manifest.Open(r.cfg.dir)
	if err != nil {
		r.fatalf("%v", err)
	}
	var out []*liveFile
	m.View(func(m *manifest.Manifest) {
		for _, p := range m.Pins {
			if p.Backup == nil || p.Backup.Status != manifest.BackupOK || p.Backup.CAR == "" {
				continue
			}
			c, err := cid.Decode(p.CID)
			if err != nil {
				continue
			}
			out = append(out, &liveFile{cid: c, carPath: m.AbsPath(p.Backup.CAR), state: p.State})
		}
	})
	if len(out) == 0 {
		r.fatalf("no backed-up CIDs in %s", r.cfg.dir)
	}
	notFile := 0
	for _, f := range out {
		if ctx.Err() != nil {
			r.fatalf("%v", ctx.Err())
		}
		s, roots, err := carfile.IndexCAR(f.carPath)
		if err != nil {
			f.why = "the CAR does not verify: " + err.Error()
			continue
		}
		f.blocks = s.Len()
		if len(roots) != 1 || !roots[0].Equals(f.cid) {
			f.why = fmt.Sprintf("the CAR's roots are %v", roots)
		} else if fr, err := carfile.NewFileReaderContext(ctx, f.cid, s); err != nil {
			f.why = err.Error()
			if errors.Is(err, carfile.ErrNotFile) {
				notFile++
			}
		} else {
			f.size = fr.Size()
		}
		s.Close()
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].size != out[j].size {
			return out[i].size < out[j].size
		}
		return out[i].cid.String() < out[j].cid.String()
	})
	r.logf("backup folder: %d backed-up CIDs, %d of them not a single UnixFS file", len(out), notFile)
	return out
}

// prepare extracts f's bytes from its CAR through carfile.FileReader and
// finds the rebuild profile that reproduces the CID from them. It reports
// whether f can be uploaded with one of Pinata's profiles.
func (r *liveRun) prepare(ctx context.Context, f *liveFile) bool {
	if f.why != "" {
		return false
	}
	if f.data != "" {
		return f.pinata != ""
	}
	if f.size == 0 {
		f.why = "empty file"
		return false
	}
	s, _, err := carfile.IndexCAR(f.carPath)
	if err != nil {
		f.why = err.Error()
		return false
	}
	defer s.Close()
	fr, err := carfile.NewFileReaderContext(ctx, f.cid, s)
	if err != nil {
		f.why = err.Error()
		return false
	}
	f.data = filepath.Join(r.tmp, f.cid.String()+".bin")
	out, err := os.Create(f.data)
	if err != nil {
		r.fatalf("%v", err)
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(fr, head)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		err = nil
	}
	f.mime = http.DetectContentType(head[:n])
	if err == nil {
		_, err = out.Write(head[:n])
	}
	if err == nil {
		_, err = io.Copy(out, fr)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		f.why = "reading the file out of its CAR: " + err.Error()
		return false
	}
	spool, prof, err := rebuild.Rebuild(ctx, f.data, f.cid, r.tmp)
	if err != nil {
		f.why = "no local re-chunk reproduces it: " + err.Error()
		return false
	}
	spool.Close()
	f.profile = prof
	f.pinata = pinataProfile(f.cid, prof, f.size)
	if f.pinata == "" {
		f.why = "made with " + prof + ", which Pinata does not offer"
		return false
	}
	return true
}

func (f *liveFile) describe() string {
	if f.blocks == 1 {
		return fmt.Sprintf("single block, %d bytes", f.size)
	}
	return fmt.Sprintf("%d blocks, %d bytes", f.blocks, f.size)
}

// pick chooses the files to upload: the smallest single-block file, the
// largest multi-block file under maxPickSize, and one from the middle that
// the Filebase log does not name, each one Pinata has a profile for.
func (r *liveRun) pick(ctx context.Context, files []*liveFile) []*liveFile {
	fb := r.fb
	var picks []*liveFile
	taken := func(f *liveFile) bool {
		for _, p := range picks {
			if p == f {
				return true
			}
		}
		return false
	}
	for _, f := range files {
		if f.blocks == 1 && r.prepare(ctx, f) {
			picks = append(picks, f)
			break
		}
	}
	for i := len(files) - 1; i >= 0; i-- {
		f := files[i]
		if f.blocks > 1 && f.size <= maxPickSize && !taken(f) && r.prepare(ctx, f) {
			picks = append(picks, f)
			break
		}
	}
	var rest []*liveFile
	for _, f := range files {
		if !taken(f) && !fb[f.cid.String()] && f.why == "" && f.size > 0 && f.size <= maxPickSize {
			rest = append(rest, f)
		}
	}
	for off := 0; off < len(rest); off++ {
		// From the middle outwards.
		i := len(rest)/2 + (off+1)/2*(1-2*(off%2))
		if i >= 0 && i < len(rest) && r.prepare(ctx, rest[i]) {
			picks = append(picks, rest[i])
			break
		}
	}
	for i, p := range picks {
		r.logf("pick %d: %s, %s, Blockfrost state %s, content %s, made with %q, uploaded with cid_version %s",
			i, p.cid, p.describe(), p.state, p.mime, p.profile, p.pinata)
	}
	for _, f := range files {
		if f.why != "" && f.data != "" {
			r.logf("passed over %s: %s", f.cid, f.why)
		}
	}
	return picks
}

// filebaseCIDs reads the CIDs a Filebase live check log says it picked.
func (r *liveRun) filebaseCIDs() map[string]bool {
	out := map[string]bool{}
	if r.cfg.filebaseLog == "" {
		return out
	}
	b, err := os.ReadFile(r.cfg.filebaseLog)
	if err != nil {
		r.logf("Filebase log not read: %v", err)
		return out
	}
	for _, m := range regexp.MustCompile(`picked (\w+):`).FindAllStringSubmatch(string(b), -1) {
		out[m[1]] = true
	}
	r.logf("Filebase log names %d CIDs held in the Filebase bucket", len(out))
	return out
}

// mismatch uploads pick 0's bytes with cid_version v1, which gives another
// CID than a CIDv0 original, and deletes that upload if it is safe to.
func (r *liveRun) mismatch(ctx context.Context, f *liveFile, kept []*liveFile) {
	if r.stopped.Load() {
		return
	}
	if f.cid.Version() != 0 {
		r.logf("delete path: not checked, pick 0 is not a CIDv0 file")
		r.note(0, "not checked: pick 0 is not a CIDv0 file")
		r.note(1, "v1 profile: not checked, pick 0 is not a CIDv0 file")
		return
	}
	data, err := os.ReadFile(f.data)
	if err != nil {
		r.fatalf("%v", err)
	}
	predicted := testutil.ImportFile(r.t, testutil.NewMemDAG(), data, testutil.KuboCIDv1)
	name := deleteMeName + predicted.String()
	r.logf("delete path: pick 0 re-chunked locally as ipfs add --cid-version=1 gives %s; it is uploaded as %s", predicted, name)
	before := r.listFiles(ctx, "delete path: file list before upload", predicted.String(), false)
	up, a := r.upload(ctx, "delete path: upload with cid_version v1", f, "v1", name)
	if up.id == "" {
		if !a.sent {
			r.logf("delete path: the upload was not sent, nothing to delete")
			r.note(0, "not done: the upload was not sent (%s)", r.short(a))
			return
		}
		r.logf("delete path: the upload gave no file id (%s). A file named %s with CID %s MAY EXIST in the account; nothing was deleted. Look for it in the Pinata console.", r.short(a), name, predicted)
		r.note(0, "not done: the upload answered %s; a file named %s may exist", r.short(a), name)
		r.consoleCheck("a file named %s, CID %s: the upload sent it but gave no id, so it may exist; remove it if it does", name, predicted)
		return
	}
	if got, err := cid.Decode(up.cid); err == nil {
		r.note(1, "v1 profile, pick 0's bytes: Pinata gave %s, the local re-chunk %s: %s", up.cid, predicted, map[bool]string{true: "equal", false: "DIFFERENT"}[sameContent(got, predicted)])
	}
	keep := []cid.Cid{f.cid}
	for _, k := range kept {
		keep = append(keep, k.cid)
	}
	ok, why := deleteAllowed(before, r.filterEvidence(kept), up, predicted, keep, r.wasSeen)
	if !ok {
		r.logf("delete path: upload id %s (CID %s, named %s) LEFT in the account: %s. Remove it in the Pinata console if it is not wanted.", up.id, up.cid, name, why)
		r.note(0, "not done: %s", why)
		r.consoleCheck("file id %s, named %s, CID %s: left by the delete check because %s; remove it", up.id, name, up.cid, why)
		return
	}
	c := r.api("delete path: delete the upload by id", "DELETE", "/v3/files/public/"+url.PathEscape(up.id), nil)
	d := r.do(ctx, c)
	// The answer's body is not relied on: the docs do not settle its shape,
	// so whether the file went is read from the list afterwards.
	after := r.listFiles(ctx, "delete path: file list after delete", up.cid, false)
	gone := "could not be listed"
	if after.read {
		gone = nfiles(countSame(after.files, predicted)) + " listed under it afterwards" + after.caveat()
	}
	if !d.ok() || !after.complete() || countSame(after.files, predicted) > 0 {
		r.consoleCheck("file id %s, named %s, CID %s: the delete answered %s and the list afterwards showed %s; remove it if it is still there", up.id, name, up.cid, r.short(d), gone)
	}
	r.note(0, "the v1 upload, file id %s: %s; %s", up.id, r.short(d), gone)
}

// listEvidence is what the run has seen of the file list's CID filter
// before the delete: whether the list for a CID nobody holds came back
// complete and empty, and how many kept uploads their own complete list
// found.
type listEvidence struct {
	unknownEmpty bool
	kept, found  int
}

func (r *liveRun) filterEvidence(kept []*liveFile) listEvidence {
	e := listEvidence{unknownEmpty: r.unknownEmpty, kept: len(kept)}
	for _, k := range kept {
		if k.listed {
			e.found++
		}
	}
	return e
}

// deleteAllowed decides whether the upload in up, made under another CID
// than the original, may be deleted. It may only when this run has shown
// that the file list filters by CID (a CID nobody holds listed nothing, and
// every kept upload was found by its own list), the complete list before
// the upload showed no file with the expected CID, the answer carries that
// same CID and does not call it a duplicate, its id was not seen earlier
// in the run, and the CID is none of the ones the run keeps. Anything it
// cannot tell forbids the delete.
//
// A missing duplicate flag does not forbid it. In the live run of
// 2026-12-09 Pinata left the flag out of the answer to each new file and
// answered a repeat upload with is_duplicate true and the first upload's
// id. A duplicate is also caught without the flag: its id is the existing
// file's, which the complete list before the upload would have shown.
func deleteAllowed(before fileList, ev listEvidence, up uploadAnswer, expected cid.Cid, keep []cid.Cid, seen func(string) bool) (bool, string) {
	got, err := cid.Decode(up.cid)
	switch {
	case !ev.unknownEmpty:
		return false, "the list for a CID nobody holds did not come back complete and empty, so the list's CID filter is not shown to work"
	case ev.kept == 0:
		return false, "no upload was kept, so the list is not shown to find a file by its CID"
	case ev.found < ev.kept:
		return false, fmt.Sprintf("only %d of %d kept uploads were found by their own complete list", ev.found, ev.kept)
	case !before.read:
		return false, "the list before the upload could not be read"
	case before.other > 0:
		return false, fmt.Sprintf("the list before the upload carried %d files under other CIDs, so it may not have filtered", before.other)
	case before.short != "":
		return false, "the list before the upload is not complete: " + before.short
	case countSame(before.files, expected) > 0:
		return false, "the account held this CID before the upload"
	case !validID.MatchString(up.id):
		return false, fmt.Sprintf("the answer's id %q is not an id", up.id)
	case err != nil:
		return false, fmt.Sprintf("the answer's CID %q does not parse", up.cid)
	case !sameContent(got, expected):
		return false, fmt.Sprintf("the answer's CID %s is not the CID listed before the upload (%s)", up.cid, expected)
	case up.duplicate != nil && *up.duplicate:
		return false, "the answer calls it a duplicate"
	}
	if seen(up.id) {
		return false, "its id was seen earlier in the run"
	}
	for _, k := range keep {
		if sameContent(got, k) {
			return false, "it carries a CID the run keeps"
		}
	}
	return true, ""
}

var validID = regexp.MustCompile(`^[0-9A-Za-z-]{8,64}$`)

// pinCandidate chooses a backed-up file that was not uploaded and that the
// account does not hold: one named in the Filebase log if possible. Only
// files the scan read without a problem, of the size the uploads may be,
// are considered.
func (r *liveRun) pinCandidate(ctx context.Context, files, picks []*liveFile) *liveFile {
	if r.stopped.Load() {
		return nil
	}
	fb := r.fb
	var order []*liveFile
	for _, pass := range []bool{true, false} {
		for _, f := range files {
			if fb[f.cid.String()] == pass && f.why == "" && f.size > 0 && f.size <= maxPickSize && !contains(picks, f) {
				order = append(order, f)
			}
		}
	}
	for i, f := range order {
		if i == 3 {
			break
		}
		held := r.listFiles(ctx, "pin by CID: file list for a candidate", f.cid.String(), false)
		if held.complete() && countSame(held.files, f.cid) == 0 {
			where := "not in the Filebase log"
			if fb[f.cid.String()] {
				where = "held in the Filebase bucket per its log"
			}
			r.logf("pin by CID: chose %s (%s, %s)", f.cid, f.describe(), where)
			r.note(8, "chose %s, %s; other IPFS nodes may provide it too, so this does not show Filebase alone serving it", f.cid, where)
			return f
		}
	}
	r.note(8, "not checked: no candidate CID that the account does not already hold")
	return nil
}

// pinByCID requests a pin by CID and starts watching it.
func (r *liveRun) pinByCID(ctx context.Context, f *liveFile, wg *sync.WaitGroup) {
	q := "/v3/files/public/pin_by_cid?" + url.Values{"cid": {f.cid.String()}}.Encode()
	r.do(ctx, r.api("pin by CID: requests for this CID before", "GET", q, nil))
	body, _ := json.Marshal(map[string]string{"cid": f.cid.String(), "name": f.cid.String()})
	c := r.api("pin by CID: request", "POST", "/v3/files/public/pin_by_cid", body)
	a := r.do(ctx, c)
	if !a.ok() {
		if a.status == http.StatusForbidden && planFeature(a.body) {
			r.logf("pin by CID: not offered on this account's plan; the run goes on")
			r.note(2, "pin by CID is not offered on this account's plan: %s", r.short(a))
			r.note(8, "not checked further: the plan does not offer pin by CID")
			return
		}
		r.note(2, "pin by CID request answered %s", r.short(a))
		r.note(8, "not checked further: the request was refused")
		return
	}
	job, err := parsePinJob(a.body)
	if err != nil {
		r.logf("pin by CID: could not read the answer: %v", err)
	}
	r.see(job.id)
	r.note(2, "pin by CID is accepted: request id %s, first status %q", job.id, job.status)
	wg.Add(1)
	go r.watchPin(ctx, f, job, time.Now(), wg)
}

var pinEnded = map[string]bool{
	"expired": true, "over_free_limit": true, "over_max_size": true,
	"invalid_object": true, "bad_host_node": true,
}

// watchPin polls the pin request until it ends, the file is listed, or
// pollFor passes. A request still open then is left to finish or expire.
// The docs do not say whether a finished request leaves the queue, so the
// file list is asked every few polls as well as whenever the request is
// not in the queue.
func (r *liveRun) watchPin(ctx context.Context, f *liveFile, job pinJob, start time.Time, wg *sync.WaitGroup) {
	defer wg.Done()
	status := job.status
	q := "/v3/files/public/pin_by_cid?" + url.Values{"cid": {f.cid.String()}}.Encode()
	for poll := 1; ; poll++ {
		since := time.Since(start).Round(time.Second)
		if since >= r.cfg.pollFor || r.stopped.Load() || ctx.Err() != nil {
			r.logf("pin by CID: still %q after %s; request id %s is left to finish or expire", status, since, job.id)
			r.note(8, "still %q after %s; request id %s left open", status, since, job.id)
			return
		}
		select {
		case <-ctx.Done():
			continue
		case <-time.After(r.cfg.pollEvery):
		}
		c := r.api("pin by CID: status", "GET", q, nil)
		c.quiet = true
		a := r.do(ctx, c)
		if !a.ok() {
			continue
		}
		jobs, err := parsePinQueue(a.body)
		if err != nil {
			r.logf("pin by CID: could not read the queue: %v: %s", err, r.showBody(a.body))
			continue
		}
		var cur *pinJob
		for i := range jobs {
			if jobs[i].id == job.id || (cur == nil && jobs[i].cid == f.cid.String()) {
				cur = &jobs[i]
			}
		}
		if cur != nil {
			if cur.status != status {
				status = cur.status
				r.logf("pin by CID: status %q after %s: %s", status, time.Since(start).Round(time.Second), r.showBody(a.body))
			}
			if status == "over_free_limit" {
				r.stop("pin by CID reported over_free_limit")
				r.logf("pin by CID: answer headers: %s", headerDump(a.header))
			}
			if pinEnded[status] {
				r.note(8, "ended %q after %s", status, time.Since(start).Round(time.Second))
				return
			}
			if poll%4 != 0 {
				continue
			}
		}
		held := r.listFiles(ctx, "pin by CID: file list", f.cid.String(), true)
		if countSame(held.files, f.cid) > 0 {
			took := time.Since(start).Round(time.Second)
			r.logf("pin by CID: listed as a file after %s, request status %q; kept", took, status)
			r.note(8, "found and listed as a file after %s, request status %q; kept", took, status)
			return
		}
		if cur == nil && status != "(not in the queue)" {
			status = "(not in the queue)"
			r.logf("pin by CID: not in the queue and not listed after %s: %s", time.Since(start).Round(time.Second), r.showBody(a.body))
		}
	}
}

// gateways asks the API for the account's dedicated gateways and returns
// their base URLs, with REPINIT_PINATA_GATEWAY first if it is set. A
// listed domain that is not a host name is skipped.
func (r *liveRun) gateways(ctx context.Context) []string {
	var out []string
	if r.cfg.gateway != "" {
		out = append(out, r.cfg.gateway)
	}
	a := r.do(ctx, r.api("gateway list", "GET", "/v3/gateways", nil))
	if a.ok() {
		gws, err := parseGateways(a.body)
		if err != nil {
			r.logf("gateway list: could not read it: %v", err)
		}
		var hosts []string
		for _, g := range gws {
			b, ok := gatewayFromAPI(g.domain)
			if !ok {
				r.logf("gateway list: skipped a domain that is not a host name")
				continue
			}
			r.logf("gateway list: %s (restrict %v, %d custom domains)", b, g.restrict, len(g.custom))
			hosts = append(hosts, b)
			if !containsString(out, b) {
				out = append(out, b)
			}
		}
		r.note(4, "the API lists %d gateways (GET /v3/gateways): %s", len(gws), strings.Join(hosts, ", "))
	} else {
		r.note(4, "the gateway list answered %s", r.short(a))
	}
	return out
}

// gatewayChecks reads uploaded content back through the first gateway in
// three forms, with and without the gateway key, and asks it for a CID
// nobody holds. The docs say a key opens a restricted gateway to any CID,
// so with the key the CID nobody holds may be searched for until
// unknownWait runs out; that is reported, not counted as a failure.
func (r *liveRun) gatewayChecks(ctx context.Context, bases []string, kept []*liveFile, unknown cid.Cid) {
	if len(bases) == 0 {
		r.note(4, "not checked: no gateway host from the API or REPINIT_PINATA_GATEWAY")
		return
	}
	base := bases[0]
	r.logf("gateway: reading back through %s", base)
	keys := []string{""}
	if r.cfg.gatewayKey != "" {
		keys = append(keys, r.cfg.gatewayKey)
	}
	for i, f := range kept {
		if i == 2 {
			break
		}
		for _, key := range keys {
			for _, form := range []string{"plain", "car", "raw"} {
				if r.stopped.Load() {
					return
				}
				res := r.gatewayRead(ctx, base, f, form, key)
				r.note(4, "%s (%s), %s, %s: %s", f.cid, f.describe(), form, keyText(key), res)
			}
		}
	}
	for _, key := range keys {
		if r.stopped.Load() {
			return
		}
		c := call{
			name:    "gateway, a CID nobody holds, " + keyText(key),
			method:  "GET",
			url:     base + "/ipfs/" + unknown.String(),
			timeout: r.cfg.unknownWait,
			max:     1 << 16,
		}
		if key != "" {
			c.header = map[string]string{"x-pinata-gateway-token": key}
		}
		a := r.do(ctx, c)
		r.note(4, "a CID nobody holds, %s: %s after %s", keyText(key), r.short(a), a.took.Round(time.Millisecond))
	}
}

// gatewayRead fetches f through the gateway in one form and checks what
// comes back against the CID.
func (r *liveRun) gatewayRead(ctx context.Context, base string, f *liveFile, form, key string) string {
	c := call{
		name:    fmt.Sprintf("gateway, %s, %s, %s", f.cid, form, keyText(key)),
		method:  "GET",
		url:     base + "/ipfs/" + f.cid.String(),
		timeout: r.cfg.callTimeout,
		max:     f.size + 1<<20,
		header:  map[string]string{},
	}
	switch form {
	case "car":
		c.url += "?format=car"
		c.header["Accept"] = "application/vnd.ipld.car"
		c.max = 2*f.size + 1<<20
	case "raw":
		c.url += "?format=raw"
		c.header["Accept"] = "application/vnd.ipld.raw"
		c.max = carfile.MaxBlockSize + 1
	}
	if key != "" {
		c.header["x-pinata-gateway-token"] = key
	}
	a := r.do(ctx, c)
	if !a.ok() {
		return r.short(a)
	}
	got := fmt.Sprintf("HTTP %d, %s, %d bytes", a.status, a.header.Get("Content-Type"), len(a.body))
	var verdict string
	switch form {
	case "car":
		verdict = r.checkCAR(a.body, f)
	case "raw":
		if err := carfile.VerifyBlock(f.cid, a.body); err != nil {
			verdict = "not the root block: " + err.Error()
		} else {
			verdict = "the root block, verified"
		}
	default:
		verdict = r.checkBytes(ctx, a.body, f)
	}
	r.logf("%s: %s", c.name, verdict)
	return got + ": " + verdict
}

func (r *liveRun) checkCAR(body []byte, f *liveFile) string {
	s, err := carfile.NewSpool(r.tmp)
	if err != nil {
		r.fatalf("%v", err)
	}
	defer s.Close()
	s.SetLimit(2*f.size + 1<<20)
	if err := carfile.ReadCAR(bytes.NewReader(body), s, f.cid); err != nil {
		return "not a CAR that verifies: " + err.Error()
	}
	st, err := carfile.Walk(f.cid, s, nil)
	if err != nil {
		return "a CAR, but the DAG is incomplete: " + err.Error()
	}
	return fmt.Sprintf("a CAR, every block verified, DAG complete (%d blocks)", st.Blocks)
}

func (r *liveRun) checkBytes(ctx context.Context, body []byte, f *liveFile) string {
	if int64(len(body)) != f.size {
		return fmt.Sprintf("%d bytes, the file has %d", len(body), f.size)
	}
	p := filepath.Join(r.tmp, "gateway-"+f.cid.String()+".bin")
	if err := os.WriteFile(p, body, 0o600); err != nil {
		r.fatalf("%v", err)
	}
	defer os.Remove(p)
	s, prof, err := rebuild.Rebuild(ctx, p, f.cid, r.tmp)
	if err != nil {
		return "the bytes do not re-chunk to the CID: " + err.Error()
	}
	s.Close()
	return fmt.Sprintf("the file's bytes; re-chunked with %q they give the CID", prof)
}

// accountTotals is the account's file count and bytes, as the legacy API
// gives them. read is false when they could not be read, and text then
// says why.
type accountTotals struct {
	files, bytes int64
	read         bool
	text         string
}

// totals asks the legacy API for the account's file count and bytes.
func (r *liveRun) totals(ctx context.Context, name string) accountTotals {
	a := r.do(ctx, r.api(name, "GET", "/data/userPinnedDataTotal", nil))
	if !a.ok() {
		return accountTotals{text: r.short(a)}
	}
	t, err := parseTotals(a.body)
	if err != nil {
		r.logf("%s: could not read them: %v", name, err)
		t.text = "unreadable: " + err.Error()
	}
	return t
}

// parseTotals reads pin_count and pin_size_total, as numbers or as strings
// of digits, at the top level or under data: the docs show one shape and
// the SDK another.
func parseTotals(b []byte) (accountTotals, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return accountTotals{}, err
	}
	for _, d := range []any{v, jget(v, "data")} {
		n, nok := jint(jget(d, "pin_count"))
		s, sok := jint(jget(d, "pin_size_total"))
		if nok && sok {
			return accountTotals{files: n, bytes: s, read: true, text: fmt.Sprintf("pin_count %d, pin_size_total %d", n, s)}, nil
		}
	}
	return accountTotals{}, errors.New("no whole-number pin_count and pin_size_total")
}

func jint(v any) (int64, bool) {
	var s string
	switch x := v.(type) {
	case json.Number:
		s = x.String()
	case string:
		s = x
	default:
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n >= 0
}

// fileList is the file list's answer for a CID over every page walked: the
// files listed, whether the first page could be read, how many listed
// files carry other content than the CID asked for, how many pages were
// asked for, and why the walk stopped before the end of the list, if it
// did.
type fileList struct {
	files []fileItem
	read  bool
	other int
	pages int
	short string
}

// complete reports whether the list can be taken as every file the account
// holds under the CID: it was read, it filtered, and its pages were walked
// to the end.
func (l fileList) complete() bool { return l.read && l.other == 0 && l.short == "" }

// caveat says, for a log line or a note, why a read list may not be
// complete, or nothing.
func (l fileList) caveat() string {
	var why []string
	if l.other > 0 {
		why = append(why, fmt.Sprintf("%d listed files carry other CIDs, so the filter may be ignored", l.other))
	}
	if l.short != "" {
		why = append(why, l.short)
	}
	if len(why) == 0 {
		return ""
	}
	return " (" + strings.Join(why, "; ") + ")"
}

// maxListPages is the most pages one file list may take. A list with more
// is not complete.
const maxListPages = 5

// listFiles asks the file list for a CID and follows next_page_token,
// which Pinata's docs show set on every page that holds files, as a cursor
// that names the last file. The walk ends complete only at a page with no
// next_page_token. A page with no files that still gives a token is
// followed like any other, because a list that filters each page after
// cutting it can hold a match on a later page. The walk ends incomplete
// when a page cannot be read, a page gives a next_page_token already used
// or lists a file id already listed, or a fifth page still gives a token. Every page is a
// paced request, every page's files count toward other CIDs, and every
// listed id counts as seen. A list that is not complete is one the delete
// check treats as unable to tell.
func (r *liveRun) listFiles(ctx context.Context, name, c string, quiet bool) fileList {
	want, werr := cid.Decode(c)
	var l fileList
	ids := map[string]bool{}
	used := map[string]bool{}
	token := ""
	texts := 0
	for {
		q := url.Values{"cid": {c}}
		pname := name
		if token != "" {
			q.Set("pageToken", token)
			pname = fmt.Sprintf("%s, page %d", name, l.pages+1)
		}
		call := r.api(pname, "GET", "/v3/files/public?"+q.Encode(), nil)
		call.quiet = quiet
		a := r.do(ctx, call)
		l.pages++
		var files []fileItem
		var next string
		err := a.err
		if err == nil && !a.ok() {
			err = fmt.Errorf("HTTP %d", a.status)
		}
		if err == nil {
			files, next, err = parseFileList(a.body)
			if err != nil {
				r.logf("%s: could not read the list: %v", pname, err)
			}
		}
		if err != nil {
			if l.pages == 1 {
				return fileList{}
			}
			l.short = fmt.Sprintf("page %d could not be read", l.pages)
			break
		}
		l.read = true
		repeated := false
		for _, f := range files {
			r.see(f.id)
			if f.id != "" && ids[f.id] {
				repeated = true
			}
			ids[f.id] = true
			got, err := cid.Decode(f.cid)
			if werr != nil || err != nil || !sameContent(got, want) {
				l.other++
			} else if f.cid != c {
				texts++
			}
		}
		l.files = append(l.files, files...)
		switch {
		case next == "":
			// The end of the list.
		case used[next]:
			l.short = fmt.Sprintf("page %d gives a next_page_token already used", l.pages)
		case repeated:
			l.short = fmt.Sprintf("page %d lists a file id already listed", l.pages)
		case l.pages == maxListPages:
			l.short = fmt.Sprintf("page %d still gives a next_page_token, and more than %d pages are not walked", l.pages, maxListPages)
		default:
			used[next] = true
			token = next
			continue
		}
		break
	}
	if texts > 0 {
		r.logf("%s: %d of %d files listed carry the same content under another CID text than %s", name, texts, len(l.files), c)
	}
	if !l.complete() {
		r.logf("%s: not complete after %d pages%s", name, l.pages, l.caveat())
	}
	return l
}

type uploadAnswer struct {
	id, cid   string
	duplicate *bool
	createdAt string
}

func (u uploadAnswer) dupText() string {
	if u.duplicate == nil {
		return "absent"
	}
	return fmt.Sprint(*u.duplicate)
}

// upload sends f's bytes, streamed out of its CAR, as a public file called
// fileName. The answer's id and CID are logged on a line of their own as
// soon as they arrive. The caller decides when the id counts as seen, so
// the delete path can check its own upload's id against earlier ones. An
// answer without an id gives an empty uploadAnswer.
//
// When the answer has no duplicate flag, which is how Pinata answered each
// new file in the live run of 2026-12-09, the answer's created_at, the time
// the request was sent and the account totals before and after the upload
// are logged together, to show what else tells a new file from an old one.
// None of it decides anything.
func (r *liveRun) upload(ctx context.Context, name string, f *liveFile, cidVersion, fileName string) (uploadAnswer, answer) {
	if r.stopped.Load() {
		return uploadAnswer{}, answer{err: errStopped}
	}
	s, _, err := carfile.IndexCAR(f.carPath)
	if err != nil {
		r.fatalf("%v", err)
	}
	defer s.Close()
	fr, err := carfile.NewFileReaderContext(ctx, f.cid, s)
	if err != nil {
		r.fatalf("%v", err)
	}
	fields := [][2]string{{"network", "public"}, {"name", fileName}, {"cid_version", cidVersion}}
	body, n, ctype, err := uploadBody(fields, fileName, f.mime, fr, fr.Size())
	if err != nil {
		r.fatalf("%v", err)
	}
	before := accountTotals{text: "not read, an earlier answer carried the flag"}
	if !r.flagSeen.Load() {
		before = r.totals(ctx, name+": account totals before")
	}
	r.logf("%s: sending %d bytes as %s, named %s, cid_version %s", name, fr.Size(), f.mime, fileName, cidVersion)
	sentAt := time.Now().UTC()
	a := r.do(ctx, call{
		name: name, method: "POST", url: r.cfg.uploads + "/v3/files",
		body: body, length: n, ctype: ctype, auth: r.cfg.token,
		timeout: r.cfg.sendTimeout, max: 1 << 20,
	})
	var up uploadAnswer
	if a.ok() {
		up, err = parseUpload(a.body)
		if err != nil {
			r.logf("%s: could not read the answer: %v", name, err)
		}
	}
	switch {
	case up.id != "":
		r.logf("%s: UPLOADED file id %s, CID %s, named %s, duplicate flag %s", name, up.id, up.cid, fileName, up.dupText())
		if up.duplicate != nil {
			r.flagSeen.Store(true)
			return up, a
		}
		after := r.totals(ctx, name+": account totals after")
		created := up.createdAt
		if created == "" {
			created = "(absent)"
		}
		r.logf("%s: no duplicate flag in the answer; for comparison only: created_at %s, request sent at %s; account totals before %s, after %s",
			name, created, sentAt.Format("2006-01-02T15:04:05.000Z"), before.text, after.text)
		return up, a
	case a.sent:
		r.logf("%s: NO FILE ID in the answer (%s); a file named %s may still exist in the account", name, r.short(a), fileName)
	}
	return uploadAnswer{}, a
}

// uploadBody builds a multipart body with fields and then the file part,
// and returns it with its exact length, so the upload is not sent chunked.
// The file's bytes are read from file as the body is sent.
func uploadBody(fields [][2]string, filename, partType string, file io.Reader, size int64) (io.Reader, int64, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return nil, 0, "", err
		}
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, filename))
	h.Set("Content-Type", partType)
	if _, err := mw.CreatePart(h); err != nil {
		return nil, 0, "", err
	}
	head := buf.Len()
	if err := mw.Close(); err != nil {
		return nil, 0, "", err
	}
	all := buf.Bytes()
	pre, tail := all[:head], all[head:]
	body := io.MultiReader(bytes.NewReader(pre), io.LimitReader(file, size), bytes.NewReader(tail))
	return body, int64(len(pre)) + size + int64(len(tail)), mw.FormDataContentType(), nil
}

// pinataProfile returns the cid_version Pinata documents for the rebuild
// profile that reproduced c from a file of size bytes, or "" if Pinata
// offers no such profile. Every Pinata profile hashes with sha2-256.
func pinataProfile(c cid.Cid, profile string, size int64) string {
	if c.Prefix().MhType != multihash.SHA2_256 {
		return ""
	}
	if c.Type() == cid.Raw {
		// A file that fits in one chunk, imported with raw leaves, is a
		// single raw block.
		switch {
		case c.Version() != 1:
			return ""
		case size <= 256<<10:
			return "v1"
		case size <= 1<<20:
			return "unixfs-v1-2025"
		}
		return ""
	}
	for _, p := range rebuild.Profiles(c) {
		if p.Name != profile || p.Trickle {
			continue
		}
		switch {
		case c.Version() == 0 && !p.RawLeaves && p.ChunkSize == 256<<10 && p.MaxLinks == 174:
			return "v0"
		case c.Version() == 1 && p.RawLeaves && p.ChunkSize == 256<<10 && p.MaxLinks == 174:
			return "v1"
		case c.Version() == 1 && p.RawLeaves && p.ChunkSize == 1<<20 && p.MaxLinks == 1024:
			return "unixfs-v1-2025"
		}
	}
	return ""
}

// call is one HTTP request the run makes.
type call struct {
	name    string
	method  string
	url     string
	body    io.Reader
	length  int64
	ctype   string
	auth    string // the bearer token, if any
	header  map[string]string
	timeout time.Duration
	max     int64 // body bytes kept from the answer
	quiet   bool  // log the answer only if it is not a success
}

type answer struct {
	status int
	header http.Header
	body   []byte
	took   time.Duration
	err    error
	sent   bool // the request went out, whatever came back
}

func (a answer) ok() bool { return a.err == nil && a.status/100 == 2 }

// short is the answer in a few words, for the summary, with secrets
// removed before it is cut.
func (r *liveRun) short(a answer) string {
	if a.err != nil {
		return clip(r.redact("error: "+a.err.Error()), 300)
	}
	return fmt.Sprintf("HTTP %d %s", a.status, clip(r.redact(renderBody(a.body)), 160))
}

// showBody is an answer body for the log, with secrets removed before it
// is cut.
func (r *liveRun) showBody(b []byte) string { return clip(r.redact(renderBody(b)), 700) }

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// api is a call to the Pinata API with the account's token.
func (r *liveRun) api(name, method, path string, jsonBody []byte) call {
	c := call{name: name, method: method, url: r.cfg.api + path, auth: r.cfg.token, timeout: r.cfg.callTimeout, max: 1 << 20}
	if jsonBody != nil {
		c.body = bytes.NewReader(jsonBody)
		c.length = int64(len(jsonBody))
		c.ctype = "application/json"
	}
	return c
}

// do makes one paced request and logs the answer.
func (r *liveRun) do(ctx context.Context, c call) answer {
	if r.stopped.Load() {
		return answer{err: errStopped}
	}
	if err := r.pace.wait(ctx); err != nil {
		return answer{err: err}
	}
	cctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, c.method, c.url, c.body)
	if err != nil {
		r.fatalf("%v", err)
	}
	if c.body != nil && c.length > 0 {
		req.ContentLength = c.length
	}
	if c.ctype != "" {
		req.Header.Set("Content-Type", c.ctype)
	}
	if c.auth != "" {
		req.Header.Set("Authorization", "Bearer "+c.auth)
	}
	for k, v := range c.header {
		req.Header.Set(k, v)
	}
	start := time.Now()
	resp, err := r.hc.Do(req)
	if err != nil {
		a := answer{err: err, took: time.Since(start), sent: true}
		r.logf("%s: error after %s: %v", c.name, a.took.Round(time.Millisecond), err)
		return a
	}
	defer resp.Body.Close()
	b, rerr := io.ReadAll(io.LimitReader(resp.Body, c.max+1))
	a := answer{status: resp.StatusCode, header: resp.Header, body: b, took: time.Since(start), err: rerr, sent: true}
	cut := int64(len(b)) > c.max
	if cut {
		a.body = b[:c.max]
	}
	r.trackRate(resp.Header)
	if !c.quiet || !a.ok() {
		r.logf("%s: %s", c.name, r.describe(a, cut))
	}
	if why := limitAnswer(a, c.auth != "" && c.auth == r.cfg.token); why != "" {
		r.logf("%s: all answer headers: %s", c.name, headerDump(resp.Header))
		r.stop(fmt.Sprintf("%s: %s", c.name, why))
	}
	return a
}

// limitAnswer says why an answer means the account is being limited or is
// at a plan limit, or returns "". A refusal of the run's own token that
// speaks of a limit, quota or plan counts too, unless it only says the plan
// does not offer the feature asked for.
func limitAnswer(a answer, ownToken bool) string {
	switch a.status {
	case http.StatusTooManyRequests:
		return "HTTP 429, requests are being limited"
	case http.StatusPaymentRequired, http.StatusRequestEntityTooLarge:
		return fmt.Sprintf("HTTP %d, a plan limit", a.status)
	}
	if ownToken && a.status >= 400 && a.status != http.StatusUnauthorized && limitWords.Match(a.body) && !planFeature(a.body) {
		return fmt.Sprintf("HTTP %d that speaks of a limit", a.status)
	}
	return ""
}

var limitWords = regexp.MustCompile(`(?i)limit|quota|exceed|upgrade|plan`)

// planFeature says whether an answer refuses a feature the plan does not
// offer, and says nothing of usage. Pinata's free plan answered pin by CID
// that way in the live run of 2026-12-09: HTTP 403, reason "This feature is
// not supported by the current plan type". Nothing is used up by asking,
// so the run goes on.
func planFeature(body []byte) bool {
	return featureWords.Match(body) && !usageWords.Match(body)
}

var (
	featureWords = regexp.MustCompile(`(?i)not supported by the current plan`)
	usageWords   = regexp.MustCompile(`(?i)limit|quota|exceed`)
)

func (r *liveRun) describe(a answer, cut bool) string {
	var extra []string
	for _, h := range []string{"Location", "Retry-After"} {
		if v := a.header.Get(h); v != "" {
			extra = append(extra, h+": "+v)
		}
	}
	for k, v := range a.header {
		if strings.Contains(strings.ToLower(k), "ratelimit") {
			extra = append(extra, k+": "+strings.Join(v, ","))
		}
	}
	sort.Strings(extra)
	size := fmt.Sprintf("%d bytes", len(a.body))
	if cut {
		size += " (cut)"
	}
	if cl := a.header.Get("Content-Length"); cl != "" {
		size += ", Content-Length " + cl
	}
	s := fmt.Sprintf("HTTP %d in %s, Content-Type %q, %s", a.status, a.took.Round(time.Millisecond), a.header.Get("Content-Type"), size)
	if len(extra) > 0 {
		s += ", " + strings.Join(extra, ", ")
	}
	return s + ": " + r.showBody(a.body)
}

func headerDump(h http.Header) string {
	var parts []string
	for k, v := range h {
		if strings.EqualFold(k, "Set-Cookie") {
			v = []string{"(hidden)"}
		}
		parts = append(parts, k+": "+strings.Join(v, ","))
	}
	sort.Strings(parts)
	return strings.Join(parts, "; ")
}

// renderBody renders an answer body for the log: binary as its length, and
// JSON with any field that could hold a secret hidden. It does not cut the
// text, so the caller can remove secrets before cutting it.
func renderBody(b []byte) string {
	if len(b) == 0 {
		return "(empty)"
	}
	if !isText(b) {
		return fmt.Sprintf("(%d bytes of binary data)", len(b))
	}
	s := strings.TrimSpace(string(b))
	var v any
	if json.Unmarshal(b, &v) == nil {
		if out, hid := scrubJSON(v); hid {
			j, _ := json.Marshal(out)
			s = string(j) + " (fields that could hold a secret hidden)"
		}
	}
	return s
}

// scrubJSON hides the values of fields whose names suggest a secret, such
// as a gateway's access tokens or an API key, and reports whether any were.
func scrubJSON(v any) (any, bool) {
	hid := false
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			if secretField(k) && e != nil {
				if _, isStr := e.(string); isStr {
					out[k] = "(hidden)"
					hid = true
					continue
				}
			}
			var h bool
			out[k], h = scrubJSON(e)
			hid = hid || h
		}
		return out, hid
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			var h bool
			out[i], h = scrubJSON(e)
			hid = hid || h
		}
		return out, hid
	}
	return v, false
}

func secretField(k string) bool {
	k = strings.ToLower(k)
	switch k {
	case "value", "key", "token", "jwt", "access_token", "accesstoken", "scopedkeykey", "email":
		return true
	}
	return strings.Contains(k, "secret") || strings.Contains(k, "password") || strings.HasSuffix(k, "_key") || strings.HasSuffix(k, "jwt")
}

// secretsFrom lists the strings to remove from the log: the token, each
// part of it, the longer values in its payload (keys, ids, an email), and
// the gateway key. Longer ones come first, so a whole token is replaced
// before its parts.
func secretsFrom(token, gatewayKey string) []string {
	out := []string{token}
	if gatewayKey != "" {
		out = append(out, gatewayKey)
	}
	parts := strings.Split(token, ".")
	for _, p := range parts {
		if len(p) >= 8 && len(parts) > 1 {
			out = append(out, p)
		}
	}
	if len(parts) == 3 {
		if raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "=")); err == nil {
			var v any
			if json.Unmarshal(raw, &v) == nil {
				var walk func(any)
				walk = func(v any) {
					switch x := v.(type) {
					case map[string]any:
						for _, e := range x {
							walk(e)
						}
					case []any:
						for _, e := range x {
							walk(e)
						}
					case string:
						if len(x) >= 16 || (len(x) >= 6 && strings.Contains(x, "@")) {
							out = append(out, x)
						}
					}
				}
				walk(v)
			}
		}
	}
	n := len(out)
	for i := 0; i < n; i++ {
		if q := url.QueryEscape(out[i]); q != out[i] {
			out = append(out, q)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// tokenShape describes the token without revealing it.
func tokenShape(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return fmt.Sprintf("not a JWT (%d characters, %d dot-separated parts)", len(token), len(parts))
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	var v map[string]any
	if err != nil || json.Unmarshal(raw, &v) != nil {
		return "three dot-separated parts, but the payload does not decode"
	}
	var keys []string
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return "a JWT; payload fields: " + strings.Join(keys, ", ")
}

func tokenKind(s string) string {
	if strings.Count(s, ".") == 2 {
		return "JWT"
	}
	return "string that is not a JWT"
}

func (r *liveRun) redact(s string) string {
	for _, x := range r.secrets {
		s = strings.ReplaceAll(s, x, "<redacted>")
	}
	return s
}

func (r *liveRun) logf(format string, a ...any) {
	r.t.Helper()
	s := r.redact(sprintf(format, a...))
	r.observe(s)
	r.t.Log(s)
}

func (r *liveRun) errorf(format string, a ...any) {
	r.t.Helper()
	s := r.redact(sprintf(format, a...))
	r.observe(s)
	r.t.Error(s)
}

func (r *liveRun) fatalf(format string, a ...any) {
	r.t.Helper()
	s := r.redact(sprintf(format, a...))
	r.observe(s)
	r.t.Fatal(s)
}

func (r *liveRun) observe(s string) {
	if r.cfg.observe != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.cfg.observe(s)
	}
}

// consoleCheck records something the owner should look for in the Pinata
// console, for the end of the summary.
func (r *liveRun) consoleCheck(format string, a ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.console = append(r.console, r.redact(sprintf(format, a...)))
}

func (r *liveRun) note(item int, format string, a ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notes[item] = append(r.notes[item], r.redact(sprintf(format, a...)))
}

func (r *liveRun) see(id string) {
	if id == "" {
		return
	}
	r.mu.Lock()
	r.seen[id] = true
	r.mu.Unlock()
}

func (r *liveRun) wasSeen(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seen[id]
}

func (r *liveRun) stop(why string) {
	r.mu.Lock()
	if r.stopMsg == "" {
		r.stopMsg = why
	}
	r.mu.Unlock()
	r.stopped.Store(true)
}

func (r *liveRun) trackRate(h http.Header) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, v := range h {
		l := strings.ToLower(k)
		if strings.Contains(l, "ratelimit") || l == "retry-after" {
			r.rate[k] = strings.Join(v, ",")
		}
	}
}

func (r *liveRun) summary() {
	r.mu.Lock()
	stopMsg := r.stopMsg
	var rate []string
	for k, v := range r.rate {
		rate = append(rate, k+"="+v)
	}
	r.mu.Unlock()
	sort.Strings(rate)
	if stopMsg != "" {
		r.note(6, "the run STOPPED: %s (any answer behind it is logged above)", stopMsg)
		r.errorf("stopped: %s", stopMsg)
	} else {
		r.note(6, "no 429 or plan-limit answer seen; none was provoked")
	}
	if len(rate) > 0 {
		r.note(6, "rate-limit headers last seen: %s", strings.Join(rate, ", "))
	} else {
		r.note(6, "no rate-limit or Retry-After header in any answer")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	b.WriteString("SUMMARY of the unverified items")
	for _, i := range []int{1, 2, 3, 4, 5, 6, 7, 8, 0} {
		label := fmt.Sprintf("%d. ", i)
		if i == 0 {
			label = "Also, "
		}
		fmt.Fprintf(&b, "\n%s%s:", label, pinataItems[i])
		if len(r.notes[i]) == 0 {
			b.WriteString("\n   not checked: the run stopped before it")
		}
		for _, n := range r.notes[i] {
			b.WriteString("\n   - " + n)
		}
	}
	b.WriteString("\nFor the owner to check in the Pinata console:")
	if len(r.console) == 0 {
		b.WriteString("\n   nothing")
	}
	for _, c := range r.console {
		b.WriteString("\n   - " + c)
	}
	s := r.redact(b.String())
	if r.cfg.observe != nil {
		r.cfg.observe(s)
	}
	r.t.Log(s)
}

// pacer spaces the starts of requests, across goroutines.
type pacer struct {
	mu    sync.Mutex
	every time.Duration
	next  time.Time
}

func (p *pacer) wait(ctx context.Context) error {
	p.mu.Lock()
	at := p.next
	if now := time.Now(); at.Before(now) {
		at = now
	}
	p.next = at.Add(p.every)
	p.mu.Unlock()
	t := time.NewTimer(time.Until(at))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// The answers are read leniently: each parser looks in the places the docs
// and the SDK disagree about, and the raw body is always logged first.

type fileItem struct{ id, cid, name, cidVersion string }

// parseFileList returns the files listed and the next_page_token, which is
// empty when the answer says there are no more pages.
func parseFileList(b []byte) ([]fileItem, string, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, "", err
	}
	d := jget(v, "data")
	list, ok := jarr(d, "files")
	if !ok {
		if list, ok = jarr(v, "files"); !ok {
			return nil, "", errors.New("no files array in data.files or files")
		}
		d = v
	}
	next := jstr(d, "next_page_token")
	if t := jget(d, "next_page_token"); t != nil && next == "" {
		if _, isStr := t.(string); !isStr {
			next = fmt.Sprint(t)
		}
	}
	var out []fileItem
	for _, e := range list {
		out = append(out, fileItem{id: jstr(e, "id"), cid: jstr(e, "cid"), name: jstr(e, "name"), cidVersion: jstr(e, "cid_version")})
	}
	return out, next, nil
}

func parseUpload(b []byte) (uploadAnswer, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return uploadAnswer{}, err
	}
	d := jget(v, "data")
	if d == nil {
		d = v
	}
	u := uploadAnswer{id: jstr(d, "id"), cid: jstr(d, "cid"), createdAt: jstr(d, "created_at")}
	// The v3 upload answer spells the flag is_duplicate; the legacy
	// pinFileToIPFS answer spelled it isDuplicate. Either one true makes it
	// a duplicate; it is false only if one says false and neither says
	// true.
	for _, k := range []string{"is_duplicate", "isDuplicate"} {
		x, ok := jget(d, k).(bool)
		switch {
		case !ok:
		case x || u.duplicate == nil:
			u.duplicate = &x
		}
	}
	if u.id == "" || u.cid == "" {
		return u, errors.New("no id or cid in the answer")
	}
	return u, nil
}

type pinJob struct{ id, cid, status string }

func parsePinJob(b []byte) (pinJob, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return pinJob{}, err
	}
	d := jget(v, "data")
	if d == nil {
		d = v
	}
	j := jobFrom(d)
	if j.id == "" {
		return j, errors.New("no id in the answer")
	}
	return j, nil
}

func parsePinQueue(b []byte) ([]pinJob, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	for _, path := range [][]string{{"data", "jobs"}, {"data", "rows"}, {"rows"}, {"jobs"}} {
		if list, ok := jarr(v, path...); ok {
			var out []pinJob
			for _, e := range list {
				out = append(out, jobFrom(e))
			}
			return out, nil
		}
	}
	return nil, errors.New("no jobs array in data.jobs, data.rows, rows or jobs")
}

func jobFrom(e any) pinJob {
	j := pinJob{id: jstr(e, "id"), cid: jstr(e, "cid"), status: jstr(e, "status")}
	if j.cid == "" {
		j.cid = jstr(e, "ipfs_pin_hash")
	}
	return j
}

type gatewayItem struct {
	id, domain string
	restrict   any
	custom     []any
}

func parseGateways(b []byte) ([]gatewayItem, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	for _, path := range [][]string{{"data", "rows"}, {"data", "gateways"}, {"rows"}, {"data"}} {
		if list, ok := jarr(v, path...); ok {
			var out []gatewayItem
			for _, e := range list {
				g := gatewayItem{id: jstr(e, "id"), domain: jstr(e, "domain"), restrict: jget(e, "restrict")}
				g.custom, _ = jarr(e, "custom_domains")
				if g.domain != "" {
					out = append(out, g)
				}
			}
			return out, nil
		}
	}
	return nil, errors.New("no gateway array in data.rows, data.gateways, rows or data")
}

// gatewayFromAPI turns a domain from the gateway list into a base URL: a
// single label is a subdomain of mypinata.cloud, and anything that is not
// a host name is refused.
func gatewayFromAPI(domain string) (string, bool) {
	h := strings.ToLower(strings.TrimSpace(domain))
	if !strings.Contains(h, ".") {
		h += ".mypinata.cloud"
	}
	if len(h) > maxGatewayLen || !isHostName(h) {
		return "", false
	}
	return "https://" + h, true
}

func jget(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func jstr(v any, path ...string) string {
	s, _ := jget(v, path...).(string)
	return s
}

func jarr(v any, path ...string) ([]any, bool) {
	a, ok := jget(v, path...).([]any)
	return a, ok
}

// sameContent reports whether two CIDs name the same block: the same codec
// and multihash, whatever the version and text form.
func sameContent(a, b cid.Cid) bool {
	return a.Type() == b.Type() && string(a.Hash()) == string(b.Hash())
}

func countSame(files []fileItem, c cid.Cid) int { return len(sameIn(files, c)) }

func nfiles(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

func cidTexts(files []fileItem) string {
	if len(files) == 0 {
		return "nothing"
	}
	var out []string
	for _, f := range files {
		if !containsString(out, f.cid) {
			out = append(out, f.cid)
		}
	}
	return strings.Join(out, ", ")
}

func sameIn(files []fileItem, c cid.Cid) []fileItem {
	var out []fileItem
	for _, f := range files {
		if fc, err := cid.Decode(f.cid); err == nil && sameContent(fc, c) {
			out = append(out, f)
		}
	}
	return out
}

// cidForms gives a CID's CIDv0 form, where it has one, and its CIDv1 form.
func cidForms(c cid.Cid) string {
	v1 := cid.NewCidV1(c.Type(), c.Hash()).String()
	if c.Type() == cid.DagProtobuf && c.Prefix().MhType == multihash.SHA2_256 {
		return "v0 " + cid.NewCidV0(c.Hash()).String() + ", v1 " + v1
	}
	return "v1 " + v1
}

func textForm(orig cid.Cid, answer string) string {
	if answer == orig.String() {
		return "the same text"
	}
	return "another text form, " + answer
}

func hasProfile(files []*liveFile, p string) bool {
	for _, f := range files {
		if f.pinata == p {
			return true
		}
	}
	return false
}

func contains(files []*liveFile, f *liveFile) bool {
	for _, x := range files {
		if x == f {
			return true
		}
	}
	return false
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func keyText(key string) string {
	if key == "" {
		return "no gateway key"
	}
	return "with the gateway key"
}

// randomCID names a block nobody has.
func randomCID() cid.Cid {
	b := make([]byte, 32)
	rand.Read(b)
	return cid.NewCidV0(must(multihash.Sum(append([]byte("repinit live check "), b...), multihash.SHA2_256, -1)))
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

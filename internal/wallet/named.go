package wallet

// Named files are written from verified blocks, so each is exactly the
// content of its CID, under <fingerprint>_<role>.<ext> in media/. The
// extension comes from the file's own first bytes through the program's
// fixed table; the declared mediaType is a hint (decision 9). Nothing taken
// from metadata goes into a file name.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/carfile"
	"github.com/crypto2099/repinit/internal/fsutil"
	"github.com/crypto2099/repinit/internal/manifest"
	"github.com/crypto2099/repinit/internal/mediatype"
	"github.com/crypto2099/repinit/internal/netutil"
)

// Statuses of a reference in index.csv.
const (
	stSaved       = "saved"
	stSameAsImage = "same content as the image"
	stInline      = "saved from the metadata (data: URI)"
	stWeb         = "web copy saved, not verifiable"
	stWebFailed   = "web copy failed"
	stWebOff      = "web link, not fetched"
	stArweave     = "Arweave, not fetched"
	stFolder      = "folder: kept as a CAR, no named file"
	stNotFile     = "not a file: kept as a CAR, no named file"
	stUnreadable  = "reference could not be read"
	stNoName      = "fingerprint differs from Koios's: not named"
	stBackupFail  = "backup failed"
	stBigger      = "left out: larger than its first block says"
	stNotBacked   = "not backed up yet"
	stNotRead     = "backed up, but the file could not be read"
)

type indexRow struct {
	File        string
	Fingerprint string
	PolicyID    string
	AssetName   string
	Name        string
	Role        string
	Field       string
	Reference   string
	Target      string
	Content     string
	Status      string
	Type        string
	Basis       string
	Declared    string
	TypeNote    string
	Bytes       int64
	Script      bool
	Extra       bool
	Note        string
}

type namer struct {
	dir    string
	m      *manifest.Manifest
	p      *bplan
	checks map[string]*checkRec
	sel    *selection
	web    bool
	out    io.Writer

	// written maps a content key (a canonical CID, or the hash of inline
	// data) to the first file written with it, so others are hard links.
	written map[string]string
	// claimed maps each name used in this run to its content key, so two
	// contents never share a name.
	claimed map[string]string
	client  *http.Client
	// stopped is the error that ends the run: a full disk, after which
	// every write would fail the same way.
	stopped error
}

// savedImage is an asset's image as it was saved: its content key and file.
type savedImage struct{ content, file string }

func (n *namer) run(ctx context.Context) ([]indexRow, error) {
	media := filepath.Join(n.dir, mediaDirName)
	if err := os.MkdirAll(media, 0o755); err != nil {
		return nil, err
	}
	n.written = map[string]string{}
	n.claimed = map[string]string{}
	// Images go first, so a files entry with the content of an image that
	// was saved points at it instead of being written again. The rows keep
	// the references' order.
	order := make([]int, 0, len(n.p.refs))
	for i, r := range n.p.refs {
		if r.role == roleImage {
			order = append(order, i)
		}
	}
	for i, r := range n.p.refs {
		if r.role != roleImage {
			order = append(order, i)
		}
	}
	images := map[int]savedImage{}
	others := map[int]int{}
	rows := make([]indexRow, len(n.p.refs))
	for _, i := range order {
		r := n.p.refs[i]
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rec := n.p.records[r.asset]
		row := indexRow{
			Fingerprint: rec.Fingerprint, PolicyID: rec.PolicyID, AssetName: rec.AssetName,
			Name: rec.Name, Role: r.role, Field: r.field, Reference: r.written,
			Target: r.key, Declared: r.declared, Extra: r.extra,
		}
		if r.class != "ipfs" {
			row.Reference = clipRef(r.value)
		}
		base := ""
		if rec.FingerprintMatches && validFingerprint.MatchString(rec.Fingerprint) {
			base = rec.Fingerprint + "_" + roleName(r, others)
		}
		img, hasImage := images[r.asset]
		if !hasImage {
			img = savedImage{}
		}
		n.one(ctx, r, &row, base, img)
		if n.stopped != nil {
			// Nothing more is written, and the row is not marked: the next
			// run writes the rest.
			return nil, n.stopped
		}
		if r.role == roleImage && r.item <= 0 && !hasImage && (row.Status == stSaved || row.Status == stInline) {
			images[r.asset] = savedImage{content: n.contentOf(r), file: row.File}
		}
		rows[i] = row
	}
	return rows, nil
}

var validFingerprint = regexp.MustCompile(`^asset1[02-9ac-hj-np-z]{38}$`)

// roleName is the part of the file name after the fingerprint.
func roleName(r bref, others map[int]int) string {
	var s string
	switch r.role {
	case roleImage:
		s = "image"
	case roleLogo:
		s = "logo"
	case roleFile:
		s = "file" + strconv.Itoa(r.n)
	default:
		others[r.asset]++
		s = "other" + strconv.Itoa(others[r.asset])
	}
	if r.item >= 0 {
		s += "-" + strconv.Itoa(r.item)
	}
	return s
}

// contentOf is what a reference's content is known by: the canonical CID
// at its target's end, or for inline data its value.
func (n *namer) contentOf(r bref) string {
	switch r.class {
	case "ipfs":
		return n.sel.end[r.key]
	case "data":
		return "data:" + r.value
	}
	return ""
}

func (n *namer) one(ctx context.Context, r bref, row *indexRow, base string, image savedImage) {
	switch r.class {
	case "ipfs":
	case "data":
		n.inline(r, row, base)
		return
	case "web":
		n.webCopy(ctx, r, row, base)
		return
	case "arweave":
		row.Status = stArweave
		return
	default:
		row.Status = stUnreadable
		return
	}
	if r.pathErr != "" {
		row.Status, row.Note = stUnreadable, r.pathErr
		return
	}
	state := n.sel.state[r.key]
	chk := n.checks[r.key]
	if chk != nil {
		row.Bytes = int64(chk.Size)
		if chk.Routing != nil {
			row.Note = announcedBy(*chk.Routing)
		}
	}
	if n.sel.bigger[r.key] && (state == selTooLarge || state == selTooBig) {
		if state == selTooBig {
			row.Status = stBigger + ": too large for the format of this drive"
		} else {
			row.Status = stBigger + fmt.Sprintf(": an earlier run stopped at the %s limit", human(n.sel.capFor(r)))
		}
		return
	}
	switch state {
	case selBackup:
	case selListed:
		row.Status = selListed
		return
	case selTooLarge:
		row.Status = fmt.Sprintf("left out: %s is over the %s limit", human(int64(chk.DAGBytes)), human(n.sel.capFor(r)))
		return
	case selTooBig:
		row.Status = fmt.Sprintf("left out: %s is too large for the format of this drive", human(int64(chk.DAGBytes)))
		return
	case selNotFound:
		row.Status = "not found"
		if chk != nil && chk.Missing != "" && chk.Missing != chk.Root {
			row.Note = joinNote(row.Note, "missing block "+chk.Missing)
		}
		return
	case selPath:
		row.Status = "path not followed: " + chk.PathError
		return
	case selLimited:
		row.Status = "not answered: a gateway refused for coming too soon, could not be reached, or had a server error; the next run asks again"
		return
	case selNotFile:
		row.Status = "not a file or folder: " + chk.Kind
		return
	}
	if r.role == roleOther && !r.chosen {
		// Its content is backed up for another reference of the wallet,
		// but this one was not asked for.
		row.Status = selListed
		return
	}
	content := n.sel.end[r.key]
	row.Content = content
	if r.role == roleFile && content != "" && content == image.content {
		row.Status, row.File = stSameAsImage, image.file
		return
	}
	pin := n.pinFor(chk.End)
	if pin == nil || pin.Backup == nil {
		row.Status = stNotBacked
		return
	}
	if pin.Backup.Status != manifest.BackupOK {
		row.Status = stBackupFail
		if len(pin.Backup.Attempts) > 0 {
			if a, ok := tellingAttempt(pin.Backup.Attempts, Advice{}); ok {
				row.Note = joinNote(row.Note, a.Source+": "+a.Error)
			}
		}
		return
	}
	switch chk.Kind {
	case "file":
	case "directory", "directory, sharded":
		row.Status, row.File = stFolder, pin.Backup.CAR
		return
	default:
		row.Status, row.File = stNotFile, pin.Backup.CAR
		return
	}
	if base == "" {
		row.Status = stNoName
		return
	}
	end, _ := cid.Decode(chk.End)
	n.fromCAR(ctx, row, base, pin, end, r.declared)
}

func (n *namer) pinFor(end string) *manifest.Pin {
	var out *manifest.Pin
	c, err := cid.Decode(end)
	if err != nil {
		return nil
	}
	want := canonical(c)
	n.m.View(func(m *manifest.Manifest) {
		if p := m.Get(end); p != nil {
			out = p
			return
		}
		for _, p := range m.Pins {
			if pc, err := cid.Decode(p.CID); err == nil && canonical(pc) == want {
				out = p
				return
			}
		}
	})
	return out
}

func (n *namer) fromCAR(ctx context.Context, row *indexRow, base string, pin *manifest.Pin, end cid.Cid, declared string) {
	s, _, err := carfile.IndexCAR(n.m.AbsPath(pin.Backup.CAR))
	if err != nil {
		row.Status, row.Note = stNotRead, joinNote(row.Note, netutil.Clean(err.Error(), 200))
		return
	}
	defer s.Close()
	fr, err := carfile.NewFileReaderContext(ctx, end, s)
	if err != nil {
		row.Status, row.Note = stNotRead, joinNote(row.Note, netutil.Clean(err.Error(), 200))
		return
	}
	head := make([]byte, mediatype.HeadSize)
	k, err := io.ReadFull(fr, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		row.Status, row.Note = stNotRead, joinNote(row.Note, netutil.Clean(err.Error(), 200))
		return
	}
	head = head[:k]
	d := mediatype.Decide(head, declared)
	setType(row, d)
	row.Bytes = fr.Size()
	// Each call reads the file from its first block again, as write may
	// compare it with a file already there before writing it.
	name, err := n.write(base, d.Ext, canonical(end), func(w io.Writer) error {
		fr, err := carfile.NewFileReaderContext(ctx, end, s)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, fr)
		return err
	})
	if err != nil {
		row.Status, row.Note = stNotRead, joinNote(row.Note, netutil.Clean(err.Error(), 200))
		return
	}
	row.Status, row.File = stSaved, mediaDirName+"/"+name
	noteRenamed(row, base+d.Ext, name)
}

// noteRenamed notes a file saved under a second name because another
// content of the asset took the first.
func noteRenamed(row *indexRow, want, got string) {
	if want != got {
		row.Note = joinNote(row.Note, "saved as "+got+": another reference of this asset has other content under "+want)
	}
}

func setType(row *indexRow, d mediatype.Result) {
	row.Type, row.Basis, row.Script = d.Type, string(d.Basis), d.Script
	switch {
	case d.Basis == mediatype.BasisDeclared:
		row.TypeNote = "named from the declared type; the content has no signature to confirm it"
	case d.Contradicted:
		row.TypeNote = "the declared type is not what the content is"
	case d.Differs:
		row.TypeNote = "the content is another type than declared"
	case d.Basis == mediatype.BasisNone:
		row.TypeNote = "type not known"
	}
	if d.Script {
		row.TypeNote = joinNote(row.TypeNote, "can run script when opened in a browser")
	}
}

// write saves content under base+ext and returns the name it used. fill
// writes the content and may be called more than once.
//
//   - A name another content took in this run gets a numbered second name,
//     base_2+ext, so two contents never share a file.
//   - A file already there from an earlier run is kept only when its bytes
//     are the content's; otherwise it is replaced.
//   - Content already saved in this run becomes a hard link to that file,
//     or a copy where the disk has no hard links.
//
// Files are written through a temporary file beside them.
func (n *namer) write(base, ext, content string, fill func(io.Writer) error) (string, error) {
	name, err := n.writeFile(base, ext, content, fill)
	if err != nil && fsutil.IsDiskFull(err) && n.stopped == nil {
		n.stopped = fmt.Errorf("%w: %v", fsutil.ErrDiskFull, err)
	}
	return name, err
}

func (n *namer) writeFile(base, ext, content string, fill func(io.Writer) error) (string, error) {
	name := base + ext
	for k := 2; ; k++ {
		c, ok := n.claimed[name]
		if !ok {
			break
		}
		if c == content {
			return name, nil
		}
		name = base + "_" + strconv.Itoa(k) + ext
	}
	media := filepath.Join(n.dir, mediaDirName)
	final := filepath.Join(media, name)
	first, saved := n.written[content]
	if fi, err := os.Lstat(final); err == nil && fi.Mode().IsRegular() {
		keep := false
		if saved {
			if ff, err := os.Stat(first); err == nil && os.SameFile(fi, ff) {
				keep = true
			}
		}
		if !keep {
			if keep, err = sameContent(final, fill); err != nil {
				return "", err
			}
		}
		if keep {
			n.saved(name, content, final)
			return name, nil
		}
	}
	if saved {
		tmp := filepath.Join(media, ".named-link")
		os.Remove(tmp)
		if err := os.Link(first, tmp); err == nil {
			if err := fsutil.Rename(tmp, final); err != nil {
				os.Remove(tmp)
				return "", err
			}
			n.saved(name, content, final)
			return name, nil
		}
		fill = func(w io.Writer) error {
			src, err := os.Open(first)
			if err != nil {
				return err
			}
			defer src.Close()
			_, err = io.Copy(w, src)
			return err
		}
	}
	f, err := createTemp(media, ".named-*")
	if err != nil {
		return "", err
	}
	if err := fill(f); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	if err := fsutil.Rename(f.Name(), final); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	n.saved(name, content, final)
	return name, nil
}

func (n *namer) saved(name, content, final string) {
	n.claimed[name] = content
	if _, ok := n.written[content]; !ok {
		n.written[content] = final
	}
}

// tempFile is the file a named file is written through.
type tempFile interface {
	io.WriteCloser
	Name() string
}

// createTemp makes the temporary file beside the named ones. A test
// replaces it to fill the disk.
var createTemp = func(dir, pattern string) (tempFile, error) { return os.CreateTemp(dir, pattern) }

var errDiffers = errors.New("the file differs")

// cmpWriter compares what is written to it with a reader.
type cmpWriter struct {
	r   io.Reader
	buf []byte
}

func (c *cmpWriter) Write(p []byte) (int, error) {
	if cap(c.buf) < len(p) {
		c.buf = make([]byte, len(p))
	}
	b := c.buf[:len(p)]
	if _, err := io.ReadFull(c.r, b); err != nil || !bytes.Equal(b, p) {
		return 0, errDiffers
	}
	return len(p), nil
}

// sameContent says the file at path holds exactly what fill writes.
func sameContent(path string, fill func(io.Writer) error) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, nil
	}
	defer f.Close()
	cw := &cmpWriter{r: bufio.NewReader(f)}
	if err := fill(cw); err != nil {
		if errors.Is(err, errDiffers) {
			return false, nil
		}
		return false, err
	}
	var one [1]byte
	_, err = io.ReadFull(cw.r, one[:])
	return errors.Is(err, io.EOF), nil
}

// inline saves a data: URI's content. It is on chain already, so there is
// nothing to back up or pin.
func (n *namer) inline(r bref, row *indexRow, base string) {
	if r.role == roleOther && !r.chosen {
		row.Status = selListed
		return
	}
	data, mt, err := decodeDataURI(r.value)
	if err != nil {
		row.Status, row.Note = stUnreadable, err.Error()
		return
	}
	declared := r.declared
	if declared == "" {
		declared = mt
	}
	row.Declared, row.Bytes = declared, int64(len(data))
	if base == "" {
		row.Status = stNoName
		return
	}
	d := mediatype.Decide(data[:min(len(data), mediatype.HeadSize)], declared)
	setType(row, d)
	name, err := n.write(base, d.Ext, "data:"+r.value, func(w io.Writer) error { _, err := w.Write(data); return err })
	if err != nil {
		row.Status, row.Note = stUnreadable, netutil.Clean(err.Error(), 200)
		return
	}
	row.Status, row.File = stInline, mediaDirName+"/"+name
	noteRenamed(row, base+d.Ext, name)
}

// decodeDataURI reads data:[<type>][;base64],<data> (RFC 2397).
func decodeDataURI(v string) ([]byte, string, error) {
	if strings.HasSuffix(v, "…") {
		return nil, "", errors.New("the data: URI was too long to keep in the scan's record")
	}
	if len(v) < 5 || !strings.EqualFold(v[:5], "data:") {
		return nil, "", errors.New("not a data: URI")
	}
	rest := v[5:]
	meta, body, ok := strings.Cut(rest, ",")
	if !ok {
		return nil, "", errors.New("the data: URI has no comma before its content")
	}
	parts := strings.Split(meta, ";")
	mt := strings.TrimSpace(parts[0])
	b64 := false
	for _, p := range parts[1:] {
		if strings.EqualFold(strings.TrimSpace(p), "base64") {
			b64 = true
		}
	}
	if b64 {
		clean := strings.Map(func(r rune) rune {
			if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
				return -1
			}
			return r
		}, body)
		if strings.Contains(clean, "%") {
			if u, err := url.PathUnescape(clean); err == nil {
				clean = u
			}
		}
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			if data, err := enc.DecodeString(clean); err == nil {
				return data, mt, nil
			}
		}
		return nil, "", errors.New("the data: URI's base64 does not decode")
	}
	data, err := url.PathUnescape(body)
	if err != nil {
		return []byte(body), mt, nil
	}
	return []byte(data), mt, nil
}

func joinNote(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "; " + b
}

// clipRef shortens a reference that is not IPFS for the index.
func clipRef(v string) string {
	if strings.HasPrefix(strings.ToLower(v), "data:") {
		head, _, _ := strings.Cut(v, ",")
		return head + ",…"
	}
	return netutil.Clean(v, 300)
}

var csvHeader = []string{
	"file", "fingerprint", "policy_id", "asset_name_hex", "name", "role", "field",
	"reference", "content_cid", "status", "type", "type_from", "declared_type",
	"type_note", "bytes", "can_run_script", "in_datum_extra", "note",
}

// writeIndex writes index.csv: one row per reference of every asset.
func writeIndex(dir string, rows []indexRow) error {
	return writeCSV(filepath.Join(dir, indexName), csvHeader, len(rows), func(i int) []string {
		r := rows[i]
		return []string{
			r.File, r.Fingerprint, r.PolicyID, r.AssetName, r.Name, r.Role, r.Field,
			r.Reference, r.Content, r.Status, r.Type, r.Basis, r.Declared,
			r.TypeNote, strconv.FormatInt(r.Bytes, 10), yes(r.Script), yes(r.Extra), r.Note,
		}
	})
}

// writeOthers writes others.csv: every IPFS reference outside image, files
// and logo, with what the check found, for the user to decide. Its first
// column is what -other takes.
func writeOthers(dir string, p *bplan, checks map[string]*checkRec) error {
	type row struct {
		r   bref
		chk *checkRec
	}
	var rows []row
	for _, r := range p.refs {
		if r.role == roleOther && r.class == "ipfs" && r.key != "" {
			rows = append(rows, row{r, checks[r.key]})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].r.key < rows[j].r.key })
	header := []string{"reference", "found", "kind", "bytes", "announced", "fingerprint", "name", "field", "in_datum_extra", "as_written"}
	return writeCSV(filepath.Join(dir, othersName), header, len(rows), func(i int) []string {
		r, c := rows[i].r, rows[i].chk
		rec := p.records[r.asset]
		found, kind, size, who := "not checked", "", "", ""
		if c != nil {
			switch {
			case c.Limited:
				found = "not answered"
			case c.PathError != "":
				found = "path not followed"
			case c.Found:
				found, kind, size = "yes", c.Kind, strconv.FormatUint(c.DAGBytes, 10)
			default:
				found = "no"
			}
			if c.Routing != nil {
				who = announcedBy(*c.Routing)
			}
		}
		return []string{r.key, found, kind, size, who, rec.Fingerprint, rec.Name, r.field, yes(r.extra), r.written}
	})
}

func yes(b bool) string {
	if b {
		return "yes"
	}
	return ""
}

// writeCSV writes a CSV through a temporary file. Every cell is cleaned of
// control characters, and one a spreadsheet would read as a formula gets a
// leading apostrophe: names and fields come from whoever minted the token.
func writeCSV(path string, header []string, n int, row func(int) []string) error {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	w.Write(header)
	for i := range n {
		cells := row(i)
		for j, c := range cells {
			cells[j] = safeCell(c)
		}
		w.Write(cells)
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		return err
	}
	return fsutil.Rename(tmp, path)
}

func safeCell(s string) string {
	s = netutil.Clean(s, 2000)
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

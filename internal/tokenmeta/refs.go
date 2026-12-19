package tokenmeta

import (
	"fmt"
	"strings"

	"github.com/ipfs/go-cid"
)

// Class is what kind of place a reference points at.
type Class string

const (
	// ClassIPFS is content named by a CID that parses.
	ClassIPFS Class = "ipfs"
	// ClassIPFSUnreadable says IPFS ("ipfs:" or a gateway's /ipfs/ path) but
	// what follows is not a CID.
	ClassIPFSUnreadable Class = "ipfs-unreadable"
	// ClassData is a data: URI: the content is in the metadata itself.
	ClassData Class = "data"
	// ClassArweave is an ar:// URI.
	ClassArweave Class = "arweave"
	// ClassWeb is an http or https link that is not an IPFS gateway link.
	ClassWeb Class = "web"
	// ClassOther is text that is none of the above.
	ClassOther Class = "other"
	// ClassNotText is a field that holds neither text nor a list of text.
	ClassNotText Class = "not-text"
)

// Forms of an IPFS reference, as written.
const (
	FormIPFS      = "ipfs://"
	FormIPFSIPFS  = "ipfs://ipfs/"
	FormIPFSTwice = "ipfs:// written twice"
	FormIPFSColon = "ipfs: without slashes"
	FormBare      = "bare CID"
	// FormGateway is an http or https link whose path is /ipfs/CID.
	FormGateway = "gateway link, /ipfs/ path"
	// FormSubdomain is an http or https link with the CID as the first
	// label of the host name, followed by "ipfs": https://CID.ipfs.host/.
	FormSubdomain = "gateway link, CID in the host name"
	// notLower is added to a form whose scheme or "ipfs" part was not
	// written in lower case.
	notLower = " (not in lower case)"
)

// Ref is one reference parsed and classified.
type Ref struct {
	Class Class
	// Form is how an IPFS reference was written; empty for other classes.
	Form string
	// CID is set for ClassIPFS.
	CID cid.Cid
	// Path is what follows the CID, without the leading slash: the
	// reference points into a folder when it is not empty.
	Path string
	// Dropped says a query string or fragment was removed.
	Dropped bool
	// Host is the host of a gateway or web link.
	Host string
	// DataType is the media type a data: URI declares.
	DataType string
	// Value is the reference as given, with a list joined.
	Value string
}

// ParseRef classifies one reference. The IPFS forms accepted are ipfs://CID,
// ipfs://ipfs/CID, ipfs://ipfs://CID, ipfs:CID, a bare CID, an http or https link whose path is
// /ipfs/CID, and an http or https link whose host name starts with CID.ipfs.
// The scheme and the "ipfs" part may be in any case; a form not written in
// lower case is reported as such. A path after the CID is kept, and a query
// string or fragment is dropped. The CID must parse in every form.
//
// CIP-25 §CDDL, in the list under the links to the CDDL files, requires a
// URI with the ipfs:// scheme and lists a bare CID as invalid. Bare CIDs and
// the other forms are on chain all the same and still name content, so they
// are read and reported as their own forms.
func ParseRef(value string) Ref {
	s := strings.TrimSpace(value)
	lower := strings.ToLower(s)
	r := Ref{Value: value}
	switch {
	case strings.HasPrefix(lower, "ipfs://"):
		rest, form := s[len("ipfs://"):], FormIPFS
		lowerCase := strings.HasPrefix(s, "ipfs://")
		if strings.HasPrefix(strings.ToLower(rest), "ipfs://") {
			lowerCase = lowerCase && strings.HasPrefix(rest, "ipfs://")
			rest, form = rest[len("ipfs://"):], FormIPFSTwice
		} else if strings.HasPrefix(strings.ToLower(rest), "ipfs/") {
			lowerCase = lowerCase && strings.HasPrefix(rest, "ipfs/")
			rest, form = rest[len("ipfs/"):], FormIPFSIPFS
		}
		if !lowerCase {
			form += notLower
		}
		if !r.setIPFS(rest, form) {
			r.Class = ClassIPFSUnreadable
		}
	case strings.HasPrefix(lower, "ipfs:"):
		form := FormIPFSColon
		if !strings.HasPrefix(s, "ipfs:") {
			form += notLower
		}
		if !r.setIPFS(s[len("ipfs:"):], form) {
			r.Class = ClassIPFSUnreadable
		}
	case strings.HasPrefix(lower, "data:"):
		r.Class = ClassData
		t := s[len("data:"):]
		if i := strings.IndexAny(t, ";,"); i >= 0 {
			t = t[:i]
		}
		r.DataType = t
	case strings.HasPrefix(lower, "ar://"):
		r.Class = ClassArweave
	case strings.HasPrefix(lower, "https://"), strings.HasPrefix(lower, "http://"):
		r.parseWeb(s)
	default:
		if !r.setIPFS(s, FormBare) {
			r.Class = ClassOther
		}
	}
	return r
}

// parseWeb reads an http or https link: an IPFS gateway link in path or
// subdomain form, or any other web link.
func (r *Ref) parseWeb(s string) {
	i := strings.Index(s, "//")
	scheme, rest := s[:i], s[i+2:]
	host, path := rest, ""
	if j := strings.IndexAny(rest, "/?#"); j >= 0 {
		host, path = rest[:j], rest[j:]
	}
	r.Host = host
	r.Class = ClassWeb
	lowerCase := scheme == strings.ToLower(scheme)

	if len(path) >= len("/ipfs/") && strings.EqualFold(path[:len("/ipfs/")], "/ipfs/") {
		form := FormGateway
		if !lowerCase || path[:len("/ipfs/")] != "/ipfs/" {
			form += notLower
		}
		if !r.setIPFS(path[len("/ipfs/"):], form) {
			r.Class = ClassIPFSUnreadable
		}
		return
	}

	// The subdomain form: the CID, then "ipfs", then the gateway's own name.
	name := host
	if k := strings.LastIndexByte(name, '@'); k >= 0 {
		name = name[k+1:]
	}
	if k := strings.LastIndexByte(name, ':'); k >= 0 {
		name = name[:k]
	}
	labels := strings.Split(name, ".")
	if len(labels) < 3 || !strings.EqualFold(labels[1], "ipfs") {
		return
	}
	c, err := cid.Decode(labels[0])
	if err != nil {
		return
	}
	form := FormSubdomain
	if !lowerCase || labels[1] != "ipfs" {
		form += notLower
	}
	dropped := false
	if k := strings.IndexAny(path, "?#"); k >= 0 {
		path, dropped = path[:k], true
	}
	r.Class, r.Form, r.CID, r.Path, r.Dropped = ClassIPFS, form, c, strings.TrimLeft(path, "/"), dropped
}

// setIPFS parses rest as CID[/path][?query][#fragment].
func (r *Ref) setIPFS(rest, form string) bool {
	dropped := false
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest, dropped = rest[:i], true
	}
	id, path := rest, ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		id, path = rest[:i], strings.TrimLeft(rest[i:], "/")
	}
	c, err := cid.Decode(id)
	if err != nil {
		return false
	}
	r.Class, r.Form, r.CID, r.Path, r.Dropped = ClassIPFS, form, c, path, dropped
	return true
}

// complete says whether r on its own names something: an IPFS CID, inline
// data, an Arweave URI or a web link.
func (r Ref) complete() bool {
	switch r.Class {
	case ClassIPFS, ClassData, ClassArweave, ClassWeb:
		return true
	}
	return false
}

// Reference is a reference found in one field of a token's metadata.
type Reference struct {
	Ref
	// Field is where it was found: "image", "files[N].src", "logo", or the
	// path of any other field that holds an IPFS reference. A key that
	// appears more than once in one map gets "#2", "#3" and so on from its
	// second appearance.
	Field string
	// List says the value was a list of text.
	List bool
	// Separate says the list held complete references, each recorded on its
	// own rather than joined; Item is the reference's place in the list.
	Separate bool
	Item     int
	// MediaType and Name are what the metadata declares for it: the
	// top-level mediaType for image, and a files entry's mediaType and name
	// for its src.
	MediaType string
	Name      string
	// Extra says the reference was found in a CIP-68 datum's fields after
	// the version, not in the token's metadata. Its Field starts "extra"
	// (the third field) or "datum[N]" (a later one); a metadata key may be
	// named "extra" too, and only this flag tells the two apart.
	Extra bool
}

// Extract reads the references out of a token's metadata (a map). It reads
// image and every files[N].src, as CIP-25 §General structure and CIP-68
// §222 NFT Standard and §444 RFT Standard (each under Metadata) define them;
// logo for a label-333 token (CIP-68 §333 FT Standard, Metadata); and any
// other text anywhere, inside lists, maps and Plutus constructors, that
// parses as an IPFS reference, under its path, so that nothing is missed.
// notes says what was expected and not found, and what could not be read.
func Extract(md Value, label int) (refs []Reference, notes []string) {
	if md.Kind != KindMap {
		return nil, []string{"the metadata is not a map"}
	}
	// seen holds the paths already read, which the walk below skips.
	seen := map[string]bool{}
	read := func(field string, v Value) []Reference {
		s, list, ok := v.Joined()
		if !ok {
			// Not text: record that, and let the walk look inside it.
			return []Reference{{Ref: Ref{Class: ClassNotText, Value: describe(v)}, Field: field, List: list}}
		}
		r := ParseRef(s)
		if list && r.Class != ClassIPFS {
			if items, ok := separate(field, v); ok {
				seen[field] = true
				return items
			}
		}
		if r.Class != ClassIPFSUnreadable {
			seen[field] = true
		}
		return []Reference{{Ref: r, Field: field, List: list}}
	}
	dupNote := func(key string, n int) {
		if n > 1 {
			notes = append(notes, fmt.Sprintf("the key %s appears %d times", key, n))
		}
	}

	images := md.All("image")
	mediaType := ""
	if mt, ok := md.Get("mediaType"); ok {
		mediaType, _, _ = mt.Joined()
	}
	for i, v := range images {
		for _, ref := range read(dupName("image", i), v) {
			ref.MediaType = mediaType
			refs = append(refs, ref)
		}
	}
	dupNote("image", len(images))
	if len(images) == 0 && label != 333 {
		// CIP-68 §333 FT Standard has no image field; every other
		// standard read here requires one.
		notes = append(notes, "no image field")
	}

	all := md.All("files")
	dupNote("files", len(all))
	for k, files := range all {
		base := dupName("files", k)
		if files.Kind != KindList {
			notes = append(notes, base+" is not a list")
			continue
		}
		for i, f := range files.List {
			field := fmt.Sprintf("%s[%d]", base, i)
			if f.Kind != KindMap {
				notes = append(notes, field+" is not a map")
				continue
			}
			srcs := f.All("src")
			if len(srcs) == 0 {
				notes = append(notes, field+" has no src")
				continue
			}
			dupNote(field+".src", len(srcs))
			var mt, name string
			if v, ok := f.Get("mediaType"); ok {
				mt, _, _ = v.Joined()
			}
			if v, ok := f.Get("name"); ok {
				name, _, _ = v.Joined()
			}
			for j, src := range srcs {
				for _, ref := range read(field+"."+dupName("src", j), src) {
					ref.MediaType, ref.Name = mt, name
					refs = append(refs, ref)
				}
			}
		}
	}

	if label == 333 {
		logos := md.All("logo")
		dupNote("logo", len(logos))
		for i, v := range logos {
			refs = append(refs, read(dupName("logo", i), v)...)
		}
	}

	// Anything else that names IPFS content.
	w := walker{seen: seen}
	w.walk("", md, 0)
	return append(refs, w.refs...), append(notes, w.notes...)
}

// ExtractExtra reads the IPFS references out of the fields of a CIP-68 datum
// that follow the version (CIP68.Extra). CIP-68 §Constraints and conditions:
// "The third field allows for arbitrary plutus data", so nothing in them is
// the token's metadata and no key in them has a meaning the standard
// defines. Minters keep file references there all the same (an ADA Handle's
// standard_image, for one), and a backup that left them out would miss them
// without saying so. Any text that parses as an IPFS reference is recorded
// under its path, which starts "extra" for the third field and "datum[N]"
// for the field at index N after it, and is marked Extra.
func ExtractExtra(extra []Value) (refs []Reference, notes []string) {
	w := walker{seen: map[string]bool{}, extra: true}
	for i, v := range extra {
		path := "extra"
		if i > 0 {
			path = fmt.Sprintf("datum[%d]", i+2)
		}
		w.walk(path, v, 0)
	}
	return w.refs, w.notes
}

// walker finds text that parses as an IPFS reference anywhere inside a
// value: in lists, maps and Plutus constructors.
type walker struct {
	// seen holds the paths already read, which the walk skips.
	seen  map[string]bool
	extra bool
	refs  []Reference
	notes []string
}

func (w *walker) walk(path string, v Value, depth int) {
	if w.seen[path] {
		return
	}
	if depth > maxDepth || (v.Kind == KindOther && v.Text == tooDeep) {
		w.notes = append(w.notes, path+" is nested too deeply to read")
		return
	}
	switch v.Kind {
	case KindText:
		if r := ParseRef(v.Text); r.Class == ClassIPFS {
			w.refs = append(w.refs, Reference{Ref: r, Field: path, Extra: w.extra})
		}
	case KindList:
		if s, _, ok := v.Joined(); ok {
			if r := ParseRef(s); r.Class == ClassIPFS {
				w.refs = append(w.refs, Reference{Ref: r, Field: path, List: true, Extra: w.extra})
				return
			}
		}
		for i, x := range v.List {
			w.walk(fmt.Sprintf("%s[%d]", path, i), x, depth+1)
		}
	case KindConstr:
		for i, x := range v.List {
			w.walk(fmt.Sprintf("%s.constructor%s[%d]", path, v.Text, i), x, depth+1)
		}
	case KindMap:
		count := map[string]int{}
		for _, e := range v.Map {
			key := dupName(e.Key, count[e.Key])
			count[e.Key]++
			p := key
			if path != "" {
				p = path + "." + key
			}
			w.walk(p, e.Value, depth+1)
		}
	}
}

// dupName names the i-th appearance (from 0) of a key in one map.
func dupName(key string, i int) string {
	if i == 0 {
		return key
	}
	return fmt.Sprintf("%s#%d", key, i+1)
}

// separate reads a list whose items are each a complete reference on their
// own, such as ["ipfs://Qm...", "ipfs://bafy..."], which joined would name
// nothing. It reports false when any item is not complete, so that a URI
// split into parts is still joined.
func separate(field string, v Value) ([]Reference, bool) {
	if v.Kind != KindList || len(v.List) < 2 {
		return nil, false
	}
	var out []Reference
	for i, x := range v.List {
		s, list, ok := x.Joined()
		if !ok || list {
			return nil, false
		}
		r := ParseRef(s)
		if !r.complete() {
			return nil, false
		}
		out = append(out, Reference{Ref: r, Field: field, List: true, Separate: true, Item: i})
	}
	return out, true
}

func describe(v Value) string {
	switch v.Kind {
	case KindNull:
		return "null"
	case KindBytes:
		return "bytes that are not text"
	case KindInt:
		return "a number"
	case KindList:
		return "a list that is not all text"
	case KindMap:
		return "a map"
	case KindConstr:
		return "a Plutus constructor"
	}
	if v.Text == tooDeep {
		return tooDeep
	}
	return "something that is not text"
}

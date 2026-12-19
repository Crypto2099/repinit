package wallet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/tokenmeta"
)

// printAsset writes one asset and its references as lines of the table.
func printAsset(w io.Writer, a *asset) {
	r := a.rec
	kind := "plain token"
	if r.Kind != "plain" {
		kind = tokenmeta.LabelName(a.label)
	}
	name := r.Name
	if name == "" {
		name = r.AssetNameText
	}
	fmt.Fprintf(w, "%s  %s  %q\n", r.Fingerprint, kind, clean(name, 48))
	fmt.Fprintf(w, "    metadata: %s", sourceWords(r.Source))
	if r.Form != "" {
		fmt.Fprintf(w, " (%s)", clean(r.Form, 200))
	}
	fmt.Fprintln(w)
	if r.Guess != "" {
		fmt.Fprintf(w, "    found by a guess: %s\n", r.Guess)
	}
	for _, ref := range r.References {
		field := clean(ref.Field, 40)
		if ref.ListItem != nil {
			field += fmt.Sprintf(" (item %d)", *ref.ListItem+1)
		}
		fmt.Fprintf(w, "    %-16s %-16s %s\n", field, classWords(ref.Class), refTarget(ref))
	}
	for _, n := range r.Notes {
		fmt.Fprintf(w, "    note: %s\n", clean(n, 200))
	}
}

func refTarget(ref refRecord) string {
	var s string
	switch tokenmeta.Class(ref.Class) {
	case tokenmeta.ClassIPFS:
		s = ref.CID
		if ref.Path != "" {
			s += "/" + clean(ref.Path, 200)
		}
		if ref.Form != tokenmeta.FormIPFS {
			s += "  [" + ref.Form + "]"
		}
	case tokenmeta.ClassData:
		s = fmt.Sprintf("data:%s (%d characters, stored in the metadata itself)", clean(ref.DataType, 60), ref.ValueLength)
	case tokenmeta.ClassNotText:
		s = clean(ref.Value, 90)
	default:
		s = clean(ref.Value, 90)
	}
	switch {
	case ref.ListItem != nil:
		s += "  [one of a list of separate links]"
	case ref.List:
		s += "  [written as a list]"
	}
	if ref.DatumExtra {
		s += "  [in the datum's extra field, not the metadata]"
	}
	if ref.MediaType != "" {
		s += "  " + clean(ref.MediaType, 40)
	}
	return s
}

func sourceWords(s string) string {
	switch s {
	case sourceCIP68:
		return "CIP-68 reference datum"
	case sourceCIP25:
		return "CIP-25, in the mint transaction Koios picked"
	case sourceHistory:
		return "CIP-25, from the latest mint with label 721 in the asset's history"
	case sourceEarlier:
		return "CIP-25, from an earlier mint, not the latest (CIP-25 would give none)"
	case sourceShared:
		return "an early format from before CIP-25 (721.asset and 721.tokens), in the mint transaction Koios picked"
	case sourceOther:
		return "CIP-25's layout under a label other than 721, in the mint transaction Koios picked"
	case sourceBroken:
		return "Koios's answer for this asset could not be read"
	case sourceRegistry:
		return "token registry only (nothing on chain)"
	case sourceNone:
		return "none found"
	case sourceUnknown:
		return "Koios has no information about this asset"
	}
	return s
}

func classWords(c string) string {
	switch tokenmeta.Class(c) {
	case tokenmeta.ClassIPFS:
		return "IPFS"
	case tokenmeta.ClassIPFSUnreadable:
		return "IPFS, unreadable"
	case tokenmeta.ClassData:
		return "inline data"
	case tokenmeta.ClassArweave:
		return "Arweave"
	case tokenmeta.ClassWeb:
		return "web link"
	case tokenmeta.ClassOther:
		return "not a link"
	case tokenmeta.ClassNotText:
		return "not text"
	}
	return c
}

func outcomeWords(o string) string {
	switch o {
	case outcomeIPFS:
		return "with at least one IPFS file"
	case outcomeElsewhere:
		return "with files only inline, on the web or on Arweave"
	case outcomeUnreadable:
		return "whose file references could not be read"
	case outcomeNoFile:
		return "whose metadata names no file"
	case outcomeNoMetadata:
		return "with no metadata found"
	}
	return o
}

// stats are the counts the summary reports.
type stats struct {
	assets       int
	kinds        map[string]int
	sources      map[string]int
	forms        map[string]int
	classes      map[string]int
	ipfsForms    map[string]int
	fields       map[string]int
	lists        map[string]int
	cids         map[string]*content
	folder       int
	refs         int
	outcomes     map[string]int
	whyNothing   map[string]int
	mismatches   []string
	historyTried int
	historyFound int
	historySkips int
	requests     int64
	largestBody  int64
	clientNotes  []string
	alsoCIP25    int
	guesses      map[string]int
}

// content is one piece of IPFS content: a CIDv0 and the CIDv1 with the same
// codec and multihash name the same blocks.
type content struct{ v0, v1 bool }

func newStats() *stats {
	return &stats{
		kinds: map[string]int{}, sources: map[string]int{}, forms: map[string]int{},
		classes: map[string]int{}, ipfsForms: map[string]int{}, fields: map[string]int{},
		lists: map[string]int{}, cids: map[string]*content{}, outcomes: map[string]int{},
		whyNothing: map[string]int{}, guesses: map[string]int{},
	}
}

func (s *stats) add(a *asset) {
	r := a.rec
	s.assets++
	if r.Kind == "plain" {
		s.kinds["plain tokens"]++
	} else {
		s.kinds[fmt.Sprintf("%s (label %d)", tokenmeta.LabelName(a.label), a.label)]++
	}
	s.sources[sourceWords(r.Source)]++
	if r.Form != "" {
		s.forms[sourceWords(r.Source)+": "+r.Form]++
	}
	if !r.FingerprintMatches {
		s.mismatches = append(s.mismatches, fmt.Sprintf("%s.%s: computed %s, Koios %s", r.PolicyID, r.AssetName, r.Fingerprint, clean(r.KoiosFingerprint, 80)))
	}
	if hasNote(r.Notes, "the mint transaction also carries CIP-25") {
		s.alsoCIP25++
	}
	if r.Guess != "" {
		s.guesses[r.Guess]++
	}
	where := "CIP-25"
	if r.Source == sourceCIP68 {
		where = "CIP-68"
	}
	for _, ref := range r.References {
		s.refs++
		s.classes[classWords(ref.Class)]++
		field := fieldKind(ref.Field, r.Kind)
		if ref.DatumExtra {
			field = fieldExtra
		}
		if r.Source == sourceShared {
			switch {
			case ref.Field == "asset.ipfs":
				field = "asset.ipfs (early format)"
			case strings.HasPrefix(ref.Field, "asset.gallery[") && strings.HasSuffix(ref.Field, "].ipfs"):
				field = "asset.gallery ipfs (early format)"
			}
		}
		s.fields[field]++
		switch {
		case ref.ListItem != nil:
			s.lists[field+", a list of separate links ("+where+")"]++
		case ref.List && field != "elsewhere in the metadata" && field != fieldExtra:
			s.lists[field+" ("+where+")"]++
		}
		if ref.Class == string(tokenmeta.ClassIPFS) {
			s.ipfsForms[ref.Form]++
			if c, err := cid.Decode(ref.CID); err == nil {
				k := fmt.Sprint(c.Type()) + "/" + string(c.Hash())
				if s.cids[k] == nil {
					s.cids[k] = &content{}
				}
				if c.Version() == 0 {
					s.cids[k].v0 = true
				} else {
					s.cids[k].v1 = true
				}
			}
			if ref.Path != "" {
				s.folder++
			}
		}
	}
	s.outcomes[r.Outcome]++
	if r.Outcome != outcomeIPFS {
		why := outcomeWords(r.Outcome)
		switch {
		case r.Source == sourceUnknown:
			why = "Koios has no information about the asset"
		case r.Source == sourceBroken:
			why = "Koios's answer for the asset could not be read"
		case r.Source == sourceRegistry:
			why = "only off-chain token registry metadata"
		case r.Outcome == outcomeNoMetadata && hasNote(r.Notes, "CIP-68 datum:"):
			why = "a CIP-68 datum that could not be read"
		case r.Outcome == outcomeNoMetadata && r.Kind != "plain":
			why = "no CIP-68 datum and no CIP-25 metadata"
		case r.Outcome == outcomeNoMetadata:
			why = "no CIP-25 metadata"
		}
		s.whyNothing[why]++
	}
}

// fieldExtra is the summary's name for references found in a CIP-68 datum's
// fields after the version, which are not the token's metadata.
const fieldExtra = "in the datum's extra field"

// fieldKind sorts a reference's field for the summary: image, files src,
// logo (label 333 only), or anywhere else. A repeated key ("image#2")
// counts with its first appearance.
func fieldKind(field, kind string) string {
	base := field
	if i := strings.IndexByte(base, '#'); i >= 0 && !strings.ContainsAny(base[i:], ".[") {
		base = base[:i]
	}
	switch {
	case base == "image":
		return "image"
	case strings.HasPrefix(base, "files") && strings.Contains(base, "].src") && !strings.Contains(strings.SplitN(base, "].src", 2)[1], "."):
		return "files src"
	case base == "logo" && kind == "label-333":
		return "logo"
	}
	return "elsewhere in the metadata"
}

func hasNote(notes []string, prefix string) bool {
	for _, n := range notes {
		if strings.HasPrefix(n, prefix) {
			return true
		}
	}
	return false
}

func (s *stats) write(w io.Writer) {
	fmt.Fprintln(w, "Summary")
	fmt.Fprintf(w, "  Assets: %d\n", s.assets)
	counts(w, "    ", s.kinds)
	fmt.Fprintln(w, "  Where the metadata came from:")
	counts(w, "    ", s.sources)
	if len(s.forms) > 0 {
		fmt.Fprintln(w, "  How it was written:")
		counts(w, "    ", s.forms)
	}
	if s.alsoCIP25 > 0 {
		fmt.Fprintf(w, "  CIP-68 tokens whose mint also carries CIP-25 metadata: %d\n", s.alsoCIP25)
	}
	if len(s.guesses) > 0 {
		n := 0
		for _, c := range s.guesses {
			n += c
		}
		fmt.Fprintf(w, "  Metadata found only through a form no standard defines (a guess): %d\n", n)
		counts(w, "    ", s.guesses)
	}
	if s.historyTried > 0 || s.historySkips > 0 {
		fmt.Fprintf(w, "  Mint histories read: %d, metadata found in %d", s.historyTried, s.historyFound)
		if s.historySkips > 0 {
			fmt.Fprintf(w, ", %d more not read (limit reached)", s.historySkips)
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "  File references: %d\n", s.refs)
	counts(w, "    ", s.classes)
	if len(s.ipfsForms) > 0 {
		fmt.Fprintln(w, "  IPFS references by form:")
		counts(w, "    ", s.ipfsForms)
	}
	if len(s.fields) > 0 {
		fmt.Fprintln(w, "  References by field:")
		counts(w, "    ", s.fields)
	}
	if len(s.lists) > 0 {
		fmt.Fprintln(w, "  Written as a list of parts:")
		counts(w, "    ", s.lists)
	}
	v0, v1, both := 0, 0, 0
	for _, c := range s.cids {
		switch {
		case c.v0 && c.v1:
			both++
		case c.v0:
			v0++
		default:
			v1++
		}
	}
	fmt.Fprintf(w, "  Distinct IPFS CIDs: %d (CIDv0 %d, CIDv1 %d, written in both forms %d)\n", len(s.cids), v0, v1, both)
	fmt.Fprintf(w, "  IPFS references into a folder (a path after the CID): %d\n", s.folder)
	fmt.Fprintf(w, "  Assets %s: %d of %d\n", outcomeWords(outcomeIPFS), s.outcomes[outcomeIPFS], s.assets)
	if n := s.assets - s.outcomes[outcomeIPFS]; n > 0 {
		fmt.Fprintf(w, "  Assets without an IPFS file: %d\n", n)
		counts(w, "    ", s.whyNothing)
	}
	fmt.Fprintf(w, "  Fingerprint differences: %d\n", len(s.mismatches))
	for _, m := range s.mismatches {
		fmt.Fprintf(w, "    %s\n", m)
	}
	fmt.Fprintf(w, "  Koios requests: %d (largest request body accepted: %d bytes)\n", s.requests, s.largestBody)
	for _, n := range s.clientNotes {
		fmt.Fprintf(w, "  Koios: %s\n", clean(n, 400))
	}
}

// counts prints a map of counts, largest first.
func counts(w io.Writer, indent string, m map[string]int) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		fmt.Fprintf(w, "%s%s: %d\n", indent, clean(k, 200), m[k])
	}
}

// shapeWriter keeps the first raw answer of each kind.
type shapeWriter struct {
	w    io.Writer
	seen map[string]bool
	err  error
}

// maxShape bounds one raw answer written to the side file.
const maxShape = 256 << 10

func (sw *shapeWriter) add(a *asset) {
	if sw == nil || sw.w == nil {
		return
	}
	for _, sh := range a.shapes {
		if sw.seen[sh.kind] {
			continue
		}
		sw.seen[sh.kind] = true
		raw := json.RawMessage("null")
		if len(sh.json) > maxShape {
			b, _ := json.Marshal(fmt.Sprintf("too large to keep (%d bytes); starts: %s", len(sh.json), string(sh.json[:4096])))
			raw = b
		} else if len(sh.json) > 0 {
			raw = compactJSON(sh.json)
		}
		line := struct {
			Kind        string          `json:"kind"`
			PolicyID    string          `json:"policy_id"`
			AssetName   string          `json:"asset_name"`
			Fingerprint string          `json:"fingerprint"`
			JSON        json.RawMessage `json:"json"`
		}{sh.kind, a.rec.PolicyID, a.rec.AssetName, a.rec.Fingerprint, raw}
		sw.write(line)
	}
}

func (sw *shapeWriter) write(v any) {
	if sw.err != nil {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		sw.err = err
		return
	}
	_, sw.err = sw.w.Write(append(escapeControls(b), '\n'))
}

// compactJSON compacts raw JSON, or stores it as a string if it is not
// JSON, so the side file stays one valid JSON value per line.
func compactJSON(raw []byte) json.RawMessage {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		b, _ := json.Marshal(string(raw))
		return b
	}
	return buf.Bytes()
}

// escapeControls escapes the characters encoding/json leaves raw that a
// terminal may act on or that can reorder a line when it is shown: DEL, the
// C1 controls, the format characters (Unicode category Cf, such as U+202E
// and U+200B) and the line and paragraph separators (Zl, Zp). They can only
// occur inside JSON strings, where \u escapes are valid; a character above
// U+FFFF is written as its UTF-16 surrogate pair. The text stays as written
// once decoded. Invalid UTF-8 becomes U+FFFD.
func escapeControls(b []byte) []byte {
	if utf8.Valid(b) && !bytes.ContainsFunc(b, isControl) {
		return b
	}
	var out bytes.Buffer
	for _, r := range string(b) {
		switch {
		case !isControl(r):
			out.WriteRune(r)
		case r > 0xffff:
			r1, r2 := utf16.EncodeRune(r)
			fmt.Fprintf(&out, `\u%04x\u%04x`, r1, r2)
		default:
			fmt.Fprintf(&out, `\u%04x`, r)
		}
	}
	return out.Bytes()
}

func isControl(r rune) bool {
	return r == 0x7f || (r >= 0x80 && r < 0xa0) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
}

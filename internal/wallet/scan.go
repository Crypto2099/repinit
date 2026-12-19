package wallet

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/crypto2099/repinit/internal/koios"
	"github.com/crypto2099/repinit/internal/netutil"
	"github.com/crypto2099/repinit/internal/tokenmeta"
)

// Where an asset's metadata came from.
const (
	sourceCIP68    = "cip68-datum"
	sourceCIP25    = "cip25"
	sourceHistory  = "cip25-mint-history"
	sourceEarlier  = "cip25-earlier-mint"
	sourceShared   = "pre-cip25-shared-asset"
	sourceOther    = "cip25-layout-other-label"
	sourceRegistry = "token-registry-only"
	sourceNone     = "none"
	sourceUnknown  = "koios-has-no-information"
	sourceBroken   = "koios-answer-unreadable"
)

// What an asset's references come to.
const (
	outcomeIPFS       = "ipfs"
	outcomeElsewhere  = "elsewhere-only"
	outcomeUnreadable = "unreadable"
	outcomeNoFile     = "no-file-named"
	outcomeNoMetadata = "no-metadata"
)

// asset is one asset the scan looked at.
type asset struct {
	holding koios.Holding
	info    *koios.AssetInfo
	policy  []byte
	name    []byte
	label   int // the CIP-67 label, when rec.Kind is not "plain"
	// entry is the CIP-25 entry the metadata came from, as Koios gave it.
	entry json.RawMessage
	// extra holds the fields after the version of the CIP-68 datum the
	// metadata came from; they are searched for references too.
	extra []tokenmeta.Value
	// shared is set when the metadata is in the shared-asset form of label
	// 721, which is older than CIP-25.
	shared *tokenmeta.Shared721
	rec    record
	// shapes are the raw JSON answers worth keeping, by kind.
	shapes []shape
}

type shape struct {
	kind string
	json []byte
}

// record is one line of the JSONL output.
type record struct {
	PolicyID           string `json:"policy_id"`
	AssetName          string `json:"asset_name"`
	AssetNameText      string `json:"asset_name_text,omitempty"`
	Fingerprint        string `json:"fingerprint"`
	KoiosFingerprint   string `json:"koios_fingerprint"`
	FingerprintMatches bool   `json:"fingerprint_matches"`
	Label              *int   `json:"label,omitempty"`
	Kind               string `json:"kind"`
	Quantity           string `json:"quantity,omitempty"`
	MintCount          int64  `json:"mint_count,omitempty"`
	MintingTx          string `json:"minting_tx,omitempty"`
	Source             string `json:"metadata_source"`
	Form               string `json:"metadata_form,omitempty"`
	// Guess names the key form, not defined by the standard, through which
	// the metadata was found; the metadata is then probably this asset's.
	Guess      string      `json:"metadata_guess,omitempty"`
	Name       string      `json:"name,omitempty"`
	References []refRecord `json:"references"`
	Outcome    string      `json:"outcome"`
	Notes      []string    `json:"notes,omitempty"`
}

type refRecord struct {
	Field        string `json:"field"`
	Class        string `json:"class"`
	Form         string `json:"form,omitempty"`
	CID          string `json:"cid,omitempty"`
	CIDVersion   uint64 `json:"cid_version,omitempty"`
	Path         string `json:"path,omitempty"`
	QueryDropped bool   `json:"query_dropped,omitempty"`
	Host         string `json:"host,omitempty"`
	List         bool   `json:"list,omitempty"`
	ListItem     *int   `json:"list_item,omitempty"`
	// DatumExtra says the reference is in the CIP-68 datum's fields after
	// the version, not in the token's metadata.
	DatumExtra  bool   `json:"datum_extra,omitempty"`
	MediaType   string `json:"media_type,omitempty"`
	FileName    string `json:"file_name,omitempty"`
	DataType    string `json:"data_type,omitempty"`
	Value       string `json:"value"`
	ValueLength int    `json:"value_length"`
}

// clean makes metadata text safe to print. Metadata is written by whoever
// minted the token, so it may hold terminal control sequences and characters
// that reorder a line.
func clean(s string, n int) string { return netutil.Clean(s, n) }

// maxDataValue is the longest data: URI kept in a record, in characters.
const maxDataValue = 1 << 18

// cut shortens s to n runes without changing any of them, for the JSON
// output, which keeps metadata text as written (escapeControls makes it
// safe to show).
func cut(s string, n int) string {
	i := 0
	for j := range s {
		if i == n {
			return s[:j] + "\u2026"
		}
		i++
	}
	return s
}

func assetKey(policy, name string) string { return policy + "." + name }

// collect merges holdings of the same asset across addresses and sorts them.
func collect(hs []koios.Holding) []koios.Holding {
	byKey := map[string]*koios.Holding{}
	var keys []string
	for _, h := range hs {
		k := assetKey(h.PolicyID, h.AssetName)
		if prev, ok := byKey[k]; ok {
			prev.Quantity = addQuantity(prev.Quantity, h.Quantity)
			continue
		}
		h := h
		byKey[k] = &h
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]koios.Holding, len(keys))
	for i, k := range keys {
		out[i] = *byKey[k]
	}
	return out
}

func addQuantity(a, b string) string {
	x, ok1 := new(big.Int).SetString(a, 10)
	y, ok2 := new(big.Int).SetString(b, 10)
	if !ok1 || !ok2 {
		return a
	}
	return x.Add(x, y).String()
}

// analyze works out an asset's kind, metadata and references from Koios's
// answer. others are the names of the other assets of the same policy that
// Koios says were minted in the same transaction. It does no network work;
// the mint-history fallback is separate.
func analyze(h koios.Holding, info *koios.AssetInfo, others [][]byte) *asset {
	a := &asset{holding: h, info: info}
	a.policy, _ = hex.DecodeString(h.PolicyID)
	a.name, _ = hex.DecodeString(h.AssetName)
	r := &a.rec
	r.PolicyID, r.AssetName, r.Quantity = h.PolicyID, h.AssetName, h.Quantity
	r.Fingerprint = tokenmeta.Fingerprint(a.policy, a.name)
	r.KoiosFingerprint = h.Fingerprint
	if info != nil && info.Fingerprint != "" {
		r.KoiosFingerprint = info.Fingerprint
	}
	r.FingerprintMatches = r.Fingerprint == r.KoiosFingerprint
	if !r.FingerprintMatches {
		r.Notes = append(r.Notes, "the fingerprint Koios gave differs from the one computed here")
	}
	label, labelled := tokenmeta.Label(a.name)
	bare := tokenmeta.StripLabel(a.name)
	if utf8.Valid(bare) {
		r.AssetNameText = cut(string(bare), 200)
	}
	r.Kind = "plain"
	if labelled {
		a.label = label
		r.Label = &a.label
		r.Kind = fmt.Sprintf("label-%d", label)
	}
	if info == nil || info.Problem != "" {
		r.Source = sourceUnknown
		if info != nil {
			r.Source = sourceBroken
			r.Notes = append(r.Notes, info.Problem)
		}
		r.Outcome = outcomeNoMetadata
		r.References = []refRecord{}
		return a
	}
	r.MintCount, r.MintingTx = info.MintCount, info.MintingTxHash

	var md tokenmeta.Value
	found := false
	if labelled {
		c := tokenmeta.ReadCIP68(info.CIP68Metadata, label, a.policy, a.name)
		if c.Found {
			form := "direct map"
			if c.Nested {
				form = "nested 721 map (" + c.NestedForm + ")"
			}
			r.Form = fmt.Sprintf("%s, %d fields, version %s", form, c.Fields, orAbsent(c.Version))
			a.keep(fmt.Sprintf("cip68 label %d, %s, %d fields, version %s", c.Label, strings.SplitN(form, " (", 2)[0], c.Fields, orAbsent(c.Version)), info.CIP68Metadata)
			if c.Problem != "" {
				r.Notes = append(r.Notes, "CIP-68 datum: "+c.Problem)
				a.keep("cip68 datum that could not be read", info.CIP68Metadata)
			} else {
				r.Source, md, found = sourceCIP68, c.Metadata, true
				a.extra = c.Extra
				if c.Guess != "" {
					r.Guess = "CIP-68: " + c.Guess
					a.keep("cip68 entry found by a guess", info.CIP68Metadata)
				}
			}
		}
	}
	c25 := tokenmeta.ReadCIP25(info.MintingTxMetadata, a.policy, a.name, others)
	if c25.Found {
		if found {
			r.Notes = append(r.Notes, "the mint transaction also carries CIP-25 metadata for this token; the CIP-68 datum is used")
		} else {
			r.Source, md, found = sourceCIP25, c25.Metadata, true
			a.useCIP25(c25)
		}
	} else if !found {
		// No CIP-25 entry: the 721 metadata may be in the shared-asset form
		// that is older than CIP-25.
		if sh := tokenmeta.ReadShared721(info.MintingTxMetadata, a.policy, a.name); sh.Found {
			r.Source, md, found = sourceShared, sh.Asset, true
			a.shared, a.entry = &sh, sh.Entry
			r.Form = "721.asset and 721.tokens, cnftFormatVersion " + clean(orAbsent(sh.FormatVersion), 40)
			a.keep("early shared-asset form of 721, cnftFormatVersion "+clean(orAbsent(sh.FormatVersion), 40), sh.Entry)
			if sh.Guess != "" {
				r.Guess = "early format: " + sh.Guess
				a.keep("early shared-asset form found by a guess", sh.Entry)
			}
		} else {
			if c25.Refused != "" {
				r.Notes = append(r.Notes, c25.Refused)
			}
			if c25.Has721 {
				r.Notes = append(r.Notes, "the transaction Koios picked has label 721 but no entry for this token")
			}
			// Nothing under 721: the entry may be in CIP-25's layout under
			// another label, which no CIP defines, so it is always a guess.
			if ol := tokenmeta.ReadOtherLabel(info.MintingTxMetadata, a.policy, a.name); ol.Found {
				r.Source, md, found = sourceOther, ol.Metadata, true
				a.entry = ol.Entry
				r.Form = fmt.Sprintf("policy key %s, name key %s", ol.PolicyKey, ol.NameKey)
				r.Guess = "CIP-25: the entry is under a label other than 721"
				// The label is copied from the metadata, so it is cleaned.
				r.Notes = append(r.Notes, "the metadata is under label "+clean(ol.Label, 40)+", not 721")
				a.keep("cip25 layout under a label other than 721", otherLabelShape(ol))
			}
		}
	}
	if !found {
		r.Source = sourceNone
		if info.RegistryName != nil {
			r.Source = sourceRegistry
			b, _ := json.Marshal(map[string]*string{"registry_name": info.RegistryName, "registry_ticker": info.RegistryTicker})
			a.keep("token registry only", b)
		} else {
			a.keep("no metadata found", info.MintingTxMetadata)
		}
	}
	a.setMetadata(md, found, label)
	return a
}

// setMetadata reads the references out of md and settles the outcome.
func (a *asset) setMetadata(md tokenmeta.Value, found bool, label int) {
	r := &a.rec
	r.References = []refRecord{}
	if !found {
		r.Outcome = outcomeNoMetadata
		return
	}
	var refs []tokenmeta.Reference
	var notes []string
	if r.Source == sourceShared {
		r.Name = cut(a.shared.Name, 200)
		refs, notes = tokenmeta.ExtractShared(md)
	} else {
		if n, ok := md.Get("name"); ok {
			s, _, _ := n.Joined()
			r.Name = cut(s, 200)
		}
		refs, notes = tokenmeta.Extract(md, label)
	}
	where := "cip25"
	if r.Source == sourceCIP68 {
		where = "cip68"
		xrefs, xnotes := tokenmeta.ExtractExtra(a.extra)
		refs, notes = append(refs, xrefs...), append(notes, xnotes...)
		if len(xrefs) > 0 {
			a.keep("cip68 datum with a reference in its extra field", a.info.CIP68Metadata)
		}
	}
	r.Notes = append(r.Notes, notes...)
	for _, ref := range refs {
		r.References = append(r.References, toRecord(ref))
		if ref.List && ref.Field == "image" {
			a.keep("image written as a list ("+where+")", a.entryShape())
		}
		if ref.List && strings.HasPrefix(ref.Field, "files[") {
			a.keep("files src written as a list ("+where+")", a.entryShape())
		}
		if ref.Field == "logo" && label == 333 {
			a.keep("label 333 logo ("+string(ref.Class)+")", a.entryShape())
		}
	}
	r.Outcome = outcomeOf(r.References)
}

// entryShape is the raw JSON that holds this asset's metadata.
func (a *asset) entryShape() []byte {
	if a.rec.Source == sourceCIP68 {
		return a.info.CIP68Metadata
	}
	return a.entry
}

// useCIP25 records where a CIP-25 entry was found.
func (a *asset) useCIP25(c tokenmeta.CIP25) {
	r := &a.rec
	a.entry = c.Entry
	r.Form = cip25Form(c)
	a.keep("cip25 "+r.Form, cip25Shape(c))
	if c.Guess != "" {
		r.Guess = "CIP-25: " + c.Guess
		a.keep("cip25 entry found by a guess", cip25Shape(c))
	}
}

func (a *asset) keep(kind string, raw []byte) {
	a.shapes = append(a.shapes, shape{kind: kind, json: raw})
}

func outcomeOf(refs []refRecord) string {
	if len(refs) == 0 {
		return outcomeNoFile
	}
	elsewhere := false
	for _, r := range refs {
		switch tokenmeta.Class(r.Class) {
		case tokenmeta.ClassIPFS:
			return outcomeIPFS
		case tokenmeta.ClassData, tokenmeta.ClassWeb, tokenmeta.ClassArweave:
			elsewhere = true
		}
	}
	if elsewhere {
		return outcomeElsewhere
	}
	return outcomeUnreadable
}

// toRecord keeps a reference's text as the metadata wrote it, cut to a
// bounded length; it is cleaned when printed.
func toRecord(ref tokenmeta.Reference) refRecord {
	rr := refRecord{
		Field:        cut(ref.Field, 200),
		Class:        string(ref.Class),
		Form:         ref.Form,
		Path:         cut(ref.Path, 500),
		QueryDropped: ref.Dropped,
		Host:         cut(ref.Host, 200),
		List:         ref.List,
		DatumExtra:   ref.Extra,
		MediaType:    cut(ref.MediaType, 100),
		FileName:     cut(ref.Name, 200),
		DataType:     cut(ref.DataType, 100),
		ValueLength:  len(ref.Value),
	}
	if ref.Separate {
		item := ref.Item
		rr.ListItem = &item
	}
	if ref.Class == tokenmeta.ClassIPFS {
		rr.CID = ref.CID.String()
		rr.CIDVersion = ref.CID.Version()
	}
	if ref.Class == tokenmeta.ClassData {
		// Kept whole, so a backup can save the content from the record. A
		// transaction is at most 16 KiB, so on-chain text never comes
		// near the bound.
		rr.Value = cut(ref.Value, maxDataValue)
	} else {
		rr.Value = cut(ref.Value, 1000)
	}
	return rr
}

func cip25Form(c tokenmeta.CIP25) string {
	// The version is copied from the metadata, so it is cleaned too.
	return fmt.Sprintf("policy key %s, name key %s, version %s", c.PolicyKey, c.NameKey, clean(orAbsent(c.Version), 40))
}

// cip25Shape rebuilds the path to the asset's entry as Koios gave it, with
// the other assets of the transaction left out.
func cip25Shape(c tokenmeta.CIP25) []byte {
	pk, _ := json.Marshal(c.PolicyKeyGiven)
	nk, _ := json.Marshal(c.NameKeyGiven)
	s := `{"721":{`
	if c.Version != "" {
		s += `"version":` + c.Version + `,`
	}
	return []byte(s + string(pk) + `:{` + string(nk) + `:` + string(c.Entry) + `}}}`)
}

// otherLabelShape rebuilds the path to an entry found under a label other
// than 721, as Koios gave it, with everything else left out.
func otherLabelShape(o tokenmeta.OtherLabel) []byte {
	lk, _ := json.Marshal(o.Label)
	pk, _ := json.Marshal(o.PolicyKeyGiven)
	nk, _ := json.Marshal(o.NameKeyGiven)
	return []byte(`{` + string(lk) + `:{` + string(pk) + `:{` + string(nk) + `:` + string(o.Entry) + `}}}`)
}

func orAbsent(s string) string {
	if s == "" {
		return "absent"
	}
	return s
}

// fromHistory applies CIP-25 §Rationale, "Retrieve valid metadata for a
// specific token", step 1 to the asset's mint history: the metadata is in
// the latest transaction that mints a positive amount of the token and
// carries label 721. It is used when the transaction Koios picked (the
// latest mint carrying any metadata) has no entry for the token and the
// token was minted more than once. When that latest 721 mint has no entry
// for the token, an entry in an earlier mint is still recorded, marked as
// not the latest. othersOf gives, for a transaction, the names of the other
// assets of the policy known to have been minted in it.
func fromHistory(ctx context.Context, c *koios.Client, a *asset, othersOf func(tx string) [][]byte) (bool, error) {
	mints, err := c.AssetHistory(ctx, a.holding.PolicyID, a.holding.AssetName)
	if err != nil {
		return false, err
	}
	sort.SliceStable(mints, func(i, j int) bool { return mints[i].BlockTime > mints[j].BlockTime })
	latest := ""
	for _, m := range mints {
		q, ok := new(big.Int).SetString(m.Quantity, 10)
		if !ok || q.Sign() <= 0 {
			continue
		}
		for _, md := range m.Metadata {
			if md.Key != "721" {
				continue
			}
			txMeta := append(append([]byte(`{"721":`), md.JSON...), '}')
			c25 := tokenmeta.ReadCIP25(txMeta, a.policy, a.name, othersOf(m.TxHash))
			if !c25.Found {
				if latest == "" {
					latest = m.TxHash
				}
				continue
			}
			r := &a.rec
			r.MintingTx = m.TxHash
			if latest == "" {
				r.Source = sourceHistory
				r.Notes = append(r.Notes, "metadata taken from the latest mint with label 721, by CIP-25's rule; Koios picked a later mint without it")
			} else {
				r.Source = sourceEarlier
				r.Notes = append(r.Notes, "metadata taken from an earlier mint, not the latest: the latest mint with label 721 ("+latest+") has no entry for this token, so by CIP-25's rule the token has no metadata")
			}
			a.useCIP25(c25)
			a.keep("cip25 from the mint history", cip25Shape(c25))
			a.setMetadata(c25.Metadata, true, a.label)
			return true, nil
		}
	}
	return false, nil
}

// needsHistory says whether the mint history may hold metadata that Koios's
// choice of transaction hid.
func needsHistory(a *asset) bool {
	return a.info != nil && a.info.MintCount > 1 && (a.rec.Source == sourceNone || a.rec.Source == sourceRegistry)
}

package tokenmeta

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
)

// CIP68 is what reading a token's CIP-68 reference datum found.
type CIP68 struct {
	// Found says Koios returned a datum for the token.
	Found bool
	// Label is the key Koios gave the datum under, the token's own label.
	Label int
	// Fields is the number of fields in the datum's constructor. CIP-68's
	// CDDL has three (metadata, version, extra); its JSON examples show two.
	Fields int
	// Version is the datum's second field, "" when it is missing or not an
	// integer.
	Version string
	// Nested says the metadata is the version 4 map keyed by "721", policy
	// ID and asset name; NestedForm says how the token's entry was found.
	Nested     bool
	NestedForm string
	// Guess is set when the token's entry in a nested map was found only
	// through a key form CIP-68 does not define, and says which. The entry
	// is then probably, not certainly, this token's.
	Guess    string
	Metadata Value
	// Extra holds the datum's fields after the version, the third field
	// first. CIP-68 §Constraints and conditions: "The third field allows for
	// arbitrary plutus data", so they are not the token's metadata; a minter
	// may still keep file references there (ExtractExtra).
	Extra []Value
	// Datum is the datum exactly as Koios returned it.
	Datum json.RawMessage
	// Problem says why no metadata could be read; it is empty when it could.
	Problem string
}

// ReadCIP68 reads the metadata of a CIP-68 token from Koios's
// cip68_metadata, an object that holds the datum of the output carrying the
// token's reference NFT under the token's label. policy and name are raw
// bytes; name is the token's full name, label included.
//
// CIP-68 §Constraints and conditions: the datum is constructor 0 (CBOR tag
// 121) with the metadata as its first field and the version as its second.
// §222 NFT Standard, "Retrieve metadata as 3rd party", steps 4 and 6 (the
// same in §333 and §444): the metadata is the version 4 nested map when it
// has a "721" key, and then the token's entry is
// map["721"][policy_id][asset_name], "matched without the asset_name_label
// prefix"; §222 Metadata's CDDL keys the policy ID and the asset name as
// bytes. That exact match is tried against every entry first. Only when no
// entry matches exactly are other key forms tried, and the result is marked
// as a guess.
func ReadCIP68(raw json.RawMessage, label int, policy, name []byte) CIP68 {
	var r CIP68
	var byLabel map[string]json.RawMessage
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &byLabel) != nil || len(byLabel) == 0 {
		return r
	}
	datum, ok := byLabel[strconv.Itoa(label)]
	r.Label = label
	if !ok {
		if len(byLabel) != 1 {
			return r
		}
		for k, v := range byLabel {
			datum = v
			r.Label, _ = strconv.Atoi(k)
		}
	}
	if string(datum) == "null" {
		return r
	}
	r.Found = true
	r.Datum = datum

	p, err := ParsePlutus(datum)
	if err != nil {
		r.Problem = "the datum is not Plutus data"
		return r
	}
	if p.Constructor == nil || p.Constructor.String() != "0" {
		r.Problem = "the datum is not constructor 0, which CIP-68 requires"
		return r
	}
	r.Fields = len(p.Fields)
	if r.Fields == 0 {
		r.Problem = "the datum has no fields"
		return r
	}
	if r.Fields >= 2 {
		if vp, err := ParsePlutus(p.Fields[1]); err == nil && vp.Int != nil {
			r.Version = vp.Int.String()
		}
		for _, f := range p.Fields[2:] {
			r.Extra = append(r.Extra, FromPlutus(f))
		}
	}
	md := FromPlutus(p.Fields[0])
	if md.Kind != KindMap {
		r.Problem = "the datum's metadata field is not a map"
		return r
	}
	if inner, ok := md.Get("721"); ok {
		r.Nested = true
		entry, form, guess, ok := nestedEntry(inner, policy, name)
		if !ok {
			r.Problem = "the nested 721 map has no entry for this token"
			return r
		}
		r.NestedForm, r.Guess = form, guess
		md = entry
		if md.Kind != KindMap {
			r.Problem = "the token's entry in the nested 721 map is not a map"
			return r
		}
	}
	r.Metadata = md
	return r
}

// nestedEntry finds the token's entry in the map under "721". The exact
// form (policy ID as bytes, asset name without its label as bytes) wins
// whenever it is present. Failing that, the other forms are tried in order:
// the asset name with its label, the asset name as hex text, the policy ID
// as hex text, and no policy level at all, as CIP-68's own JSON example of
// the nested map is written. guess names whatever was not the exact form.
func nestedEntry(m Value, policy, name []byte) (v Value, form, guess string, ok bool) {
	if m.Kind != KindMap {
		return Value{}, "", "", false
	}
	bare := StripLabel(name)
	ph := hex.EncodeToString(policy)
	var exact, hexText []Value
	for _, pe := range m.Map {
		switch {
		case pe.Raw != nil && bytes.Equal(pe.Raw, policy):
			exact = append(exact, pe.Value)
		case strings.EqualFold(pe.Key, ph):
			hexText = append(hexText, pe.Value)
		}
	}
	levels := []struct {
		maps        []Value
		form, guess string
	}{
		{exact, "policy ID as bytes", ""},
		{hexText, "policy ID as hex text", "the policy ID is written as hex text"},
		{[]Value{m}, "no policy level", "the map has no policy level, as in CIP-68's JSON example"},
	}
	for _, l := range levels {
		for rank := range nameForms {
			for _, pm := range l.maps {
				v, nform, nguess, ok := nameEntry(pm, bare, name, rank)
				if !ok {
					continue
				}
				return v, l.form + ", " + nform, joinGuess(l.guess, nguess), true
			}
		}
	}
	return Value{}, "", "", false
}

// nameForms are the ways an asset name may key a nested map, exact first.
var nameForms = []struct{ form, guess string }{
	{"asset name without label", ""},
	{"asset name with its label", "the asset name is written with its label"},
	{"asset name as hex text", "the asset name is written as hex text"},
}

// nameEntry looks for the asset name in m in one form only, across every
// entry.
func nameEntry(m Value, bare, full []byte, rank int) (Value, string, string, bool) {
	if m.Kind != KindMap {
		return Value{}, "", "", false
	}
	bh := hex.EncodeToString(bare)
	for _, e := range m.Map {
		var match bool
		switch rank {
		case 0:
			match = e.Raw != nil && bytes.Equal(e.Raw, bare)
		case 1:
			match = e.Raw != nil && len(full) != len(bare) && bytes.Equal(e.Raw, full)
		case 2:
			match = bh != "" && strings.EqualFold(e.Key, bh)
		}
		if match {
			return e.Value, nameForms[rank].form, nameForms[rank].guess, true
		}
	}
	return Value{}, "", "", false
}

func joinGuess(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "; " + b
}

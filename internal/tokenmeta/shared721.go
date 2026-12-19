package tokenmeta

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Shared721 is what reading the shared-asset form of label 721 found for one
// asset.
//
// The form is older than CIP-25 and no CIP defines it. Mints from 2021 use
// it, and some name it with "cnftFormatVersion": "0.01". One "asset"
// describes every token named under "tokens":
//
//	{"721": {
//	  "policyId": "<policy ID in hex>",
//	  "asset": {"ipfs": "<CID or ipfs://CID>", "mimeType": "image/png",
//	            "gallery": [{"ipfs": "...", "mimeType": "video/mp4"}], ...},
//	  "tokens": {"<asset name>": "<display name>", ...}
//	}}
//
// A CIP-25 lookup finds nothing in it, because the keys under 721 are these
// fixed words and not a policy ID. The shape is taken from what is on chain:
// 25 policies of one mainnet wallet scanned on 2026-12-09 all had "policyId",
// "asset" and "tokens", every "asset" had "ipfs", written as a bare CID in
// 12 and as ipfs://CID in 13, and 18 had a "gallery".
type Shared721 struct {
	Found bool
	// Listed says the asset name is a key of "tokens".
	Listed bool
	// Guess is set when the asset is not listed under "tokens", and says so.
	// The transaction minted the asset and names its policy, so "asset" is
	// probably, not certainly, this asset's.
	Guess string
	// FormatVersion is "cnftFormatVersion" as written, "" when absent.
	FormatVersion string
	// Name is the display name "tokens" gives the asset, when it is text.
	Name string
	// Asset is the "asset" map.
	Asset Value
	// Entry is the whole 721 value exactly as Koios returned it.
	Entry json.RawMessage
}

// ReadShared721 looks for the shared-asset form in txMeta, the whole
// metadata of one transaction keyed by label. It is found only when
// "policyId" is the asset's policy ID, so metadata written for another
// policy minted in the same transaction is never taken.
func ReadShared721(txMeta json.RawMessage, policy, name []byte) Shared721 {
	var r Shared721
	var labels map[string]json.RawMessage
	if json.Unmarshal(txMeta, &labels) != nil {
		return r
	}
	raw721, ok := labels["721"]
	if !ok {
		return r
	}
	m, err := FromJSON(raw721)
	if err != nil || m.Kind != KindMap {
		return r
	}
	id, ok := m.Get("policyId")
	if !ok || id.Kind != KindText || !strings.EqualFold(strings.TrimSpace(id.Text), hex.EncodeToString(policy)) {
		return r
	}
	asset, ok := m.Get("asset")
	if !ok || asset.Kind != KindMap {
		return r
	}
	tokens, ok := m.Get("tokens")
	if !ok || tokens.Kind != KindMap {
		return r
	}
	r.Found, r.Asset, r.Entry = true, asset, raw721
	if v, ok := m.Get("cnftFormatVersion"); ok {
		r.FormatVersion = v.Text
	}
	if utf8.Valid(name) {
		if t, ok := tokens.Get(string(name)); ok {
			r.Listed = true
			if t.Kind == KindText {
				r.Name = t.Text
			}
		}
	}
	if !r.Listed {
		r.Guess = "the asset is not among the names under tokens"
	}
	return r
}

// ExtractShared reads the references out of the "asset" map of the
// shared-asset form: "ipfs" (with "mimeType" as its declared type), the
// "ipfs" of every "gallery" entry (with that entry's "mimeType"), and any
// other text in the map that parses as an IPFS reference. Fields are named
// from "asset": "asset.ipfs", "asset.gallery[0].ipfs" and so on.
func ExtractShared(asset Value) (refs []Reference, notes []string) {
	if asset.Kind != KindMap {
		return nil, []string{"asset is not a map"}
	}
	w := walker{seen: map[string]bool{}}
	text := func(m Value, k string) string {
		if v, ok := m.Get(k); ok {
			s, _, _ := v.Joined()
			return s
		}
		return ""
	}
	read := func(field string, v Value, mediaType string) {
		s, list, ok := v.Joined()
		if !ok {
			// Not text: record that, and let the walk look inside it.
			refs = append(refs, Reference{Ref: Ref{Class: ClassNotText, Value: describe(v)}, Field: field, List: list})
			return
		}
		r := ParseRef(s)
		if r.Class != ClassIPFSUnreadable {
			w.seen[field] = true
		}
		refs = append(refs, Reference{Ref: r, Field: field, List: list, MediaType: mediaType})
	}
	if v, ok := asset.Get("ipfs"); ok {
		read("asset.ipfs", v, text(asset, "mimeType"))
	} else {
		notes = append(notes, "no asset.ipfs field")
	}
	if g, ok := asset.Get("gallery"); ok && g.Kind == KindList {
		for i, e := range g.List {
			if e.Kind != KindMap {
				continue
			}
			if v, ok := e.Get("ipfs"); ok {
				read(fmt.Sprintf("asset.gallery[%d].ipfs", i), v, text(e, "mimeType"))
			}
		}
	}
	w.walk("asset", asset, 0)
	return append(refs, w.refs...), append(notes, w.notes...)
}

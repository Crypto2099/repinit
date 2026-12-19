package tokenmeta

import (
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// OtherLabel is what was found for one asset whose metadata is written in
// CIP-25's layout under a metadata label that is not 721.
//
// CIP-25 §Specification registers one label, 721, and both of its CDDL
// files fix it ("metadata = { 721 : uint => label_metadata }"), so no CIP
// defines this, and a find is always a guess. It is on chain all the same.
// One mainnet policy of 211 tokens writes
//
//	{"<number>": {"<policy ID in hex>": {"<asset name>": {"name": ...,
//	  "image": "ipfs://ipfs/<CID>", ...}}}}
//
// with the token's own number as the label (76 for the token numbered 76).
// Each of the 31 of its tokens read on 2026-12-09, minted between
// 2021-06-21 and 2021-07-27, has this form, and none has label 721. A
// fungible token of another policy has the same layout under label 20, with
// "ticker", "decimals", "url", "desc" and an "icon" that is an ipfs:// link.
// Label 20 is not in CIP-10's registry as read on 2026-12-09.
type OtherLabel struct {
	Found bool
	// Label is the metadata label the entry is under, as written.
	Label          string
	PolicyKey      KeyForm
	NameKey        KeyForm
	PolicyKeyGiven string
	NameKeyGiven   string
	// Entry is the asset's metadata exactly as Koios returned it.
	Entry    json.RawMessage
	Metadata Value
}

// ReadOtherLabel looks for the asset's entry under every label of txMeta
// except 721, where txMeta is the whole metadata of one transaction keyed by
// label. An entry is a map directly under the label with the policy ID as a
// key, holding a map with the asset name as a key, whose value is a map.
//
// Only the key forms CIP-25 defines are tried: the policy ID as hex text or
// as bytes, and the asset name as UTF-8 text or as bytes. The label is
// already a guess, and no second one is stacked on it. Labels are tried in
// numeric order and the first match is taken.
func ReadOtherLabel(txMeta json.RawMessage, policy, name []byte) OtherLabel {
	var r OtherLabel
	var labels map[string]json.RawMessage
	if json.Unmarshal(txMeta, &labels) != nil {
		return r
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		if k != "721" {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		a, errA := strconv.ParseUint(keys[i], 10, 64)
		b, errB := strconv.ParseUint(keys[j], 10, 64)
		if errA == nil && errB == nil && a != b {
			return a < b
		}
		return keys[i] < keys[j]
	})
	ph := hex.EncodeToString(policy)
	var nameKeys []nameCandidate
	if utf8.Valid(name) {
		nameKeys = append(nameKeys, nameCandidate{key: string(name), form: KeyText})
	}
	nameKeys = append(nameKeys, nameCandidate{key: "0x" + hex.EncodeToString(name), form: KeyBytes, fold: true})
	for _, label := range keys {
		var under map[string]json.RawMessage
		if json.Unmarshal(labels[label], &under) != nil {
			continue
		}
		given := make([]string, 0, len(under))
		for k := range under {
			given = append(given, k)
		}
		sort.Strings(given)
		for _, pk := range []struct {
			key  string
			form KeyForm
		}{{ph, KeyText}, {"0x" + ph, KeyBytes}} {
			for _, k := range given {
				if !strings.EqualFold(k, pk.key) {
					continue
				}
				var assets map[string]json.RawMessage
				if json.Unmarshal(under[k], &assets) != nil {
					continue
				}
				for _, nk := range nameKeys {
					key, entry, ok := findKey(assets, nk.key, nk.fold)
					if !ok {
						continue
					}
					v, err := FromJSON(entry)
					if err != nil || v.Kind != KindMap {
						continue
					}
					return OtherLabel{
						Found: true, Label: label,
						PolicyKey: pk.form, PolicyKeyGiven: k,
						NameKey: nk.form, NameKeyGiven: key,
						Entry: entry, Metadata: v,
					}
				}
			}
		}
	}
	return r
}

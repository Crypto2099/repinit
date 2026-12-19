package tokenmeta

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"unicode/utf8"
)

// KeyForm is how a policy ID or asset name was written as a key of the
// label-721 map.
type KeyForm string

const (
	// KeyText is CIP-25 version 1 (version_1.cddl, and §CDDL: the asset
	// name "must be utf-8 encoded and in text format"): the policy ID as its
	// hex digits and the asset name as UTF-8 text.
	KeyText KeyForm = "text"
	// KeyBytes is CIP-25 version 2 (version_2.cddl: "the raw bytes"). Koios
	// and cardano-db-sync write a byte string in JSON as "0x" followed by
	// its hex digits, so it cannot be told apart from text that happens to
	// start with "0x".
	KeyBytes KeyForm = "bytes"
	// KeyHexText is an asset name written as its hex digits in text. CIP-25
	// does not allow it, but minters have used it, so it is accepted as a
	// guess.
	KeyHexText KeyForm = "hex text"
)

// CIP25 is what a CIP-25 lookup found for one asset in one transaction's
// metadata.
type CIP25 struct {
	Found bool
	// Has721 says the metadata has label 721 at all.
	Has721 bool
	// Version is the 721 map's "version" exactly as written in JSON, or ""
	// when there is none (CIP-25 §CDDL: "If not specified the version is
	// 1").
	Version        string
	PolicyKey      KeyForm
	NameKey        KeyForm
	PolicyKeyGiven string
	NameKeyGiven   string
	// WithoutLabel says the entry was found under the asset name with its
	// CIP-67 label left out.
	WithoutLabel bool
	// Guess is set when the entry was found only through a key form CIP-25
	// does not define for this version, and says which. The entry is then
	// probably, not certainly, this asset's.
	Guess string
	// Refused is set when the only key that matched, in a form CIP-25 does
	// not define, is the standard key of another asset minted in the same
	// transaction. Nothing is found then, and Refused says why.
	Refused string
	// Entry is the asset's metadata exactly as Koios returned it.
	Entry    json.RawMessage
	Metadata Value
}

// ReadCIP25 finds the CIP-25 metadata of the asset with the given policy ID
// and full asset name (raw bytes) in txMeta, the whole metadata of one
// transaction keyed by label. CIP-25 §Rationale, "Retrieve valid metadata
// for a specific token", steps 2 to 4: look up the 721 key, then the policy
// ID, then the asset name.
//
// The standard keys are tried first, across every entry: the asset name as
// UTF-8 text, and in a version 2 map also the asset name as bytes. Only when
// neither is present are other forms tried, and a match is then marked as a
// guess: bytes in a map that is not version 2, the asset name as hex text,
// and for a CIP-67 labelled token the name without its label. others are
// the names of other assets of the same policy known to have been minted in
// the same transaction; a guessed key that is the standard key of one of
// them is that asset's entry, and is refused.
func ReadCIP25(txMeta json.RawMessage, policy, name []byte, others [][]byte) CIP25 {
	var r CIP25
	var labels map[string]json.RawMessage
	if json.Unmarshal(txMeta, &labels) != nil {
		return r
	}
	raw721, ok := labels["721"]
	if !ok || string(raw721) == "null" {
		return r
	}
	r.Has721 = true
	var m721 map[string]json.RawMessage
	if json.Unmarshal(raw721, &m721) != nil {
		return r
	}
	if v, ok := m721["version"]; ok {
		r.Version = string(v)
	}
	v2 := strings.HasPrefix(strings.Trim(r.Version, `"`), "2")

	// Policy keys: hex text (version 1) or bytes (version 2). A policy ID
	// is 28 bytes, so neither form can be read as anything else.
	ph := hex.EncodeToString(policy)
	type policyMap struct {
		given  string
		form   KeyForm
		assets map[string]json.RawMessage
	}
	keys := make([]string, 0, len(m721))
	for k := range m721 {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var pms []policyMap
	for _, pk := range []struct {
		key  string
		form KeyForm
	}{{ph, KeyText}, {"0x" + ph, KeyBytes}} {
		for _, k := range keys {
			if !strings.EqualFold(k, pk.key) {
				continue
			}
			var assets map[string]json.RawMessage
			if json.Unmarshal(m721[k], &assets) == nil {
				pms = append(pms, policyMap{k, pk.form, assets})
			}
		}
	}

	for _, c := range nameCandidates(name, v2) {
		for _, pm := range pms {
			key, entry, ok := findKey(pm.assets, c.key, c.fold)
			if !ok {
				continue
			}
			if c.guess != "" {
				if owner := ownerOf(key, name, others); owner != nil {
					r.Refused = "a 721 entry matched only as a guess (" + c.guess + "), and its key is the standard key of another asset minted in the same transaction"
					continue
				}
			}
			r.Found, r.Refused = true, ""
			r.PolicyKey, r.PolicyKeyGiven = pm.form, pm.given
			r.NameKey, r.NameKeyGiven = c.form, key
			r.WithoutLabel, r.Guess = c.bare, c.guess
			r.Entry = entry
			if v, err := FromJSON(entry); err == nil {
				r.Metadata = v
			} else {
				r.Metadata = Value{Kind: KindOther, Text: "not JSON"}
			}
			return r
		}
	}
	return r
}

type nameCandidate struct {
	key   string
	form  KeyForm
	fold  bool // match the case of hex digits loosely
	bare  bool
	guess string
}

// nameCandidates lists the keys that may hold the asset's entry, standard
// forms first.
func nameCandidates(name []byte, v2 bool) []nameCandidate {
	var std, guesses []nameCandidate
	add := func(n []byte, bare bool) {
		h := hex.EncodeToString(n)
		what := "the asset name"
		if bare {
			what = "the asset name without its CIP-67 label"
		}
		if utf8.Valid(n) {
			c := nameCandidate{key: string(n), form: KeyText, bare: bare}
			if bare {
				c.guess = what + ", as text"
				guesses = append(guesses, c)
			} else {
				std = append(std, c)
			}
		}
		c := nameCandidate{key: "0x" + h, form: KeyBytes, bare: bare}
		switch {
		case bare:
			c.guess = what + ", as bytes"
			guesses = append(guesses, c)
		case v2:
			std = append(std, c)
		default:
			c.guess = what + " as bytes, in a map that is not version 2"
			guesses = append(guesses, c)
		}
		guesses = append(guesses, nameCandidate{key: h, form: KeyHexText, fold: true, bare: bare, guess: what + " as hex text"})
	}
	add(name, false)
	if _, ok := Label(name); ok {
		add(StripLabel(name), true)
	}
	return append(std, guesses...)
}

// findKey finds k in m, ignoring the case of hex digits when fold is set.
func findKey(m map[string]json.RawMessage, k string, fold bool) (string, json.RawMessage, bool) {
	if v, ok := m[k]; ok {
		return k, v, true
	}
	if !fold {
		return "", nil, false
	}
	for mk, v := range m {
		if strings.EqualFold(mk, k) {
			return mk, v, true
		}
	}
	return "", nil, false
}

// ownerOf returns the name in others, other than name itself, whose
// standard key (UTF-8 text, or "0x" and hex for bytes) is key.
func ownerOf(key string, name []byte, others [][]byte) []byte {
	for _, o := range others {
		if bytes.Equal(o, name) {
			continue
		}
		if (utf8.Valid(o) && string(o) == key) || "0x"+hex.EncodeToString(o) == key {
			return o
		}
	}
	return nil
}

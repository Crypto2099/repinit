package tokenmeta

import (
	"encoding/hex"
	"encoding/json"
	"testing"
)

const (
	policyHex = "06b85d3ef96291e8d58e63015727bc83dcf4f1e0eaa117d497fffda5"
	cidV0     = "QmbQDvKJeo2NgGcGdnUiUFibTzuKNK5Uij7jzmK8ZccmWp"
	cidV1     = "bafybeigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi"
)

func TestCIP25Version1TextKeys(t *testing.T) {
	meta := `{"721": {"` + policyHex + `": {"Oasis001": {"name": "Oasis #1", "image": "ipfs://` + cidV0 + `"}, "Oasis002": {"name": "other"}}}, "674": {"msg": ["hi"]}}`
	r := ReadCIP25(json.RawMessage(meta), unhex(t, policyHex), []byte("Oasis001"), nil)
	if !r.Found || r.PolicyKey != KeyText || r.NameKey != KeyText || r.Version != "" {
		t.Fatalf("got %+v", r)
	}
	if name, _ := r.Metadata.Get("name"); name.Text != "Oasis #1" {
		t.Errorf("name %+v", name)
	}
}

// Koios writes CIP-25 version 2 byte keys as "0x" and hex digits, as
// observed for policy 06b85d3e... on 2026-12-08.
func TestCIP25Version2ByteKeys(t *testing.T) {
	meta := `{"721": {"version": 2, "0x` + policyHex + `": {"0x4f61736973436c7562303031": {"name": "Oasis Club #001", "image": "ipfs://` + cidV0 + `"}}}}`
	r := ReadCIP25(json.RawMessage(meta), unhex(t, policyHex), []byte("OasisClub001"), nil)
	if !r.Found || r.PolicyKey != KeyBytes || r.NameKey != KeyBytes || r.Version != "2" {
		t.Fatalf("got %+v", r)
	}
	if r.PolicyKeyGiven != "0x"+policyHex || r.NameKeyGiven != "0x4f61736973436c7562303031" {
		t.Errorf("keys given %q %q", r.PolicyKeyGiven, r.NameKeyGiven)
	}
}

// Mixed forms seen on chain: a byte policy key with the name as hex text,
// and a text policy key with a byte name key, both under "version": 2.
func TestCIP25MixedKeys(t *testing.T) {
	name := unhex(t, "4b597250c5b2c392ef6eecf837e69e13351e409f6576f5a5ae06266805cdfa8b")
	meta := `{"721": {"version": 2, "0x` + policyHex + `": {"4b597250c5b2c392ef6eecf837e69e13351e409f6576f5a5ae06266805cdfa8b": {"name": "bond", "image": "ipfs://` + cidV0 + `"}}}}`
	r := ReadCIP25(json.RawMessage(meta), unhex(t, policyHex), name, nil)
	if !r.Found || r.PolicyKey != KeyBytes || r.NameKey != KeyHexText || r.Guess != "the asset name as hex text" {
		t.Fatalf("byte policy, hex-text name: %+v", r)
	}
	meta = `{"721": {"version": 2, "` + policyHex + `": {"0x4f61736973": {"name": "x"}}}}`
	r = ReadCIP25(json.RawMessage(meta), unhex(t, policyHex), []byte("Oasis"), nil)
	if !r.Found || r.PolicyKey != KeyText || r.NameKey != KeyBytes || r.Guess != "" {
		t.Fatalf("text policy, byte name: %+v", r)
	}
	// Upper-case hex digits in a key still match.
	meta = `{"721": {"` + "06B85D3EF96291E8D58E63015727BC83DCF4F1E0EAA117D497FFFDA5" + `": {"Oasis": {"name": "x"}}}}`
	if r = ReadCIP25(json.RawMessage(meta), unhex(t, policyHex), []byte("Oasis"), nil); !r.Found {
		t.Fatal("upper-case policy key not matched")
	}
}

func TestCIP25NotFound(t *testing.T) {
	for _, meta := range []string{
		`null`,
		`{}`,
		`{"674": {"msg": "x"}}`,
		`{"721": {"nonce": "ec48e6f918a9265a"}}`,
		`{"721": {"` + policyHex + `": {"Other": {}}}}`,
		`{"721": "text"}`,
	} {
		r := ReadCIP25(json.RawMessage(meta), unhex(t, policyHex), []byte("Oasis"), nil)
		if r.Found {
			t.Errorf("%s: found %+v", meta, r)
		}
	}
	if r := ReadCIP25(json.RawMessage(`{"721": {"nonce": "x"}}`), unhex(t, policyHex), []byte("a"), nil); !r.Has721 {
		t.Error("Has721 not set")
	}
}

// The standard key wins over any other form, wherever in the map it is.
func TestCIP25ExactBeforeGuess(t *testing.T) {
	look := func(meta string, name []byte, others ...[]byte) CIP25 {
		t.Helper()
		return ReadCIP25(json.RawMessage(meta), unhex(t, policyHex), name, others)
	}
	nameOf := func(r CIP25) string {
		v, _ := r.Metadata.Get("name")
		return v.Text
	}

	// Version 1: the text key "Oasis" is standard; "0x4f61736973" there is
	// the text key of an asset named "0x4f61736973", or bytes written
	// against the version, and only a guess for "Oasis".
	meta := `{"721": {"` + policyHex + `": {"0x4f61736973": {"name": "literal"}, "Oasis": {"name": "oasis"}}}}`
	if r := look(meta, []byte("Oasis")); nameOf(r) != "oasis" || r.Guess != "" {
		t.Errorf("v1 text first: %+v", r)
	}
	if r := look(meta, []byte("0x4f61736973")); nameOf(r) != "literal" || r.Guess != "" || r.NameKey != KeyText {
		t.Errorf("v1 literal 0x name: %+v", r)
	}
	meta = `{"721": {"` + policyHex + `": {"0x4f61736973": {"name": "bytes"}}}}`
	if r := look(meta, []byte("Oasis")); !r.Found || r.Guess != "the asset name as bytes, in a map that is not version 2" {
		t.Errorf("v1 bytes guess: %+v", r)
	}
	// The same key is refused when the asset literally named by it was
	// minted in the same transaction.
	if r := look(meta, []byte("Oasis"), []byte("0x4f61736973")); r.Found || r.Refused == "" {
		t.Errorf("v1 bytes guess not refused: %+v", r)
	}

	// Version 2: an exact text key still comes before "0x..." bytes, which
	// could be the text key of an asset literally named "0x...".
	meta = `{"721": {"version": 2, "` + policyHex + `": {"0x4f61736973": {"name": "literal"}, "Oasis": {"name": "oasis"}}}}`
	if r := look(meta, []byte("Oasis")); nameOf(r) != "oasis" || r.Guess != "" {
		t.Errorf("v2 text before bytes: %+v", r)
	}
	if r := look(meta, []byte("0x4f61736973")); nameOf(r) != "literal" {
		t.Errorf("v2 literal 0x name: %+v", r)
	}

	// Bytes 0xabcd: the text key "abcd" is the standard key of an asset
	// named "abcd". With the bytes key present it is never used, and on its
	// own it is a guess, refused when "abcd" was minted in the same
	// transaction.
	abcd := []byte{0xab, 0xcd}
	meta = `{"721": {"version": 2, "0x` + policyHex + `": {"abcd": {"name": "ascii"}, "0xabcd": {"name": "bytes"}}}}`
	if r := look(meta, abcd); nameOf(r) != "bytes" || r.Guess != "" {
		t.Errorf("bytes key before hex text: %+v", r)
	}
	if r := look(meta, []byte("abcd")); nameOf(r) != "ascii" || r.Guess != "" {
		t.Errorf("ascii abcd: %+v", r)
	}
	meta = `{"721": {"version": 2, "0x` + policyHex + `": {"abcd": {"name": "ascii"}}}}`
	if r := look(meta, abcd); nameOf(r) != "ascii" || r.Guess != "the asset name as hex text" {
		t.Errorf("hex text guess: %+v", r)
	}
	if r := look(meta, abcd, []byte("abcd")); r.Found || r.Refused == "" {
		t.Errorf("hex text guess not refused: %+v", r)
	}
	// The asset itself in others is not a reason to refuse.
	if r := look(meta, abcd, abcd); !r.Found {
		t.Errorf("refused because of itself: %+v", r)
	}
}

// A CIP-67 labelled token's CIP-25 entry under the name without its label
// is the last guess, after every form of the full name.
func TestCIP25LabelledFallback(t *testing.T) {
	full := append(LabelPrefix(222), "Bud7"...)
	look := func(meta string, others ...[]byte) CIP25 {
		return ReadCIP25(json.RawMessage(meta), unhex(t, policyHex), full, others)
	}
	meta := `{"721": {"` + policyHex + `": {"Bud7": {"name": "bare"}}}}`
	r := look(meta)
	if !r.Found || !r.WithoutLabel || r.Guess != "the asset name without its CIP-67 label, as text" {
		t.Fatalf("got %+v", r)
	}
	if r := look(meta, []byte("Bud7")); r.Found {
		t.Errorf("not refused although Bud7 was minted too: %+v", r)
	}
	meta = `{"721": {"version": 2, "` + policyHex + `": {"Bud7": {"name": "bare"}, "0x` + hex.EncodeToString(full) + `": {"name": "full"}}}}`
	if r := look(meta); r.WithoutLabel || r.Guess != "" {
		t.Errorf("the full name did not win: %+v", r)
	}
}

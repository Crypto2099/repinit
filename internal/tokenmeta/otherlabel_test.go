package tokenmeta

import (
	"encoding/hex"
	"encoding/json"
	"testing"
)

// The mint metadata of the mainnet token Artamint76 as Koios returned it on
// 2026-12-09, with the longer text fields left out: CIP-25's layout under
// label 76, the token's own number, and no label 721.
const (
	artanoPolicy = "ac4113940d3e75d17e296b2e6fff19f853b3e53ef8a881e809029964"
	artanoCID    = "QmZbCSRiT1VLFLoC6nVEujNZVQ4tmAXcweyD17TimEhchS"
	artanoMeta   = `{"76": {"` + artanoPolicy + `": {"Artamint76": {"id": 76, "code": "", "name": "Awaken", "type": "Artano NFT",
		"image": "ipfs://ipfs/` + artanoCID + `", "artist": "Bram", "traits": ["Edition - 09"]}}}}`
)

func TestOtherLabelRealForm(t *testing.T) {
	policy := unhex(t, artanoPolicy)
	r := ReadOtherLabel(json.RawMessage(artanoMeta), policy, []byte("Artamint76"))
	if !r.Found || r.Label != "76" || r.PolicyKey != KeyText || r.NameKey != KeyText || r.NameKeyGiven != "Artamint76" {
		t.Fatalf("got %+v", r)
	}
	if name, _ := r.Metadata.Get("name"); name.Text != "Awaken" {
		t.Errorf("name %+v", name)
	}
	refs, notes := Extract(r.Metadata, 0)
	if len(refs) != 1 || refs[0].Field != "image" || refs[0].Class != ClassIPFS || refs[0].CID.String() != artanoCID {
		t.Errorf("references %+v, notes %v", refs, notes)
	}
	// CIP-25 itself finds nothing here: there is no label 721.
	if c := ReadCIP25(json.RawMessage(artanoMeta), policy, []byte("Artamint76"), nil); c.Found || c.Has721 {
		t.Errorf("CIP-25 lookup: %+v", c)
	}
}

// A fungible token's mint metadata under label 20, as Koios returned it for
// the mainnet token PROXIE on 2026-12-09. The icon is not a field CIP-25
// names, so it is found by the walk over the rest of the entry.
func TestOtherLabelFungibleIcon(t *testing.T) {
	const policy = "20cd68533b47565f3c61efb39c30fdace9963bfa4c0060b613448e3c"
	meta := `{"20": {"` + policy + `": {"PROXIE": {"url": "https://cardanoproxies.io", "desc": "The utility and governance token for Cardano Proxies.",
		"icon": "ipfs://QmZn2uqqSG6CvJB2s3Qz22FrnfEqFVCMePb5m72ySxzgs6", "ticker": "PROXIE", "version": "1.0", "decimals": 6}}}}`
	r := ReadOtherLabel(json.RawMessage(meta), unhex(t, policy), []byte("PROXIE"))
	if !r.Found || r.Label != "20" || r.PolicyKey != KeyText || r.NameKey != KeyText {
		t.Fatalf("got %+v", r)
	}
	refs, _ := Extract(r.Metadata, 0)
	if len(refs) != 1 || refs[0].Field != "icon" || refs[0].Class != ClassIPFS || refs[0].CID.String() != "QmZn2uqqSG6CvJB2s3Qz22FrnfEqFVCMePb5m72ySxzgs6" {
		t.Errorf("references %+v", refs)
	}
}

func TestOtherLabelNotFound(t *testing.T) {
	policy := unhex(t, policyHex)
	entry := `{"name": "Oasis #1", "image": "ipfs://` + cidV0 + `"}`
	for name, meta := range map[string]string{
		"another policy":       `{"76": {"` + artanoPolicy + `": {"Oasis001": ` + entry + `}}}`,
		"another asset":        `{"76": {"` + policyHex + `": {"Oasis002": ` + entry + `}}}`,
		"under 721 only":       `{"721": {"` + policyHex + `": {"Oasis001": ` + entry + `}}}`,
		"entry is not a map":   `{"76": {"` + policyHex + `": {"Oasis001": "ipfs://` + cidV0 + `"}}}`,
		"one level too deep":   `{"86": {"simple_metadata_update": {"` + policyHex + `": {"Oasis001": ` + entry + `}}}}`,
		"asset name as hex":    `{"76": {"` + policyHex + `": {"` + hex.EncodeToString([]byte("Oasis001")) + `": ` + entry + `}}}`,
		"label is not a map":   `{"674": {"msg": ["hi"]}, "76": ["` + policyHex + `"]}`,
		"no metadata":          `null`,
		"policy is not a map":  `{"76": {"` + policyHex + `": "Oasis001"}}`,
		"policy key truncated": `{"76": {"` + policyHex[:54] + `": {"Oasis001": ` + entry + `}}}`,
	} {
		if r := ReadOtherLabel(json.RawMessage(meta), policy, []byte("Oasis001")); r.Found {
			t.Errorf("%s: found %+v", name, r)
		}
	}
}

// Byte keys, as Koios writes them, are taken, and of two labels that both
// hold the entry the lower number wins.
func TestOtherLabelBytesAndOrder(t *testing.T) {
	policy := unhex(t, policyHex)
	name := []byte{0x00, 0x0d, 0xe1, 0x40, 'A'}
	meta := `{"900": {"0x` + policyHex + `": {"0x000DE14041": {"name": "late"}}},
		"77": {"0x` + policyHex + `": {"0x000de14041": {"name": "early"}}},
		"abc": {"0x` + policyHex + `": {"0x000de14041": {"name": "text label"}}}}`
	r := ReadOtherLabel(json.RawMessage(meta), policy, name)
	if !r.Found || r.Label != "77" || r.PolicyKey != KeyBytes || r.NameKey != KeyBytes {
		t.Fatalf("got %+v", r)
	}
	if n, _ := r.Metadata.Get("name"); n.Text != "early" {
		t.Errorf("name %+v", n)
	}
}

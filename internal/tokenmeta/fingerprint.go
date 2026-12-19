// Package tokenmeta holds the Cardano token rules needed to find the files
// a token's metadata points at: the CIP-14 asset fingerprint, CIP-67 asset
// name labels, CIP-25 metadata lookup, CIP-68 datum reading, and the
// extraction and classification of file references.
//
// Everything read from metadata is untrusted text written by whoever minted
// the token. The package only parses it; callers scrub it before printing.
//
// The specifications are at https://github.com/cardano-foundation/CIPs, read
// at commit 0966545 (8 December 2026). Sections are cited by their headings
// there.
package tokenmeta

import (
	"golang.org/x/crypto/blake2b"

	"github.com/crypto2099/repinit/internal/bech32"
)

// Fingerprint returns the CIP-14 asset fingerprint of the asset with the
// given policy ID and asset name, both as raw bytes. CIP-14 §Specification:
// bech32 with the prefix "asset" over the 20-byte blake2b digest of the
// policy ID followed by the asset name. The name is the whole on-chain name,
// so for a CIP-68 token it includes the four label bytes, and a token and its
// reference NFT have different fingerprints.
func Fingerprint(policy, name []byte) string {
	h, err := blake2b.New(20, nil)
	if err != nil {
		panic(err) // only for an invalid size or key
	}
	h.Write(policy)
	h.Write(name)
	s, err := bech32.Encode("asset", h.Sum(nil))
	if err != nil {
		panic(err) // only for an invalid prefix
	}
	return s
}

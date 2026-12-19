package wallet

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/crypto2099/repinit/internal/bech32"
)

// address is one checked wallet address.
type address struct {
	text  string
	stake bool
	// stakeOf is the stake address of the wallet a payment address belongs
	// to, when the address names one.
	stakeOf string
}

// addressError says why an entry is not an address this scan reads. Its
// text never quotes the entry, which may be something the user should not
// have pasted.
type addressError struct{ why string }

func (e *addressError) Error() string { return e.why }

var (
	errTestnet    = &addressError{"is a test network address; this scan reads mainnet only"}
	errNotAddress = &addressError{"is not an address this scan understands; give a stake1... or addr1... address"}
	errChecksum   = &addressError{"is not a valid address: a character is wrong or missing; check it was copied whole"}
	errNetwork    = &addressError{"is not a mainnet address"}
	errLength     = &addressError{"is not a valid address: it is too short or too long for its kind"}
	errKind       = &addressError{"is not a payment or stake address"}
)

// parseAddress checks that s is a mainnet Shelley payment or stake address,
// following CIP-19 (https://github.com/cardano-foundation/CIPs, CIP-0019):
// bech32 with the prefix "addr" or "stake" and a valid checksum
// (§User-facing Encoding), the mainnet network tag 1 in the header byte
// (§Network Tag), and the payload length its header type requires: 56 bytes
// for types 0 to 3 (two 28-byte hashes), 28 bytes and a chain pointer of
// three variable-length numbers for types 4 and 5 (§Pointers), 28 bytes for
// types 6 and 7 (§Shelley Addresses), and 28 bytes for stake addresses,
// types 14 and 15 (§Stake Addresses).
func parseAddress(s string) (address, error) {
	s = strings.TrimSpace(s)
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "addr_test1") || strings.HasPrefix(low, "stake_test1") {
		return address{}, errTestnet
	}
	if !strings.HasPrefix(low, "addr1") && !strings.HasPrefix(low, "stake1") {
		return address{}, errNotAddress
	}
	hrp, data, err := bech32.Decode(s)
	if err != nil || len(data) == 0 {
		return address{}, errChecksum
	}
	switch data[0] & 0x0f {
	case 1:
	case 0:
		return address{}, errTestnet
	default:
		return address{}, errNetwork
	}
	kind := data[0] >> 4
	payload := data[1:]
	a := address{text: low}
	switch {
	case hrp == "stake" && (kind == 14 || kind == 15):
		if len(payload) != 28 {
			return address{}, errLength
		}
		a.stake = true
	case hrp == "addr" && kind <= 3:
		if len(payload) != 56 {
			return address{}, errLength
		}
		// Bytes 28 to 55 of the payload are the wallet's stake key hash
		// (types 0 and 1, stake header type 14) or script hash (types 2
		// and 3, stake header type 15).
		header := byte(0xe1)
		if kind >= 2 {
			header = 0xf1
		}
		if st, err := bech32.Encode("stake", append([]byte{header}, payload[28:]...)); err == nil {
			a.stakeOf = st
		}
	case hrp == "addr" && (kind == 4 || kind == 5):
		if len(payload) < 28 || !pointer(payload[28:]) {
			return address{}, errLength
		}
	case hrp == "addr" && (kind == 6 || kind == 7):
		if len(payload) != 28 {
			return address{}, errLength
		}
	default:
		return address{}, errKind
	}
	return a, nil
}

// pointer reports whether b is exactly three variable-length numbers, as
// CIP-19 §Pointers encodes them: seven bits a byte, the high bit set on
// every byte but the last of each number.
func pointer(b []byte) bool {
	for n := 0; n < 3; n++ {
		i := 0
		for i < len(b) && b[i]&0x80 != 0 {
			i++
		}
		if i >= len(b) {
			return false
		}
		b = b[i+1:]
	}
	return len(b) == 0
}

// Messages for entries that look like secrets. They are fixed: nothing in
// them comes from what was typed.
const (
	phraseMessage = "This looks like a recovery phrase. Nothing was sent anywhere, and what you typed is not shown or saved. This program never needs a recovery phrase or a key: give a stake address (stake1...) or a payment address (addr1...) instead."
	keyMessage    = "This looks like a private key. Nothing was sent anywhere, and what you typed is not shown or saved. This program never needs a recovery phrase or a key: give a stake address (stake1...) or a payment address (addr1...) instead."
)

// checkSecrets looks at every entry before any is used. It returns a fixed
// message when the entries look like a recovery phrase (nine or more plain
// words) or one of them looks like a private key.
func checkSecrets(words []string) (string, bool) {
	plain := 0
	for _, w := range words {
		if privateKey(w) {
			return keyMessage, true
		}
		if plainWord(w) {
			plain++
		}
	}
	if plain >= 9 {
		return phraseMessage, true
	}
	return "", false
}

// plainWord reports whether w is a word of letters only, as the words of a
// recovery phrase are.
func plainWord(w string) bool {
	if len(w) < 3 || len(w) > 12 {
		return false
	}
	for _, r := range w {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return false
		}
	}
	return true
}

// privateKey reports whether w looks like a private key: an extended private
// key ("xprv..."), a key with a CIP-5 secret-key prefix ending in "_sk" or
// "_xsk" (such as addr_xsk, root_xsk, acct_xsk, stake_sk, ed25519_sk and
// ed25519e_sk), with or without the rest of a bech32 string, or the CBOR
// hex of a signing key file (5820, 5840 or 5880 followed by 32, 64 or 128
// bytes in hex).
func privateKey(w string) bool {
	l := strings.ToLower(strings.TrimSpace(w))
	if strings.HasPrefix(l, "xprv") || secretPrefix.MatchString(l) {
		return true
	}
	for _, k := range []struct {
		tag string
		n   int
	}{{"5820", 64}, {"5840", 128}, {"5880", 256}} {
		if len(l) == len(k.tag)+k.n && strings.HasPrefix(l, k.tag) && isHex(l) {
			return true
		}
	}
	return false
}

// publicKey reports whether w looks like a public key: an extended public
// key ("xpub...") or a CIP-5 verification-key prefix ending in "_vk" or
// "_xvk".
func publicKey(w string) bool {
	l := strings.ToLower(strings.TrimSpace(w))
	return strings.HasPrefix(l, "xpub") || publicPrefix.MatchString(l)
}

// CIP-5 key prefixes: letters, digits and underscores ending in _sk, _xsk,
// _vk or _xvk, then the bech32 separator "1" or nothing more.
var (
	secretPrefix = regexp.MustCompile(`^[a-z][a-z0-9_]*_x?sk(1|$)`)
	publicPrefix = regexp.MustCompile(`^[a-z][a-z0-9_]*_x?vk(1|$)`)
)

func isHex(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// ordinal writes n as "1st", "2nd", "3rd", "4th" and so on.
func ordinal(n int) string {
	suffix := "th"
	switch {
	case n%100 >= 11 && n%100 <= 13:
	case n%10 == 1:
		suffix = "st"
	case n%10 == 2:
		suffix = "nd"
	case n%10 == 3:
		suffix = "rd"
	}
	return fmt.Sprintf("%d%s", n, suffix)
}

// short shortens a checked address for a message.
func short(s string) string {
	s = clean(s, 120)
	if len(s) > 24 {
		return s[:14] + "..." + s[len(s)-6:]
	}
	return s
}

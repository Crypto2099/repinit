package bech32

import (
	"strings"
	"testing"
)

// Valid strings from BIP-173 §Test vectors.
var bip173Valid = []string{
	"A12UEL5L",
	"a12uel5l",
	"an83characterlonghumanreadablepartthatcontainsthenumber1andtheexcludedcharactersbio1tt5tgs",
	"abcdef1qpzry9x8gf2tvdw0s3jn54khce6mua7lmqqqxw",
	"11qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqc8247j",
	"split1checkupstagehandshakeupstreamerranterredcaperred2y9e3w",
	"?1ezyfcl",
}

func TestBIP173Valid(t *testing.T) {
	for _, s := range bip173Valid {
		hrp, data, err := Decode(s)
		if err != nil {
			t.Errorf("Decode(%q): %v", s, err)
			continue
		}
		got, err := Encode(hrp, data)
		if err != nil {
			t.Errorf("Encode(%q): %v", hrp, err)
			continue
		}
		if got != strings.ToLower(s) {
			t.Errorf("round trip of %q gave %q", s, got)
		}
	}
}

func TestDecodeRefuses(t *testing.T) {
	for _, s := range []string{
		"a12uel5m",      // checksum changed
		"A12uEL5L",      // mixed case
		"pzry9x0s0muk",  // no separator
		"1pzry9x0s0muk", // empty human-readable part
		"x1b4n0q5v",     // invalid data character b
		"li1dgmt3",      // checksum too short
		"a1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq1", // bad checksum, long
	} {
		if _, _, err := Decode(s); err == nil {
			t.Errorf("Decode(%q) accepted an invalid string", s)
		}
	}
}

// Mainnet addresses from CIP-19 §Test Vectors. They are longer than BIP-173's
// 90-character limit, which Cardano does not apply.
func TestCIP19Mainnet(t *testing.T) {
	cases := []struct {
		s      string
		hrp    string
		header byte
		n      int
	}{
		{"addr1qx2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer3n0d3vllmyqwsx5wktcd8cc3sq835lu7drv2xwl2wywfgse35a3x", "addr", 0x01, 57},
		{"addr1z8phkx6acpnf78fuvxn0mkew3l0fd058hzquvz7w36x4gten0d3vllmyqwsx5wktcd8cc3sq835lu7drv2xwl2wywfgs9yc0hh", "addr", 0x11, 57},
		{"addr1yx2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzerkr0vd4msrxnuwnccdxlhdjar77j6lg0wypcc9uar5d2shs2z78ve", "addr", 0x21, 57},
		{"addr1x8phkx6acpnf78fuvxn0mkew3l0fd058hzquvz7w36x4gt7r0vd4msrxnuwnccdxlhdjar77j6lg0wypcc9uar5d2shskhj42g", "addr", 0x31, 57},
		// A pointer address: the header, a 28-byte key hash and the
		// pointer (2498243, 27, 3) as 4, 1 and 1 variable-length bytes.
		{"addr1gx2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer5pnz75xxcrzqf96k", "addr", 0x41, 35},
		{"addr1vx2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzers66hrl8", "addr", 0x61, 29},
		{"addr1w8phkx6acpnf78fuvxn0mkew3l0fd058hzquvz7w36x4gtcyjy7wx", "addr", 0x71, 29},
		{"stake1uyehkck0lajq8gr28t9uxnuvgcqrc6070x3k9r8048z8y5gh6ffgw", "stake", 0xe1, 29},
		{"stake178phkx6acpnf78fuvxn0mkew3l0fd058hzquvz7w36x4gtcccycj5", "stake", 0xf1, 29},
	}
	for _, c := range cases {
		hrp, data, err := Decode(c.s)
		if err != nil {
			t.Errorf("Decode(%s): %v", c.s, err)
			continue
		}
		if hrp != c.hrp || len(data) != c.n || data[0] != c.header {
			t.Errorf("%s: hrp %q, %d bytes, header %02x; want %q, %d, %02x", c.s, hrp, len(data), data[0], c.hrp, c.n, c.header)
		}
		if again, _ := Encode(hrp, data); again != c.s {
			t.Errorf("round trip of %s gave %s", c.s, again)
		}
	}
}

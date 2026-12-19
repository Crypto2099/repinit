package tokenmeta

import (
	"encoding/hex"
	"testing"
)

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// CIP-14 §Test Vectors, all eight.
func TestFingerprintCIP14Vectors(t *testing.T) {
	cases := []struct{ policy, name, want string }{
		{"7eae28af2208be856f7a119668ae52a49b73725e326dc16579dcc373", "", "asset1rjklcrnsdzqp65wjgrg55sy9723kw09mlgvlc3"},
		{"7eae28af2208be856f7a119668ae52a49b73725e326dc16579dcc37e", "", "asset1nl0puwxmhas8fawxp8nx4e2q3wekg969n2auw3"},
		{"1e349c9bdea19fd6c147626a5260bc44b71635f398b67c59881df209", "", "asset1uyuxku60yqe57nusqzjx38aan3f2wq6s93f6ea"},
		{"7eae28af2208be856f7a119668ae52a49b73725e326dc16579dcc373", "504154415445", "asset13n25uv0yaf5kus35fm2k86cqy60z58d9xmde92"},
		{"1e349c9bdea19fd6c147626a5260bc44b71635f398b67c59881df209", "504154415445", "asset1hv4p5tv2a837mzqrst04d0dcptdjmluqvdx9k3"},
		{"1e349c9bdea19fd6c147626a5260bc44b71635f398b67c59881df209", "7eae28af2208be856f7a119668ae52a49b73725e326dc16579dcc373", "asset1aqrdypg669jgazruv5ah07nuyqe0wxjhe2el6f"},
		{"7eae28af2208be856f7a119668ae52a49b73725e326dc16579dcc373", "1e349c9bdea19fd6c147626a5260bc44b71635f398b67c59881df209", "asset17jd78wukhtrnmjh3fngzasxm8rck0l2r4hhyyt"},
		{"7eae28af2208be856f7a119668ae52a49b73725e326dc16579dcc373", "0000000000000000000000000000000000000000000000000000000000000000", "asset1pkpwyknlvul7az0xx8czhl60pyel45rpje4z8w"},
	}
	for _, c := range cases {
		if got := Fingerprint(unhex(t, c.policy), unhex(t, c.name)); got != c.want {
			t.Errorf("Fingerprint(%s, %s) = %s, want %s", c.policy, c.name, got, c.want)
		}
	}
}

// A CIP-68 token's fingerprint is over its full name, label included, so it
// differs from its reference NFT's. Values as Koios reported them for one
// public policy on 2026-12-08.
func TestFingerprintIncludesLabel(t *testing.T) {
	policy := unhex(t, "2e14569d1b62b461d8723664edafc8ac2ef005586cb028c7b488030f")
	ref := unhex(t, "000643b0566f6c746169726552574157696e655f30303537")
	if got := Fingerprint(policy, ref); got != "asset14qyxsk4d6gypud9ydhj73aerp4e90hxe7ht3fq" {
		t.Errorf("reference NFT fingerprint %s", got)
	}
	user := unhex(t, "000de140566f6c746169726552574157696e655f33353831")
	if got := Fingerprint(policy, user); got != "asset1ecqkm6w5kgpf9geth9we5y6vn35f7wcs6lskpf" {
		t.Errorf("user token fingerprint %s", got)
	}
}

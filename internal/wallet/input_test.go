package wallet

import (
	"errors"
	"strings"
	"testing"
)

func TestParseInputReadsAddressesAndPolicyIDs(t *testing.T) {
	pol := strings.Repeat("a1", 28)
	in, err := ParseInput("  " + strings.ToUpper(pol) + " ")
	if err != nil || in.Kind != InputPolicy || in.Policy != pol {
		t.Errorf("policy: %+v, %v", in, err)
	}
	if o := in.ScanOptions(50); o.Policy != pol || len(o.Addresses) != 0 || o.History != 50 {
		t.Errorf("options %+v", o)
	}
	// An address of a wallet is read through its stake address.
	in, err = ParseInput(base1)
	if err != nil || in.Kind != InputWallet || in.Address != stake1 || !in.FromPayment || in.NoStake || in.Short != short(stake1) {
		t.Errorf("base address: %+v, %v", in, err)
	}
	if o := in.ScanOptions(0); len(o.Addresses) != 1 || o.Addresses[0] != stake1 {
		t.Errorf("options %+v", o)
	}
	in, err = ParseInput(stake1)
	if err != nil || in.Address != stake1 || in.FromPayment || in.NoStake {
		t.Errorf("stake address: %+v, %v", in, err)
	}
	in, err = ParseInput(enter)
	if err != nil || in.Address != enter || in.FromPayment || !in.NoStake {
		t.Errorf("enterprise address: %+v, %v", in, err)
	}
}

// A refusal never quotes the line, whatever it was.
func TestParseInputRefusalsNameWhatToPasteInstead(t *testing.T) {
	for line, want := range map[string]string{
		"$handle": "ADA Handle",
		"asset1rjklcrnsdzqp65wjgrg55sy9723kw09mlgvlc3":                    "fingerprint",
		strings.Repeat("a1", 28) + "4275643":                              "", // odd length: not an asset ID, not an address
		strings.Repeat("a1", 28) + "42756431":                             "policy ID followed by the token's name",
		"addr_test1vz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzerspjrlsz": "test network",
		"hello world": "not an address or a policy ID",
		"":            "not an address or a policy ID",
	} {
		_, err := ParseInput(line)
		var ie *InputError
		if !errors.As(err, &ie) {
			t.Errorf("%q: error %v", line, err)
			continue
		}
		if !strings.Contains(ie.Message, want) {
			t.Errorf("%q: %q lacks %q", line, ie.Message, want)
		}
		if line != "" && strings.Contains(ie.Message, line) {
			t.Errorf("%q: the refusal quotes the line", line)
		}
	}
}

func TestScreenSecretFindsKeysAndPhrases(t *testing.T) {
	phrase := "witch collapse practice feed shame open despair creek road again ice least"
	for line, want := range map[string]Screened{
		phrase:                    ScreenedPhrase,
		"xprv1abcdefghijkl":       ScreenedPrivateKey,
		"stake_xsk1abcdefghijkl":  ScreenedPrivateKey,
		"xpub1abcdefghijkl":       ScreenedPublicKey,
		"addr_vk1abcdefghijkl":    ScreenedPublicKey,
		base1:                     ScreenedNothing,
		strings.Repeat("a1", 28):  ScreenedNothing,
		"$handle":                 ScreenedNothing,
		"witch collapse practice": ScreenedNothing,
	} {
		if got := ScreenSecret(line); got != want {
			t.Errorf("%q: %d, want %d", line, got, want)
		}
	}
}

package wallet

import (
	"errors"
	"strings"
	"unicode"
)

// InputKind says what a pasted line named.
type InputKind int

const (
	// InputWallet is an address: the wallet it belongs to is read.
	InputWallet InputKind = iota + 1
	// InputPolicy is a policy ID.
	InputPolicy
)

// Input is a checked address or policy ID, as the wizard takes it.
type Input struct {
	Kind InputKind
	// Policy is the policy ID in lower-case hex, for InputPolicy.
	Policy string
	// Address is the one address sent to Koios for InputWallet: the wallet's
	// stake address when the pasted address names one, otherwise the pasted
	// address itself. Short is its shortened form, for the screen and the
	// log; Policy is public and shown whole.
	Address string
	Short   string
	// FromPayment says the pasted address was one address of a wallet, so
	// the whole wallet is read through its stake address.
	FromPayment bool
	// NoStake says the pasted address does not name its wallet's stake key
	// (an enterprise or pointer address, CIP-19 §Shelley Addresses), so only
	// that one address is read.
	NoStake bool
}

// ScanOptions are the options a scan of the input takes. history is how
// many mint histories may be read.
func (in Input) ScanOptions(history int) ScanOptions {
	if in.Kind == InputPolicy {
		return ScanOptions{Policy: in.Policy, History: history}
	}
	return ScanOptions{Addresses: []string{in.Address}, History: history}
}

// Screened says what ScreenSecret found in a line.
type Screened int

const (
	ScreenedNothing Screened = iota
	// ScreenedPhrase is nine or more plain words, as a recovery phrase is.
	ScreenedPhrase
	// ScreenedPrivateKey is a private key or a signing key file's bytes.
	ScreenedPrivateKey
	// ScreenedPublicKey is an extended or verification public key.
	ScreenedPublicKey
)

// ScreenSecret says whether line looks like a recovery phrase, a private key
// or a public key. A caller refuses such a line without showing, sending,
// looking up or logging it.
func ScreenSecret(line string) Screened {
	words := strings.Fields(line)
	if msg, ok := checkSecrets(words); ok {
		if msg == keyMessage {
			return ScreenedPrivateKey
		}
		return ScreenedPhrase
	}
	for _, w := range words {
		if publicKey(w) {
			return ScreenedPublicKey
		}
	}
	return ScreenedNothing
}

// InputError is a refusal of a pasted line in plain words. Its text never
// quotes the line.
type InputError struct{ Message string }

func (e *InputError) Error() string { return e.Message }

// ParseInput checks that line is a mainnet address or a policy ID (56 hex
// digits, in either case). Callers screen it first with ScreenSecret and
// for their own secrets. A fingerprint, an asset ID and a handle get a plain
// refusal saying what to paste instead; so does anything else that is not
// an address.
func ParseInput(line string) (Input, error) {
	// Pages sometimes put invisible format characters into long strings so
	// they wrap; they are not part of the address.
	s := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, line))
	low := strings.ToLower(s)
	switch {
	case len(low) == 56 && isHex(low):
		return Input{Kind: InputPolicy, Policy: low}, nil
	case strings.HasPrefix(s, "$"):
		return Input{}, &InputError{"An ADA Handle cannot be used. Paste the wallet's address (it starts with addr1 or stake1) or the policy ID."}
	case strings.HasPrefix(low, "asset1"):
		return Input{}, &InputError{"That is a token's fingerprint, which names one token. Paste the wallet's address (it starts with addr1 or stake1) or the policy ID of the project."}
	case len(low) > 56 && len(low) <= 56+64 && len(low)%2 == 0 && isHex(low):
		return Input{}, &InputError{"That is a token's ID: a policy ID followed by the token's name. Paste only the first 56 characters, which are the policy ID."}
	}
	a, err := parseAddress(s)
	if err != nil {
		if errors.Is(err, errNotAddress) {
			return Input{}, &InputError{"That is not an address or a policy ID. Paste an address (it starts with addr1 or stake1) or a policy ID (56 letters and digits)."}
		}
		return Input{}, &InputError{"That " + err.Error() + "."}
	}
	stakes, payments, sent, _, err := Route(ScanOptions{Addresses: []string{a.text}})
	if err != nil || len(sent) != 1 {
		return Input{}, &InputError{"That is not an address this program can read."}
	}
	in := Input{Kind: InputWallet, Address: sent[0], Short: short(sent[0])}
	switch {
	case len(stakes) == 1 && !a.stake:
		in.FromPayment = true
	case len(payments) == 1 && a.stakeOf == "":
		in.NoStake = true
	}
	return in, nil
}

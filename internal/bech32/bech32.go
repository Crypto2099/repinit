// Package bech32 encodes and decodes bech32 strings as BIP-173 defines them
// (https://github.com/bitcoin/bips/blob/master/bip-0173.mediawiki), with the
// one difference Cardano makes: no limit on the length of the string. CIP-19
// §User-facing Encoding says Shelley and stake addresses use bech32 "with
// the exception that Cardano does not impose a length limit on the sequence
// of characters", and CIP-14 §Specification encodes asset fingerprints with
// the same scheme.
//
// Only the original bech32 checksum is supported, not bech32m, because that
// is the one Cardano uses.
package bech32

import (
	"errors"
	"fmt"
	"strings"
)

const charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

var generator = [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}

func polymod(values []byte) uint32 {
	chk := uint32(1)
	for _, v := range values {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ uint32(v)
		for i := 0; i < 5; i++ {
			if (top>>i)&1 == 1 {
				chk ^= generator[i]
			}
		}
	}
	return chk
}

func hrpExpand(hrp string) []byte {
	out := make([]byte, 0, len(hrp)*2+1)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]>>5)
	}
	out = append(out, 0)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]&31)
	}
	return out
}

func checksum(hrp string, data []byte) []byte {
	values := append(hrpExpand(hrp), data...)
	values = append(values, 0, 0, 0, 0, 0, 0)
	mod := polymod(values) ^ 1
	out := make([]byte, 6)
	for i := range out {
		out[i] = byte(mod>>(5*(5-i))) & 31
	}
	return out
}

// Encode returns the bech32 string for hrp and data, where data is plain
// bytes; Encode converts them to 5-bit groups itself.
func Encode(hrp string, data []byte) (string, error) {
	if hrp == "" {
		return "", errors.New("bech32: empty human-readable part")
	}
	for i := 0; i < len(hrp); i++ {
		if hrp[i] < 33 || hrp[i] > 126 {
			return "", errors.New("bech32: invalid character in human-readable part")
		}
	}
	hrp = strings.ToLower(hrp)
	five := convertBits(data, 8, 5, true)
	var b strings.Builder
	b.WriteString(hrp)
	b.WriteByte('1')
	for _, v := range append(five, checksum(hrp, five)...) {
		b.WriteByte(charset[v])
	}
	return b.String(), nil
}

// Decode checks s and returns its human-readable part, lower-cased, and its
// data as plain bytes. It refuses mixed case, characters outside the bech32
// set, a bad checksum and padding bits that are not zero.
func Decode(s string) (hrp string, data []byte, err error) {
	if strings.ToLower(s) != s && strings.ToUpper(s) != s {
		return "", nil, errors.New("bech32: mixed upper and lower case")
	}
	s = strings.ToLower(s)
	pos := strings.LastIndexByte(s, '1')
	if pos < 1 || pos+7 > len(s) {
		return "", nil, errors.New("bech32: missing separator or too short")
	}
	hrp = s[:pos]
	for i := 0; i < len(hrp); i++ {
		if hrp[i] < 33 || hrp[i] > 126 {
			return "", nil, errors.New("bech32: invalid character in human-readable part")
		}
	}
	five := make([]byte, 0, len(s)-pos-1)
	for i := pos + 1; i < len(s); i++ {
		v := strings.IndexByte(charset, s[i])
		if v < 0 {
			return "", nil, fmt.Errorf("bech32: invalid character %q", s[i])
		}
		five = append(five, byte(v))
	}
	if polymod(append(hrpExpand(hrp), five...)) != 1 {
		return "", nil, errors.New("bech32: checksum does not match")
	}
	five = five[:len(five)-6]
	data = convertBits(five, 5, 8, false)
	if data == nil {
		return "", nil, errors.New("bech32: invalid padding")
	}
	return hrp, data, nil
}

// convertBits regroups in from groups of `from` bits to groups of `to` bits.
// Without pad it returns nil when the leftover bits are not valid padding.
func convertBits(in []byte, from, to uint, pad bool) []byte {
	var acc uint32
	var bits uint
	maxv := uint32(1)<<to - 1
	out := make([]byte, 0, len(in)*int(from)/int(to)+1)
	for _, v := range in {
		acc = acc<<from | uint32(v)
		bits += from
		for bits >= to {
			bits -= to
			out = append(out, byte(acc>>bits&maxv))
		}
	}
	if pad {
		if bits > 0 {
			out = append(out, byte(acc<<(to-bits)&maxv))
		}
	} else if bits >= from || acc<<(to-bits)&maxv != 0 {
		return nil
	}
	return out
}

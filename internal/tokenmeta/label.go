package tokenmeta

import "fmt"

// CIP-67 §CRC-8: the checksum of a label uses CRC-8 with polynomial 0x07,
// no reflection, initial value 0 and no final XOR, which is what the lookup
// table printed in the CIP computes.
var crc8Table = func() (t [256]byte) {
	for i := range t {
		c := byte(i)
		for range 8 {
			if c&0x80 != 0 {
				c = c<<1 ^ 0x07
			} else {
				c <<= 1
			}
		}
		t[i] = c
	}
	return t
}()

func crc8(b []byte) byte {
	var c byte
	for _, x := range b {
		c = crc8Table[c^x]
	}
	return c
}

// Label reads the CIP-67 asset name label at the start of name. CIP-67
// §Specification: the first four bytes are `0000 | 16-bit label | CRC-8 of
// the label | 0000`. A name is labelled only when both four-bit brackets are
// zero and the checksum matches; anything else is an ordinary name.
func Label(name []byte) (label int, ok bool) {
	if len(name) < 4 || name[0]&0xf0 != 0 || name[3]&0x0f != 0 {
		return 0, false
	}
	v := uint32(name[0])<<24 | uint32(name[1])<<16 | uint32(name[2])<<8 | uint32(name[3])
	n := uint16(v >> 12)
	sum := byte(v >> 4)
	if crc8([]byte{byte(n >> 8), byte(n)}) != sum {
		return 0, false
	}
	return int(n), true
}

// LabelPrefix returns the four bytes that start an asset name carrying the
// given CIP-67 label.
func LabelPrefix(label int) []byte {
	n := uint16(label)
	sum := crc8([]byte{byte(n >> 8), byte(n)})
	v := uint32(n)<<12 | uint32(sum)<<4
	return []byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
}

// StripLabel returns name without its CIP-67 label, or name unchanged when
// it carries none. CIP-68 §222 NFT Standard, Pattern (and the same section
// of §333 and §444): a token and its reference NFT "MUST have an identical
// name", each preceded by its own label. §222's Metadata CDDL keys the
// version 4 nested map by this unlabelled name ("without label prefix").
func StripLabel(name []byte) []byte {
	if _, ok := Label(name); ok {
		return name[4:]
	}
	return name
}

// LabelName describes a label registered in CIP-67's registry.json at the
// commit this package was written against.
func LabelName(label int) string {
	switch label {
	case 100:
		return "CIP-68 reference NFT"
	case 222:
		return "CIP-68 NFT"
	case 333:
		return "CIP-68 fungible token"
	case 444:
		return "CIP-68 rich fungible token"
	case 500:
		return "CIP-102 token"
	}
	return fmt.Sprintf("label %d (not in the registry)", label)
}

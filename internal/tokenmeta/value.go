package tokenmeta

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// Kind says what a metadata value holds.
type Kind int

const (
	KindNull  Kind = iota
	KindText       // text, or CIP-68 bytes that are valid UTF-8
	KindBytes      // CIP-68 bytes that are not valid UTF-8; Text holds their hex
	KindInt        // Text holds the decimal digits
	KindList
	KindMap
	KindConstr // a Plutus constructor: Text holds its index, List its fields
	KindOther  // anything else (a boolean, a fraction, nesting too deep)
)

// Value is token metadata in one shape, whether it came from CIP-25
// transaction metadata (JSON) or from a CIP-68 datum (Plutus data).
type Value struct {
	Kind Kind
	Text string
	// Raw holds the bytes of a Plutus byte string, whether or not they are
	// valid UTF-8, so that a list of byte strings can be joined before it is
	// decoded. It is nil for JSON text.
	Raw  []byte
	List []Value
	Map  []Entry
}

// tooDeep is the Text of a value cut off because it nests more than
// maxDepth levels.
const tooDeep = "nested too deeply"

// Entry is one key and value of a map. Raw holds the key's bytes when the
// key was Plutus bytes, so it can be compared with a policy ID or asset name
// whatever those bytes are; it is nil for a JSON key.
type Entry struct {
	Key   string
	Raw   []byte
	Value Value
}

// Get returns the first value under the text key k.
func (v Value) Get(k string) (Value, bool) {
	if all := v.All(k); len(all) > 0 {
		return all[0], true
	}
	return Value{}, false
}

// All returns every value under the text key k, in order. A Plutus map may
// repeat a key; JSON from Koios cannot.
func (v Value) All(k string) []Value {
	if v.Kind != KindMap {
		return nil
	}
	var out []Value
	for _, e := range v.Map {
		if e.Key == k {
			out = append(out, e.Value)
		}
	}
	return out
}

// Joined returns the text of v. A list whose items are all text or byte
// strings is joined with nothing between the parts. CIP-25 §CDDL, in the
// list under the links to the CDDL files: an `image` longer than 64
// characters may be an array that "viewers will automatically concatenate";
// CIP-68 §222 NFT Standard, Metadata, writes `image` and `src` as
// `uri = bounded_bytes / [ * bounded_bytes ] ; UTF-8`, so for Plutus data
// the bytes of the parts are joined first and decoded once, which keeps a
// character split between two parts whole. list reports whether v was a
// list.
func (v Value) Joined() (s string, list, ok bool) {
	switch v.Kind {
	case KindText:
		return v.Text, false, true
	case KindList:
		if len(v.List) == 0 {
			return "", true, false
		}
		var b []byte
		for _, x := range v.List {
			switch {
			case x.Raw != nil && (x.Kind == KindText || x.Kind == KindBytes):
				b = append(b, x.Raw...)
			case x.Kind == KindText:
				b = append(b, x.Text...)
			default:
				return "", true, false
			}
		}
		if !utf8.Valid(b) {
			return "", true, false
		}
		return string(b), true, true
	}
	return "", false, false
}

// maxDepth bounds how deeply metadata may nest before the rest is treated as
// unreadable, so hostile nesting cannot exhaust the stack.
const maxDepth = 64

// FromJSON converts JSON transaction metadata, as Koios returns it, to a
// Value. Object keys come out sorted, because Koios's JSON has already lost
// the on-chain order.
func FromJSON(raw json.RawMessage) (Value, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var x any
	if err := dec.Decode(&x); err != nil {
		return Value{}, err
	}
	return fromAny(x, 0), nil
}

func fromAny(x any, depth int) Value {
	if depth > maxDepth {
		return Value{Kind: KindOther, Text: tooDeep}
	}
	switch t := x.(type) {
	case nil:
		return Value{Kind: KindNull}
	case string:
		return Value{Kind: KindText, Text: t}
	case json.Number:
		if _, err := t.Int64(); err == nil || isDigits(t.String()) {
			return Value{Kind: KindInt, Text: t.String()}
		}
		return Value{Kind: KindOther, Text: t.String()}
	case bool:
		return Value{Kind: KindOther, Text: fmt.Sprint(t)}
	case []any:
		v := Value{Kind: KindList, List: make([]Value, len(t))}
		for i, e := range t {
			v.List[i] = fromAny(e, depth+1)
		}
		return v
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		v := Value{Kind: KindMap, Map: make([]Entry, len(keys))}
		for i, k := range keys {
			v.Map[i] = Entry{Key: k, Value: fromAny(t[k], depth+1)}
		}
		return v
	}
	return Value{Kind: KindOther}
}

func isDigits(s string) bool {
	s = strings.TrimPrefix(s, "-")
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// Plutus is Plutus data in the detailed JSON form cardano-db-sync stores and
// Koios returns: {"constructor": n, "fields": [...]}, {"map": [{"k", "v"}]},
// {"list": [...]}, {"int": n} or {"bytes": "hex"}.
type Plutus struct {
	Constructor *json.Number      `json:"constructor"`
	Fields      []json.RawMessage `json:"fields"`
	Map         []struct {
		K json.RawMessage `json:"k"`
		V json.RawMessage `json:"v"`
	} `json:"map"`
	List  []json.RawMessage `json:"list"`
	Int   *json.Number      `json:"int"`
	Bytes *string           `json:"bytes"`
}

// ParsePlutus decodes one level of Plutus data JSON.
func ParsePlutus(raw json.RawMessage) (Plutus, error) {
	var p Plutus
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	err := dec.Decode(&p)
	return p, err
}

// FromPlutus converts Plutus data JSON to a Value. CIP-68 §222 NFT Standard,
// "Retrieve metadata as 3rd party" step 5: bytes become UTF-8 text where they
// are valid UTF-8 and stay hex otherwise; Value.Raw keeps the bytes either
// way. Map keys follow the same rule and keep their bytes in Entry.Raw. A
// constructor keeps its index and its fields, so references inside it can
// still be found.
func FromPlutus(raw json.RawMessage) Value {
	v, _ := fromPlutus(raw, 0)
	return v
}

func fromPlutus(raw json.RawMessage, depth int) (Value, []byte) {
	if depth > maxDepth {
		return Value{Kind: KindOther, Text: tooDeep}, nil
	}
	p, err := ParsePlutus(raw)
	if err != nil {
		return Value{Kind: KindOther, Text: "not Plutus data"}, nil
	}
	switch {
	case p.Bytes != nil:
		b, err := hex.DecodeString(*p.Bytes)
		if err != nil {
			return Value{Kind: KindOther, Text: "bytes that are not hex"}, nil
		}
		if utf8.Valid(b) {
			return Value{Kind: KindText, Text: string(b), Raw: b}, b
		}
		return Value{Kind: KindBytes, Text: hex.EncodeToString(b), Raw: b}, b
	case p.Int != nil:
		return Value{Kind: KindInt, Text: p.Int.String()}, nil
	case p.Map != nil:
		v := Value{Kind: KindMap, Map: make([]Entry, 0, len(p.Map))}
		for _, kv := range p.Map {
			k, kraw := fromPlutus(kv.K, depth+1)
			val, _ := fromPlutus(kv.V, depth+1)
			key := k.Text
			if k.Kind != KindText && k.Kind != KindBytes && k.Kind != KindInt {
				key = "?"
			}
			v.Map = append(v.Map, Entry{Key: key, Raw: kraw, Value: val})
		}
		return v, nil
	case p.List != nil:
		v := Value{Kind: KindList, List: make([]Value, 0, len(p.List))}
		for _, e := range p.List {
			x, _ := fromPlutus(e, depth+1)
			v.List = append(v.List, x)
		}
		return v, nil
	case p.Constructor != nil:
		v := Value{Kind: KindConstr, Text: p.Constructor.String(), List: make([]Value, 0, len(p.Fields))}
		for _, f := range p.Fields {
			x, _ := fromPlutus(f, depth+1)
			v.List = append(v.List, x)
		}
		return v, nil
	}
	return Value{Kind: KindOther, Text: "unknown Plutus data"}, nil
}

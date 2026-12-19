package tokenmeta

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

// Helpers that write Plutus data in the detailed JSON form Koios returns.
func pb(s string) string   { return `{"bytes": "` + hex.EncodeToString([]byte(s)) + `"}` }
func pbx(h string) string  { return `{"bytes": "` + h + `"}` }
func pint(n string) string { return `{"int": ` + n + `}` }
func plist(xs ...string) string {
	return `{"list": [` + strings.Join(xs, ", ") + `]}`
}
func pmap(kv ...string) string {
	var parts []string
	for i := 0; i+1 < len(kv); i += 2 {
		parts = append(parts, `{"k": `+kv[i]+`, "v": `+kv[i+1]+`}`)
	}
	return `{"map": [` + strings.Join(parts, ", ") + `]}`
}
func datum(fields ...string) string {
	return `{"fields": [` + strings.Join(fields, ", ") + `], "constructor": 0}`
}

const policy68 = "2e14569d1b62b461d8723664edafc8ac2ef005586cb028c7b488030f"

// A direct (versions 1 to 3) datum, keyed by label as Koios gives it, with
// image written as a list of byte strings (version 3) and a files entry.
func TestCIP68Direct(t *testing.T) {
	md := pmap(
		pb("name"), pb("Wine 3581"),
		pb("image"), plist(pb("ipfs://"), pb(cidV0)),
		pb("files"), plist(pmap(pb("src"), plist(pb("ipfs://"+cidV1[:30]), pb(cidV1[30:]+"/a.png")), pb("mediaType"), pb("image/png"))),
		pb("raw"), pbx("ff00"),
	)
	raw := `{"222": ` + datum(md, pint("3"), `{"fields": [], "constructor": 0}`) + `}`
	name := append(LabelPrefix(222), "Wine_3581"...)
	r := ReadCIP68(json.RawMessage(raw), 222, unhex(t, policy68), name)
	if !r.Found || r.Problem != "" || r.Nested || r.Version != "3" || r.Fields != 3 || r.Label != 222 {
		t.Fatalf("got %+v", r)
	}
	img, _ := r.Metadata.Get("image")
	if s, list, ok := img.Joined(); !ok || !list || s != "ipfs://"+cidV0 {
		t.Errorf("image joined to %q, %v, %v", s, list, ok)
	}
	// Bytes that are not UTF-8 stay hex (CIP-68, Retrieve metadata step 5).
	if v, _ := r.Metadata.Get("raw"); v.Kind != KindBytes || v.Text != "ff00" {
		t.Errorf("raw %+v", v)
	}
	refs, notes := Extract(r.Metadata, 222)
	if len(refs) != 2 || len(notes) != 0 {
		t.Fatalf("refs %+v notes %v", refs, notes)
	}
	if refs[0].Field != "image" || !refs[0].List || refs[0].CID.String() != cidV0 {
		t.Errorf("image ref %+v", refs[0])
	}
	if refs[1].Field != "files[0].src" || !refs[1].List || refs[1].CID.String() != cidV1 || refs[1].Path != "a.png" || refs[1].MediaType != "image/png" {
		t.Errorf("src ref %+v", refs[1])
	}
}

// The datum as Koios returned it for one public token on 2026-12-08, cut to
// the fields that matter: a version 4 nested map keyed by "721", the policy
// ID as bytes and the asset name without its label.
func TestCIP68NestedVersion4(t *testing.T) {
	entry := pmap(pb("name"), pb("Voltaire RWA Wine 3581"), pb("image"), pb("ipfs://"+cidV0))
	other := pmap(pb("name"), pb("Voltaire RWA Wine 4288"), pb("image"), pb("ipfs://"+cidV1))
	md := pmap(pb("721"), pmap(pbx(policy68), pmap(pb("VoltaireRWAWine_3581"), entry, pb("VoltaireRWAWine_4288"), other)))
	raw := `{"222": ` + datum(md, pint("4")) + `}`
	name := append(LabelPrefix(222), "VoltaireRWAWine_3581"...)
	r := ReadCIP68(json.RawMessage(raw), 222, unhex(t, policy68), name)
	if !r.Found || r.Problem != "" || !r.Nested || r.Version != "4" || r.Fields != 2 {
		t.Fatalf("got %+v", r)
	}
	if r.NestedForm != "policy ID as bytes, asset name without label" {
		t.Errorf("form %q", r.NestedForm)
	}
	if n, _ := r.Metadata.Get("name"); n.Text != "Voltaire RWA Wine 3581" {
		t.Errorf("picked %+v", n)
	}
	// A token the map does not describe.
	r = ReadCIP68(json.RawMessage(raw), 222, unhex(t, policy68), append(LabelPrefix(222), "Missing"...))
	if r.Problem == "" {
		t.Error("missing entry not reported")
	}
}

// CIP-68's own nested-map example has no policy level: "721", then the asset
// name, then the metadata.
func TestCIP68NestedExampleWithoutPolicyLevel(t *testing.T) {
	raw := `{"222": {"constructor": 0, "fields": [{"map": [{"k": {"bytes": "373231"}, "v": {"map": [{"k": {"bytes": "5370616365427564204131"}, "v": {"map": [{"k": {"bytes": "6E616D65"}, "v": {"bytes": "5370616365427564"}}, {"k": {"bytes": "696D616765"}, "v": {"bytes": "697066733A2F2F74657374"}}]}}]}}]}, {"int": 4}]}}`
	name := append(LabelPrefix(222), "SpaceBud A1"...)
	r := ReadCIP68(json.RawMessage(raw), 222, unhex(t, policy68), name)
	if r.Problem != "" || !strings.HasPrefix(r.NestedForm, "no policy level") || !strings.Contains(r.Guess, "no policy level") {
		t.Fatalf("got %+v", r)
	}
	if img, _ := r.Metadata.Get("image"); img.Text != "ipfs://test" {
		t.Errorf("image %+v", img)
	}
}

// The direct example datum from CIP-68 §222 NFT Standard, with upper-case
// hex and only two fields.
func TestCIP68SpecExample(t *testing.T) {
	raw := `{"222": {"constructor": 0, "fields": [{"map": [{"k": {"bytes": "6E616D65"}, "v": {"bytes": "5370616365427564"}}, {"k": {"bytes": "696D616765"}, "v": {"bytes": "697066733A2F2F74657374"}}]}, {"int": 1}]}}`
	r := ReadCIP68(json.RawMessage(raw), 222, unhex(t, policy68), append(LabelPrefix(222), "x"...))
	if r.Problem != "" || r.Version != "1" {
		t.Fatalf("got %+v", r)
	}
	refs, _ := Extract(r.Metadata, 222)
	if len(refs) != 1 || refs[0].Class != ClassIPFSUnreadable {
		t.Errorf("ipfs://test should be an unreadable IPFS reference: %+v", refs)
	}
}

func TestCIP68Logo333(t *testing.T) {
	md := pmap(pb("name"), pb("Token"), pb("description"), pb("d"), pb("logo"), plist(pb("data:image/png;base64,iVBO"), pb("Rw0KGgo=")), pb("decimals"), pint("6"))
	raw := `{"333": ` + datum(md, pint("1"), datum()) + `}`
	r := ReadCIP68(json.RawMessage(raw), 333, unhex(t, policy68), append(LabelPrefix(333), "T"...))
	if r.Problem != "" {
		t.Fatal(r.Problem)
	}
	refs, notes := Extract(r.Metadata, 333)
	if len(refs) != 1 || refs[0].Field != "logo" || refs[0].Class != ClassData || refs[0].DataType != "image/png" || !refs[0].List {
		t.Errorf("refs %+v", refs)
	}
	if len(notes) != 0 {
		t.Errorf("notes %v", notes)
	}
}

func TestCIP68Problems(t *testing.T) {
	name := append(LabelPrefix(222), "x"...)
	cases := map[string]string{
		`{"222": {"constructor": 1, "fields": [{"map": []}]}}`: "constructor 0",
		`{"222": {"constructor": 0, "fields": []}}`:            "no fields",
		`{"222": {"constructor": 0, "fields": [{"int": 1}]}}`:  "not a map",
	}
	for raw, want := range cases {
		r := ReadCIP68(json.RawMessage(raw), 222, unhex(t, policy68), name)
		if !r.Found || !strings.Contains(r.Problem, want) {
			t.Errorf("%s: %+v", raw, r)
		}
	}
	for _, raw := range []string{``, `null`, `{}`, `{"222": null}`} {
		if r := ReadCIP68(json.RawMessage(raw), 222, unhex(t, policy68), name); r.Found {
			t.Errorf("%q: found", raw)
		}
	}
}

// In a nested map the exact key (the asset name without its label, as
// bytes) wins over every other form, wherever it is in the map; another
// form is used only when the exact key is missing, and is marked a guess.
func TestCIP68NestedExactBeforeGuess(t *testing.T) {
	oasis := append(LabelPrefix(222), "Oasis"...)
	// The text "4f61736973" is the exact key of an asset named
	// "4f61736973", listed before the exact key of "Oasis".
	inner := pmap(pb("4f61736973"), pmap(pb("name"), pb("hex named")), pb("Oasis"), pmap(pb("name"), pb("oasis")))
	raw := `{"222": ` + datum(pmap(pb("721"), pmap(pbx(policy68), inner)), pint("4")) + `}`
	r := ReadCIP68(json.RawMessage(raw), 222, unhex(t, policy68), oasis)
	if n, _ := r.Metadata.Get("name"); n.Text != "oasis" || r.Guess != "" {
		t.Fatalf("got %+v", r)
	}
	// Without the exact key, the hex-text key is used and marked.
	inner = pmap(pb("4f61736973"), pmap(pb("name"), pb("hex named")))
	raw = `{"222": ` + datum(pmap(pb("721"), pmap(pbx(policy68), inner)), pint("4")) + `}`
	r = ReadCIP68(json.RawMessage(raw), 222, unhex(t, policy68), oasis)
	if n, _ := r.Metadata.Get("name"); n.Text != "hex named" || r.Guess != "the asset name is written as hex text" {
		t.Fatalf("hex text: %+v", r)
	}
	// An exact entry under the policy beats a policy written as hex text.
	raw = `{"222": ` + datum(pmap(pb("721"), pmap(
		pb(policy68), pmap(pb("Oasis"), pmap(pb("name"), pb("hex policy"))),
		pbx(policy68), pmap(pb("Oasis"), pmap(pb("name"), pb("bytes policy"))),
	)), pint("4")) + `}`
	r = ReadCIP68(json.RawMessage(raw), 222, unhex(t, policy68), oasis)
	if n, _ := r.Metadata.Get("name"); n.Text != "bytes policy" || r.Guess != "" {
		t.Fatalf("policy forms: %+v", r)
	}
}

// The fields after the version are not metadata (CIP-68 §Constraints and
// conditions: "The third field allows for arbitrary plutus data"), but a
// reference kept there is still found, marked, and told apart from one under
// a metadata key that happens to be named "extra".
func TestCIP68ExtraFields(t *testing.T) {
	md := pmap(
		pb("name"), pb("$handle"),
		pb("image"), pb("ipfs://"+cidV0),
		pb("extra"), pmap(pb("standard_image"), pb("ipfs://"+cidV0)),
	)
	extra := pmap(
		pb("standard_image"), pb("ipfs://"+cidV1),
		pb("portal"), pbx(""),
		pb("validated_by"), pbx("ff00"),
		pb("bg_image"), plist(pb("ipfs://"), pb(cidV0+"/bg.png")),
		pb("inner"), `{"constructor": 2, "fields": [`+pint("1")+`, `+pb("ipfs://"+cidV1+"/pfp")+`]}`,
	)
	raw := `{"222": ` + datum(md, pint("1"), extra, pb("ipfs://"+cidV0)) + `}`
	name := append(LabelPrefix(222), "handle"...)
	r := ReadCIP68(json.RawMessage(raw), 222, unhex(t, policy68), name)
	if !r.Found || r.Problem != "" || r.Fields != 4 || len(r.Extra) != 2 {
		t.Fatalf("got %+v", r)
	}
	inMetadata, notes := Extract(r.Metadata, 222)
	if len(notes) != 0 || len(inMetadata) != 2 {
		t.Fatalf("metadata refs %+v notes %v", inMetadata, notes)
	}
	for _, ref := range inMetadata {
		if ref.Extra {
			t.Errorf("%s in the metadata is marked as the datum's extra", ref.Field)
		}
	}
	if inMetadata[1].Field != "extra.standard_image" || inMetadata[1].CID.String() != cidV0 {
		t.Errorf("metadata key named extra: %+v", inMetadata[1])
	}

	refs, notes := ExtractExtra(r.Extra)
	if len(notes) != 0 {
		t.Errorf("notes %v", notes)
	}
	got := map[string]string{}
	for _, ref := range refs {
		if !ref.Extra {
			t.Errorf("%s is not marked as the datum's extra", ref.Field)
		}
		got[ref.Field] = ref.CID.String() + "/" + ref.Path
	}
	want := map[string]string{
		"extra.standard_image":        cidV1 + "/",
		"extra.bg_image":              cidV0 + "/bg.png",
		"extra.inner.constructor2[1]": cidV1 + "/pfp",
		"datum[3]":                    cidV0 + "/",
	}
	if len(refs) != len(want) {
		t.Errorf("refs %+v", refs)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}

	// The required empty third field (#6.121([])) and a two-field datum give
	// nothing and say nothing.
	for _, fields := range [][]string{
		{md, pint("1"), `{"fields": [], "constructor": 0}`},
		{md, pint("1")},
	} {
		r := ReadCIP68(json.RawMessage(`{"222": `+datum(fields...)+`}`), 222, unhex(t, policy68), name)
		if refs, notes := ExtractExtra(r.Extra); len(refs) != 0 || len(notes) != 0 || r.Problem != "" {
			t.Errorf("%d fields: refs %+v notes %v problem %q", len(fields), refs, notes, r.Problem)
		}
	}
}

package tokenmeta

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestParseRefClasses(t *testing.T) {
	cases := []struct {
		in      string
		class   Class
		form    string
		cid     string
		path    string
		dropped bool
		host    string
	}{
		{"ipfs://" + cidV0, ClassIPFS, FormIPFS, cidV0, "", false, ""},
		{"IPFS://" + cidV0, ClassIPFS, FormIPFS + notLower, cidV0, "", false, ""},
		{"ipfs://ipfs/" + cidV0, ClassIPFS, FormIPFSIPFS, cidV0, "", false, ""},
		{"ipfs://IPFS/" + cidV0, ClassIPFS, FormIPFSIPFS + notLower, cidV0, "", false, ""},
		{"ipfs:" + cidV0, ClassIPFS, FormIPFSColon, cidV0, "", false, ""},
		{"Ipfs:" + cidV1 + "/a.png", ClassIPFS, FormIPFSColon + notLower, cidV1, "a.png", false, ""},
		{"ipfs:notacid", ClassIPFSUnreadable, "", "", "", false, ""},
		{"  ipfs://" + cidV1 + "/1.png  ", ClassIPFS, FormIPFS, cidV1, "1.png", false, ""},
		{"ipfs://" + cidV1 + "/dir/a%20b.png?x=1#f", ClassIPFS, FormIPFS, cidV1, "dir/a%20b.png", true, ""},
		{cidV0, ClassIPFS, FormBare, cidV0, "", false, ""},
		{cidV0 + "/12.png", ClassIPFS, FormBare, cidV0, "12.png", false, ""},
		{"https://ipfs.io/ipfs/" + cidV1 + "?filename=a.png", ClassIPFS, FormGateway, cidV1, "", true, "ipfs.io"},
		{"http://gw.example:8080/ipfs/" + cidV0 + "/x", ClassIPFS, FormGateway, cidV0, "x", false, "gw.example:8080"},
		{"HTTPS://ipfs.io/IPFS/" + cidV0, ClassIPFS, FormGateway + notLower, cidV0, "", false, "ipfs.io"},
		{"https://example.com/ipfs/notacid", ClassIPFSUnreadable, "", "", "", false, "example.com"},
		{"https://" + cidV1 + ".ipfs.dweb.link/", ClassIPFS, FormSubdomain, cidV1, "", false, cidV1 + ".ipfs.dweb.link"},
		{"https://" + cidV1 + ".ipfs.nftstorage.link/", ClassIPFS, FormSubdomain, cidV1, "", false, cidV1 + ".ipfs.nftstorage.link"},
		{"https://" + cidV1 + ".ipfs.w3s.link/1.png", ClassIPFS, FormSubdomain, cidV1, "1.png", false, cidV1 + ".ipfs.w3s.link"},
		{"https://" + cidV1 + ".IPFS.w3s.link:443/dir/2.png?x#y", ClassIPFS, FormSubdomain + notLower, cidV1, "dir/2.png", true, cidV1 + ".IPFS.w3s.link:443"},
		{"https://notacid.ipfs.w3s.link/1.png", ClassWeb, "", "", "", false, "notacid.ipfs.w3s.link"},
		{"https://" + cidV1 + ".ipns.dweb.link/", ClassWeb, "", "", "", false, cidV1 + ".ipns.dweb.link"},
		{"https://ipfs.example.com/x.png", ClassWeb, "", "", "", false, "ipfs.example.com"},
		{"https://cardano.org/favicon-32x32.png", ClassWeb, "", "", "", false, "cardano.org"},
		{"ipfs://test", ClassIPFSUnreadable, "", "", "", false, ""},
		{"ipfs:/" + cidV0, ClassIPFSUnreadable, "", "", "", false, ""},
		{"ar://abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG", ClassArweave, "", "", "", false, ""},
		{"data:image/svg+xml;base64,PHN2Zz4=", ClassData, "", "", "", false, ""},
		{"cardano.org/favicon-32x32.png", ClassOther, "", "", "", false, ""},
		{"", ClassOther, "", "", "", false, ""},
		{"Qm", ClassOther, "", "", "", false, ""},
	}
	for _, c := range cases {
		r := ParseRef(c.in)
		if r.Class != c.class || r.Form != c.form || r.Path != c.path || r.Dropped != c.dropped || r.Host != c.host || r.Value != c.in {
			t.Errorf("ParseRef(%q) = %+v", c.in, r)
			continue
		}
		if c.cid != "" && r.CID.String() != c.cid {
			t.Errorf("ParseRef(%q) CID %s", c.in, r.CID)
		}
	}
	if r := ParseRef("data:image/svg+xml;base64,PHN2Zz4="); r.DataType != "image/svg+xml" {
		t.Errorf("data type %q", r.DataType)
	}
	// A CIDv1 written in base58 comes back in its usual base32 form.
	if r := ParseRef("ipfs://zdj7WWeQ43G6JJvLWQWZpyHuAMq6uYWRjkBXFad11vE2LHhQ7"); r.Class != ClassIPFS || r.CID.Version() != 1 {
		t.Errorf("base58 CIDv1: %+v", r)
	}
}

// A CIP-25 version 1 entry with image and src written as lists, the second
// list splitting the CID itself, as seen on chain.
func TestExtractCIP25Lists(t *testing.T) {
	entry := `{
		"name": "PAMPGLABS #001",
		"image": ["ipfs://bafybeigdyrzt5sfp7udm7hu76uh7y26nf3", "efuylqabf3oclgtqy55fbzdi/PAMPGLABS_001.png"],
		"mediaType": "image/png",
		"files": [
			{"src": ["ipfs://", "` + cidV0 + `"], "name": "full", "mediaType": "video/mp4"},
			{"src": "https://example.com/a.png", "mediaType": "image/png"},
			{"src": 12},
			{"name": "no src"},
			"not a map"
		],
		"attributes": {"animation": "ipfs://ipfs/` + cidV0 + `", "words": ["one", "two"], "link": "https://example.com"},
		"thumbs": ["ipfs://` + cidV1 + `", "ipfs://` + cidV0 + `"]
	}`
	v, err := FromJSON(json.RawMessage(entry))
	if err != nil {
		t.Fatal(err)
	}
	refs, notes := Extract(v, 0)
	want := []struct {
		field string
		class Class
		list  bool
	}{
		{"image", ClassIPFS, true},
		{"files[0].src", ClassIPFS, true},
		{"files[1].src", ClassWeb, false},
		{"files[2].src", ClassNotText, false},
		{"attributes.animation", ClassIPFS, false},
		{"thumbs[0]", ClassIPFS, false},
		{"thumbs[1]", ClassIPFS, false},
	}
	if len(refs) != len(want) {
		t.Fatalf("got %d references: %+v", len(refs), refs)
	}
	for i, w := range want {
		if refs[i].Field != w.field || refs[i].Class != w.class || refs[i].List != w.list {
			t.Errorf("ref %d = %s %s list=%v, want %+v", i, refs[i].Field, refs[i].Class, refs[i].List, w)
		}
	}
	if refs[0].CID.String() != cidV1 || refs[0].Path != "PAMPGLABS_001.png" || refs[0].MediaType != "image/png" {
		t.Errorf("image %+v", refs[0])
	}
	if refs[1].Name != "full" || refs[1].MediaType != "video/mp4" {
		t.Errorf("files[0] %+v", refs[1])
	}
	if len(notes) != 2 {
		t.Errorf("notes %v", notes)
	}
}

func TestExtractNothing(t *testing.T) {
	v, _ := FromJSON(json.RawMessage(`{"name": "x", "files": "nope", "description": "ipfs is great"}`))
	refs, notes := Extract(v, 0)
	if len(refs) != 0 || len(notes) != 2 {
		t.Errorf("refs %+v notes %v", refs, notes)
	}
	if _, notes := Extract(Value{Kind: KindText, Text: "x"}, 0); len(notes) != 1 {
		t.Errorf("non-map metadata: %v", notes)
	}
	// logo is read as a named field only for label 333; elsewhere an IPFS
	// logo is still found under its path.
	v, _ = FromJSON(json.RawMessage(`{"image": "ipfs://` + cidV0 + `", "logo": "ipfs://` + cidV1 + `"}`))
	refs, _ = Extract(v, 222)
	if len(refs) != 2 || refs[1].Field != "logo" || refs[1].Class != ClassIPFS {
		t.Errorf("refs %+v", refs)
	}
	v, _ = FromJSON(json.RawMessage(`{"image": {"a": 1}, "mediaType": ["image/", "png"]}`))
	refs, _ = Extract(v, 0)
	if len(refs) != 1 || refs[0].Class != ClassNotText || refs[0].MediaType != "image/png" {
		t.Errorf("refs %+v", refs)
	}
}

func TestFromJSONKinds(t *testing.T) {
	v, err := FromJSON(json.RawMessage(`{"b": [1, 2.5, true, null, 123456789012345678901234567890], "a": "x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if v.Map[0].Key != "a" || v.Map[1].Key != "b" {
		t.Errorf("keys not sorted: %+v", v.Map)
	}
	l := v.Map[1].Value.List
	if l[0].Kind != KindInt || l[1].Kind != KindOther || l[2].Kind != KindOther || l[3].Kind != KindNull || l[4].Kind != KindInt {
		t.Errorf("kinds %+v", l)
	}
	if _, err := FromJSON(json.RawMessage(`{`)); err == nil {
		t.Error("bad JSON accepted")
	}
}

// A list of complete references is read as separate references, not joined
// into one string that names nothing.
func TestExtractSeparateList(t *testing.T) {
	v, _ := FromJSON(json.RawMessage(`{
		"image": ["ipfs://` + cidV0 + `", "ipfs://` + cidV1 + `"],
		"files": [{"src": ["https://example.com/a.png", "ar://abc"], "mediaType": "image/png"}],
		"thumb": ["ipfs://` + cidV0 + `", "not a link"]
	}`))
	refs, notes := Extract(v, 0)
	if len(notes) != 0 {
		t.Errorf("notes %v", notes)
	}
	want := []struct {
		field string
		class Class
		item  int
		cid   string
	}{
		{"image", ClassIPFS, 0, cidV0},
		{"image", ClassIPFS, 1, cidV1},
		{"files[0].src", ClassWeb, 0, ""},
		{"files[0].src", ClassArweave, 1, ""},
		{"thumb[0]", ClassIPFS, 0, cidV0},
	}
	if len(refs) != len(want) {
		t.Fatalf("got %d references: %+v", len(refs), refs)
	}
	for i, w := range want {
		r := refs[i]
		if r.Field != w.field || r.Class != w.class || r.Item != w.item || (w.cid != "" && r.CID.String() != w.cid) {
			t.Errorf("ref %d = %+v, want %+v", i, r, w)
		}
		if i < 4 && (!r.Separate || !r.List) {
			t.Errorf("ref %d not marked as a separate list item: %+v", i, r)
		}
	}
	if refs[2].MediaType != "image/png" {
		t.Errorf("media type lost: %+v", refs[2])
	}
}

// An image that is a map is recorded as not text, and the references inside
// it are still found.
func TestExtractNotTextIsWalked(t *testing.T) {
	v, _ := FromJSON(json.RawMessage(`{"image": {"src": "ipfs://` + cidV0 + `", "alt": ["ipfs://", "` + cidV1 + `"]}}`))
	refs, _ := Extract(v, 0)
	if len(refs) != 3 || refs[0].Field != "image" || refs[0].Class != ClassNotText {
		t.Fatalf("refs %+v", refs)
	}
	if refs[1].Field != "image.alt" || refs[1].CID.String() != cidV1 || refs[2].Field != "image.src" || refs[2].CID.String() != cidV0 {
		t.Errorf("inside the map: %+v", refs[1:])
	}
}

// A CIP-68 URI split inside a multi-byte character is joined as bytes
// before it is decoded (CIP-68 §222 NFT Standard, Metadata: uri =
// bounded_bytes / [ * bounded_bytes ] ; UTF-8).
func TestPlutusListSplitInsideCharacter(t *testing.T) {
	uri := []byte("ipfs://" + cidV1 + "/caf\u00e9.png")
	cut := len(uri) - len(".png") - 1 // between the two bytes of the e with acute
	md := FromPlutus(json.RawMessage(pmap(pb("image"), plist(pbx(hex.EncodeToString(uri[:cut])), pbx(hex.EncodeToString(uri[cut:]))))))
	img, _ := md.Get("image")
	if img.List[0].Kind != KindBytes || img.List[1].Kind != KindBytes {
		t.Fatalf("the parts should not be text on their own: %+v", img.List)
	}
	s, list, ok := img.Joined()
	if !ok || !list || s != string(uri) {
		t.Fatalf("joined %q %v %v", s, list, ok)
	}
	refs, _ := Extract(md, 222)
	if len(refs) != 1 || refs[0].CID.String() != cidV1 || refs[0].Path != "caf\u00e9.png" {
		t.Errorf("refs %+v", refs)
	}
	// Parts that stay invalid UTF-8 once joined are not text.
	bad := FromPlutus(json.RawMessage(plist(pbx("ff"), pbx("fe"))))
	if _, _, ok := bad.Joined(); ok {
		t.Error("invalid UTF-8 joined as text")
	}
}

// References inside a Plutus constructor are found, with the constructor
// index in the path; a key repeated in one map is read every time.
func TestPlutusConstructorAndDuplicates(t *testing.T) {
	md := FromPlutus(json.RawMessage(pmap(
		pb("image"), pb("ipfs://"+cidV0),
		pb("animation"), `{"constructor": 1, "fields": [`+pint("7")+`, `+pb("ipfs://"+cidV1)+`]}`,
		pb("image"), pb("ipfs://"+cidV1+"/2.png"),
		pb("extra"), pmap(pb("a"), pb("ipfs://"+cidV0), pb("a"), pb("ipfs://"+cidV1)),
	)))
	refs, notes := Extract(md, 222)
	fields := map[string]string{}
	for _, r := range refs {
		fields[r.Field] = r.CID.String() + "/" + r.Path
	}
	want := map[string]string{
		"image":                     cidV0 + "/",
		"image#2":                   cidV1 + "/2.png",
		"animation.constructor1[1]": cidV1 + "/",
		"extra.a":                   cidV0 + "/",
		"extra.a#2":                 cidV1 + "/",
	}
	if len(refs) != len(want) {
		t.Errorf("refs %+v", refs)
	}
	for k, v := range want {
		if fields[k] != v {
			t.Errorf("%s = %q, want %q", k, fields[k], v)
		}
	}
	if len(notes) != 1 || notes[0] != "the key image appears 2 times" {
		t.Errorf("notes %v", notes)
	}
}

// Metadata nested past the limit is recorded, not walked without end.
func TestExtractTooDeep(t *testing.T) {
	deep := strings.Repeat(`{"a":`, 200) + `"ipfs://` + cidV0 + `"` + strings.Repeat(`}`, 200)
	v, err := FromJSON(json.RawMessage(`{"image": "ipfs://` + cidV1 + `", "deep": ` + deep + `}`))
	if err != nil {
		t.Fatal(err)
	}
	refs, notes := Extract(v, 0)
	if len(refs) != 1 || len(notes) != 1 || !strings.HasSuffix(notes[0], "is nested too deeply to read") {
		t.Errorf("refs %+v notes %v", refs, notes)
	}
	pd := strings.Repeat(`{"list": [`, 200) + pb("x") + strings.Repeat(`]}`, 200)
	md := FromPlutus(json.RawMessage(pmap(pb("deep"), pd)))
	if _, notes := Extract(md, 222); len(notes) != 2 {
		t.Errorf("plutus notes %v", notes)
	}
}

// The scheme written twice still names a CID, and is its own form.
func TestParseRefSchemeTwice(t *testing.T) {
	r := ParseRef("ipfs://ipfs://" + cidV0 + "/a.png")
	if r.Class != ClassIPFS || r.Form != FormIPFSTwice || r.CID.String() != cidV0 || r.Path != "a.png" {
		t.Errorf("got %+v", r)
	}
	if r := ParseRef("IPFS://ipfs://" + cidV0); r.Class != ClassIPFS || r.Form != FormIPFSTwice+notLower {
		t.Errorf("upper case: %+v", r)
	}
	if r := ParseRef("ipfs://ipfs://nothing"); r.Class != ClassIPFSUnreadable {
		t.Errorf("no CID: %+v", r)
	}
}

// The shared-asset form of label 721 is found only for its own policy, and
// an asset not named under tokens is a guess.
func TestShared721(t *testing.T) {
	policy := unhex(t, policy68)
	meta := func(id, asset string) json.RawMessage {
		return json.RawMessage(`{"721": {"policyId": "` + id + `", "asset": ` + asset + `, "tokens": {"One": "Number One", "Two": {"n": 2}}}, "674": {"msg": "x"}}`)
	}
	asset := `{"ipfs": "` + cidV0 + `", "mimeType": "image/png", "url": "https://ipfs.io/ipfs",
		"gallery": [{"ipfs": "ipfs://` + cidV1 + `", "mimeType": "video/mp4"}, "odd", {"media": "none"}],
		"attributes": {"image": "ipfs://` + cidV0 + `", "hat": "bull"}}`
	r := ReadShared721(meta(strings.ToUpper(policy68), asset), policy, []byte("One"))
	if !r.Found || !r.Listed || r.Guess != "" || r.Name != "Number One" || r.FormatVersion != "" {
		t.Fatalf("listed: %+v", r)
	}
	refs, notes := ExtractShared(r.Asset)
	if len(notes) != 0 || len(refs) != 3 {
		t.Fatalf("refs %+v notes %v", refs, notes)
	}
	if refs[0].Field != "asset.ipfs" || refs[0].Form != FormBare || refs[0].CID.String() != cidV0 || refs[0].MediaType != "image/png" {
		t.Errorf("asset.ipfs %+v", refs[0])
	}
	if refs[1].Field != "asset.gallery[0].ipfs" || refs[1].CID.String() != cidV1 || refs[1].MediaType != "video/mp4" {
		t.Errorf("gallery %+v", refs[1])
	}
	if refs[2].Field != "asset.attributes.image" || refs[2].MediaType != "" {
		t.Errorf("walked %+v", refs[2])
	}
	if r := ReadShared721(meta(policy68, asset), policy, []byte("Two")); !r.Listed || r.Name != "" {
		t.Errorf("a token whose entry is not text: %+v", r)
	}
	if r := ReadShared721(meta(policy68, asset), policy, []byte("one")); !r.Found || r.Listed || r.Guess == "" {
		t.Errorf("not listed: %+v", r)
	}
	for name, m := range map[string]json.RawMessage{
		"another policy":  meta(strings.Repeat("ab", 28), asset),
		"asset not a map": meta(policy68, `"x"`),
		"no tokens":       json.RawMessage(`{"721": {"policyId": "` + policy68 + `", "asset": ` + asset + `}}`),
		"CIP-25":          json.RawMessage(`{"721": {"` + policy68 + `": {"One": {"name": "One", "image": "ipfs://` + cidV0 + `"}}}}`),
		"no 721":          json.RawMessage(`{"674": {"msg": "x"}}`),
	} {
		if r := ReadShared721(m, policy, []byte("One")); r.Found {
			t.Errorf("%s: found %+v", name, r)
		}
	}
	if refs, notes := ExtractShared(FromPlutus(json.RawMessage(pmap(pb("name"), pb("x"))))); len(refs) != 0 || len(notes) != 1 {
		t.Errorf("no ipfs field: refs %+v notes %v", refs, notes)
	}
}

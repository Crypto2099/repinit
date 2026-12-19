package wallet

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/bech32"
	"github.com/crypto2099/repinit/internal/tokenmeta"
)

// Addresses from CIP-19 §Test Vectors: base addresses with a key and a
// script stake part, a pointer address, an enterprise address, and the two
// stake addresses.
const (
	base1  = "addr1qx2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer3n0d3vllmyqwsx5wktcd8cc3sq835lu7drv2xwl2wywfgse35a3x"
	base2  = "addr1yx2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzerkr0vd4msrxnuwnccdxlhdjar77j6lg0wypcc9uar5d2shs2z78ve"
	ptr4   = "addr1gx2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer5pnz75xxcrzqf96k"
	ptr5   = "addr128phkx6acpnf78fuvxn0mkew3l0fd058hzquvz7w36x4gtupnz75xxcrtw79hu"
	enter  = "addr1vx2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzers66hrl8"
	stake1 = "stake1uyehkck0lajq8gr28t9uxnuvgcqrc6070x3k9r8048z8y5gh6ffgw"
	stake2 = "stake178phkx6acpnf78fuvxn0mkew3l0fd058hzquvz7w36x4gtcccycj5"
)

func encode(t *testing.T, hrp string, header byte, payload int, tail ...byte) string {
	t.Helper()
	b := append([]byte{header}, make([]byte, payload)...)
	s, err := bech32.Encode(hrp, append(b, tail...))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestParseAddress(t *testing.T) {
	a, err := parseAddress(" " + strings.ToUpper(stake1) + " ")
	if err != nil || !a.stake || a.text != stake1 {
		t.Errorf("stake address: %+v %v", a, err)
	}
	// A base address names its wallet's stake address: a key (type 0) or a
	// script (type 2) stake part.
	if a, err := parseAddress(base1); err != nil || a.stake || a.stakeOf != stake1 {
		t.Errorf("base address: %+v %v", a, err)
	}
	if a, err := parseAddress(base2); err != nil || a.stakeOf != stake2 {
		t.Errorf("base address with a script stake part: %+v %v", a, err)
	}
	for _, ok := range []string{enter, ptr4, ptr5, stake2} {
		if a, err := parseAddress(ok); err != nil || a.stakeOf != "" {
			t.Errorf("%s: %+v %v", ok, a, err)
		}
	}
	cases := []struct {
		in   string
		want error
	}{
		{"addr_test1vz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzerspjrlsz", errTestnet},
		{"stake_test1uqehkck0lajq8gr28t9uxnuvgcqrc6070x3k9r8048z8y5gssrtvn", errTestnet},
		{stake1[:len(stake1)-1] + "x", errChecksum},
		{"DdzFFzCqrhsw3prhfMFDNFowbzUku3QmrMwarfjUbWXRisodn97R436SHc1rimp4MhPNmbdYb1aTdqtGSJixMVMi5MkArDQJ6Sc1n3Ez", errNotAddress},
		{"asset1rjklcrnsdzqp65wjgrg55sy9723kw09mlgvlc3", errNotAddress},
		{"\x1b[31mstake1", errNotAddress},
		// Built with a valid checksum but a header or length CIP-19 does
		// not allow.
		{encode(t, "addr", 0x00, 56), errTestnet},
		{encode(t, "addr", 0x02, 56), errNetwork},
		{encode(t, "addr", 0x01, 55), errLength},
		{encode(t, "addr", 0x01, 57), errLength},
		{encode(t, "addr", 0x61, 56), errLength},
		{encode(t, "addr", 0x71, 27), errLength},
		{encode(t, "addr", 0x41, 28, 0x81, 0x01, 0x01), errLength},
		{encode(t, "addr", 0x41, 28, 0x01, 0x01, 0x81), errLength},
		{encode(t, "addr", 0x41, 28, 0x01, 0x01, 0x01, 0x01), errLength},
		{encode(t, "stake", 0xe1, 29), errLength},
		{encode(t, "stake", 0x01, 56), errKind},
		{encode(t, "addr", 0xe1, 28), errKind},
		{encode(t, "addr", 0x81, 28), errKind},
	}
	for _, c := range cases {
		if _, err := parseAddress(c.in); err != c.want {
			t.Errorf("%q: %v, want %v", c.in, err, c.want)
		}
	}
	if _, err := parseAddress(encode(t, "addr", 0x41, 28, 0x81, 0x01, 0x01, 0x01)); err != nil {
		t.Errorf("a pointer with a two-byte number: %v", err)
	}
}

func TestOrdinal(t *testing.T) {
	for n, want := range map[int]string{1: "1st", 2: "2nd", 3: "3rd", 4: "4th", 11: "11th", 12: "12th", 13: "13th", 21: "21st", 22: "22nd", 101: "101st", 111: "111th"} {
		if got := ordinal(n); got != want {
			t.Errorf("ordinal(%d) = %q", n, got)
		}
	}
}

// Nothing typed that is not a checked address reaches the output or a file.
func TestSecretsNeverEchoed(t *testing.T) {
	phrase := "abandon ability able about above absent absorb abstract absurd abuse access accident"
	cases := []struct {
		input, want string
	}{
		{phrase, "This looks like a recovery phrase."},
		{strings.ToUpper(phrase[:1]) + phrase[1:] + " zoo zone zero", "This looks like a recovery phrase."},
		{strings.ReplaceAll(phrase, " ", ", "), "This looks like a recovery phrase."},
		{stake1 + "\n" + phrase, "This looks like a recovery phrase."},
		{"xprv1qqxyzw4k8ajqd2wl9h7ugsjqv8e4mhfx3n2p9rcddf2dzkcg5y3dq", "This looks like a private key."},
		{"xprvA1RbmM7Qz2Kb5aTqpv8Fq6rSo9W4gBxkZ5e3mZpRhHvJ2u", "This looks like a private key."},
		{"addr_xsk1fzmxc6j9tl0f3dq5dymzp7qzyqe9uq0p0d3m6j6dsx6kq7lh3pxy", "This looks like a private key."},
		{"ed25519_sk1qqvc2xgjjh3w9s0fdd0zw2kk5dz6myvyc0cpvc6hfa4n9znwzdps", "This looks like a private key."},
		{"ed25519e_sk1qqvc2xgjjh3w9s0fdd0zw2kk5dz6myvyc0cpvc6hfa4n9znwzd", "This looks like a private key."},
		{"root_xsk1hqzfzrgskgnpwskxxrv5khs7ess82ecy8za9l5ef7e0afd7849p3zryje8chk39nxtva0sww5me3pzkej4rvd5cae3q3v8eu7556n6pdrp4fdu8nsglynpmcppxxvfdyzdz5gfq3fefjepxhvqspmuyvmvqg8983", "This looks like a private key."},
		{"acct_xsk1azc6gn5zkdprp4gkapmhdckykphjl62rm9224699ut5z6xcaa9p4hv5hmjfgcrzk72tnsqh6dw0njekdjpsv8nv5h5hk6lpd4ag62zenwhzqs205kfurd7kgs8fm5gx4l4j8htutwj060kyp5y5kgw55qc8lsltd", "This looks like a private key."},
		{stake1 + " stake_sk1qqvc2xgjjh3w9s0fdd0zw2kk5dz6myvyc0cpvc6hfa4n9znw", "This looks like a private key."},
		{"addr_xsk", "This looks like a private key."},
		{"5820" + strings.Repeat("9b", 32), "This looks like a private key."},
		{"xpub6CUGRUonZSQ4TWtTMmzXdrXDtypWKiKrhko4egpiMZbpiaQL2jkwSB1icqYh2cfDfVxdx4df189oLKnC5fSwqPfgyP3hooxujYzAu3fDVmz", "The 1st entry looks like a public key."},
		{stake1 + " addr_vk1w0l2sr2zgfm26ztc6nl9xy8ghsk5sh6ldwemlpmp9xylzy4dtf7st80zhd", "The 2nd entry looks like a public key."},
		{stake1 + " " + base1[:len(base1)-1] + "y", "The 2nd entry is not a valid address"},
		{stake1 + " " + stake2 + " notanaddress", "The 3rd entry is not an address this scan understands"},
		{"addr_test1vz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzerspjrlsz", "The 1st entry is a test network address"},
	}
	for _, c := range cases {
		for _, viaArgs := range []bool{false, true} {
			dir := t.TempDir()
			files := []string{filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl"), filepath.Join(dir, "c.txt")}
			args := []string{"-out", files[0], "-raw", files[1], "-summary", files[2]}
			stdin := c.input + "\n"
			if viaArgs {
				args = append(args, strings.Fields(strings.ReplaceAll(c.input, ",", " "))...)
				stdin = ""
			}
			var out bytes.Buffer
			t.Setenv("REPINIT_KOIOS_URL", "http://127.0.0.1:1")
			code := realMain(args, strings.NewReader(stdin), &out, &out)
			got := out.String()
			if code != 2 || !strings.Contains(got, c.want) || !strings.Contains(got, "Nothing was sent") {
				t.Errorf("%.20q: exit %d, output %q", c.input, code, got)
			}
			for _, w := range strings.FieldsFunc(c.input, func(r rune) bool { return r == ' ' || r == ',' || r == '\n' }) {
				if strings.HasPrefix(w, "stake1") || w == stake2 {
					continue // checked addresses before the bad entry
				}
				if leaked(got, w) {
					t.Errorf("%.20q: output shows part of %.12q: %q", c.input, w, got)
				}
			}
			for _, f := range files {
				if _, err := os.Stat(f); err == nil {
					t.Errorf("%.20q: %s was written", c.input, filepath.Base(f))
				}
			}
		}
	}
}

// leaked reports whether out shows word w: the whole word for a short one,
// any eight characters in a row for a long one.
func leaked(out, w string) bool {
	low, lw := strings.ToLower(out), strings.ToLower(w)
	if len(lw) < 9 {
		return regexp.MustCompile(`\b` + regexp.QuoteMeta(lw) + `\b`).MatchString(low)
	}
	for i := 0; i+8 <= len(lw); i++ {
		if strings.Contains(low, lw[i:i+8]) {
			return true
		}
	}
	return false
}

const (
	cidV0 = "QmbQDvKJeo2NgGcGdnUiUFibTzuKNK5Uij7jzmK8ZccmWp"
	cidV1 = "bafybeigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi"
)

var (
	polA = strings.Repeat("a1", 28)
	polB = strings.Repeat("b2", 28)
	polC = strings.Repeat("c3", 28)
)

func hx(s string) string { return hex.EncodeToString([]byte(s)) }

func pb(s string) string { return `{"bytes":"` + hx(s) + `"}` }

// fakeKoios serves one wallet's assets.
type fakeKoios struct {
	mu       sync.Mutex
	paths    []string
	queries  []string
	bodies   []string
	auth     []string
	holdings []map[string]string
	atAddr   []map[string]string
	infos    []map[string]any
	// history holds each asset's mint history, by asset name in hex.
	history map[string]string
	// deep is an asset name (hex) whose asset_info row the fake nests
	// deeper than Go's JSON decoder accepts.
	deep string
}

func (f *fakeKoios) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.paths = append(f.paths, r.URL.Path)
	f.queries = append(f.queries, r.URL.RawQuery)
	f.bodies = append(f.bodies, string(body))
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.mu.Unlock()
	switch r.URL.Path {
	case "/account_assets", "/address_assets":
		if r.URL.Query().Get("offset") != "0" {
			fmt.Fprint(w, "[]")
			return
		}
		if r.URL.Path == "/address_assets" {
			json.NewEncoder(w).Encode(f.atAddr)
			return
		}
		json.NewEncoder(w).Encode(f.holdings)
	case "/asset_info":
		var req struct {
			List [][]string `json:"_asset_list"`
		}
		json.Unmarshal(body, &req)
		var out []map[string]any
		deep := false
		for _, a := range req.List {
			for _, in := range f.infos {
				if in["policy_id"] == a[0] && in["asset_name"] == a[1] {
					out = append(out, in)
				}
			}
			deep = deep || a[1] == f.deep
		}
		b, _ := json.Marshal(out)
		if deep {
			// One row nested 10,001 levels: the whole answer is refused by
			// the decoder.
			n := strings.Repeat("[", 10001) + strings.Repeat("]", 10001)
			b = append(append([]byte(`[{"x":`), n...), []byte(`}]`)...)
		}
		w.Write(b)
	case "/asset_history":
		h, ok := f.history[r.URL.Query().Get("_asset_name")]
		if !ok {
			h = `[]`
		}
		fmt.Fprint(w, h)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func holding(policy, nameHex string) map[string]string {
	p, _ := hex.DecodeString(policy)
	n, _ := hex.DecodeString(nameHex)
	return map[string]string{"stake_address": stake1, "policy_id": policy, "asset_name": nameHex, "fingerprint": tokenmeta.Fingerprint(p, n), "quantity": "1"}
}

// v1Of is the CIDv1 form of a CIDv0: the same codec and multihash.
func v1Of(t *testing.T, v0 string) string {
	c, err := cid.Decode(v0)
	if err != nil {
		t.Fatal(err)
	}
	return cid.NewCidV1(c.Type(), c.Hash()).String()
}

func newWallet(t *testing.T) *fakeKoios {
	f := &fakeKoios{}
	n222 := hex.EncodeToString(append(tokenmeta.LabelPrefix(222), "N1"...))
	n333 := hex.EncodeToString(append(tokenmeta.LabelPrefix(333), "FT"...))
	hexy := "ff01"
	f.holdings = []map[string]string{
		holding(polA, hx("Bud1")),
		holding(polA, hx("Again")),
		holding(polB, hx("Two")),
		holding(polC, n222),
		holding(polC, n333),
		holding(polC, hx("Gone")),
		holding(polB, hx("Odd")),
		holding(polB, hx("Sub")),
		holding(polB, hexy),
		holding(polA, hx("Old")),
		holding(polC, hx("Deep")),
	}
	// The same asset held at another address is counted once.
	dup := holding(polA, hx("Bud1"))
	delete(dup, "stake_address")
	dup["address"] = enter
	dup["quantity"] = "2"
	f.atAddr = []map[string]string{dup}
	f.holdings[6]["fingerprint"] = "asset1wrong"

	datum222 := `{"constructor": 0, "fields": [{"map": [{"k": ` + pb("721") + `, "v": {"map": [{"k": {"bytes": "` + polC + `"}, "v": {"map": [{"k": ` + pb("N1") + `, "v": {"map": [{"k": ` + pb("name") + `, "v": ` + pb("Nested One") + `}, {"k": ` + pb("image") + `, "v": {"list": [` + pb("ipfs://") + `, ` + pb(cidV1) + `]}}]}}]}}]}}]}, {"int": 4}]}`
	datum333 := `{"constructor": 0, "fields": [{"map": [{"k": ` + pb("name") + `, "v": ` + pb("Fun") + `}, {"k": ` + pb("logo") + `, "v": ` + pb("ipfs://"+cidV0) + `}]}, {"int": 1}, {"map": [{"k": ` + pb("standard_image") + `, "v": ` + pb("ipfs://"+cidV1) + `}, {"k": ` + pb("portal") + `, "v": {"bytes": ""}}]}]}`
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	info := func(h map[string]string, mints int, meta string, more ...any) map[string]any {
		m := map[string]any{"policy_id": h["policy_id"], "asset_name": h["asset_name"], "fingerprint": h["fingerprint"], "mint_cnt": mints, "minting_tx_hash": "tx-" + h["asset_name"], "minting_tx_metadata": nil}
		if meta != "" {
			m["minting_tx_metadata"] = raw(meta)
		}
		for i := 0; i+1 < len(more); i += 2 {
			m[more[i].(string)] = more[i+1]
		}
		return m
	}
	hs := f.holdings
	f.infos = []map[string]any{
		info(hs[0], 1, `{"721": {"`+polA+`": {"Bud1": {"name": "Bud \u001b[31mOne", "image": "ipfs://`+cidV0+`", "files": [{"src": "https://ipfs.io/ipfs/`+cidV1+`", "mediaType": "video/mp4", "name": "clip"}, {"src": "data:image/png;base64,AAAA", "mediaType": "image/png"}]}}}}`),
		info(hs[1], 2, `{"674": {"msg": "later"}}`),
		info(hs[2], 1, `{"721": {"version": 2, "0x`+polB+`": {"0x`+hx("Two")+`": {"name": "Two", "image": "ar://abc", "extra": {"deep": ["ipfs://", "`+cidV0+`"]}}}}}`),
		info(hs[3], 1, `{"721": {"nonce": "x"}}`, "cip68_metadata", raw(`{"222": `+datum222+`}`)),
		info(hs[4], 1, "", "cip68_metadata", raw(`{"333": `+datum333+`}`)),
		info(hs[6], 1, "", "fingerprint", "asset1wrong", "registry_name", "Odd Coin"),
		info(hs[7], 1, `{"721": {"`+polB+`": {"Sub": {"name": "Sub\u202eXYZ\u200b", "image": "https://`+v1Of(t, cidV0)+`.ipfs.nftstorage.link/", "files": [{"src": ["ipfs://`+cidV1+`", "ipfs://`+cidV0+`"], "mediaType": "image/png"}]}}}}`),
		info(hs[8], 1, `{"721": {"version": 2, "0x`+polB+`": {"`+hexy+`": {"name": "Hexy", "image": "ipfs://`+cidV0+`"}}}}`),
		info(hs[9], 3, `{"674": {"msg": "later"}}`),
		info(hs[10], 1, `{}`),
	}
	f.history = map[string]string{
		hx("Again"): fmt.Sprintf(`[{"minting_txs": [
			{"tx_hash": "t3", "quantity": "1", "metadata": [{"key": "674", "json": {"msg": "later"}}]},
			{"tx_hash": "t2", "quantity": "-1", "metadata": [{"key": "721", "json": {"%[1]s": {"Again": {"name": "burned", "image": "ipfs://%[2]s"}}}}]},
			{"tx_hash": "t1", "quantity": "1", "metadata": [{"key": "721", "json": {"%[1]s": {"Again": {"name": "first", "image": "ipfs://%[3]s/1.png"}}}}]}
		]}]`, polA, cidV1, cidV0),
		// The latest mint with label 721 names another asset only; an
		// earlier one names this one.
		hx("Old"): fmt.Sprintf(`[{"minting_txs": [
			{"tx_hash": "o3", "block_time": 30, "quantity": "1", "metadata": [{"key": "674", "json": {"msg": "later"}}]},
			{"tx_hash": "o1", "block_time": 10, "quantity": "1", "metadata": [{"key": "721", "json": {"%[1]s": {"Old": {"name": "old", "image": "ipfs://%[2]s"}}}}]},
			{"tx_hash": "o2", "block_time": 20, "quantity": "1", "metadata": [{"key": "721", "json": {"%[1]s": {"Other": {"name": "other"}}}}]}
		]}]`, polA, cidV1),
	}
	return f
}

func runWallet(t *testing.T, f *fakeKoios, stdin string, args ...string) (string, int) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv("REPINIT_KOIOS_URL", srv.URL)
	t.Setenv("REPINIT_KOIOS_TOKEN", "")
	var out, errOut bytes.Buffer
	code := realMain(args, strings.NewReader(stdin), &out, &errOut)
	return out.String() + errOut.String(), code
}

func TestWalletScan(t *testing.T) {
	dir := t.TempDir()
	f := newWallet(t)
	f.deep = hx("Deep")
	jsonl, raw, sum := filepath.Join(dir, "scan.jsonl"), filepath.Join(dir, "raw.jsonl"), filepath.Join(dir, "summary.txt")
	out, code := runWallet(t, f, stake1+"\n"+enter+", "+stake1+"\n", "-out", jsonl, "-raw", raw, "-summary", sum)
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	for _, r := range []rune{0x1b, 0x202e, 0x200b} {
		if strings.ContainsRune(out, r) {
			t.Errorf("U+%04X from metadata reached the output", r)
		}
	}
	for _, want := range []string{
		"never needs a recovery phrase or any key",
		"sent to Koios (127.0.0.1",
		"Found 11 assets.",
		"Assets: 11",
		"plain tokens: 9",
		"CIP-68 NFT (label 222): 1",
		"CIP-68 fungible token (label 333): 1",
		"CIP-68 reference datum: 2",
		"CIP-25, in the mint transaction Koios picked: 4",
		"CIP-25, from the latest mint with label 721 in the asset's history: 1",
		"CIP-25, from an earlier mint, not the latest (CIP-25 would give none): 1",
		"token registry only (nothing on chain): 1",
		"Koios has no information about this asset: 1",
		"Koios's answer for this asset could not be read: 1",
		"policy key bytes, name key bytes, version 2",
		"nested 721 map (policy ID as bytes, asset name without label), 2 fields, version 4",
		"Metadata found only through a form no standard defines (a guess): 1",
		"CIP-25: the asset name as hex text: 1",
		"found by a guess: CIP-25: the asset name as hex text",
		"Mint histories read: 2, metadata found in 2",
		"gateway link, /ipfs/ path: 1",
		"gateway link, CID in the host name: 1",
		"inline data: 1",
		"Arweave: 1",
		"elsewhere in the metadata: 1",
		"in the datum's extra field: 1",
		"extra.standard_image",
		"[in the datum's extra field, not the metadata]",
		"image (CIP-68): 1",
		"files src, a list of separate links (CIP-25): 2",
		"[one of a list of separate links]",
		"files[0].src (item 2)",
		"Distinct IPFS CIDs: 2 (CIDv0 0, CIDv1 1, written in both forms 1)",
		"IPFS references into a folder (a path after the CID): 1",
		"Assets with at least one IPFS file: 8 of 11",
		"Fingerprint differences: 1",
		"computed asset1",
		`"SubXYZ"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q", want)
		}
	}
	// The addresses went in request bodies to the two listing endpoints
	// only; no query string carried one.
	var sawStake, sawEnter bool
	for i, p := range f.paths {
		if strings.Contains(f.queries[i], "stake1") || strings.Contains(f.queries[i], "addr1") {
			t.Errorf("an address was in the query of %s", p)
		}
		switch p {
		case "/account_assets":
			sawStake = strings.Count(f.bodies[i], stake1) == 1
		case "/address_assets":
			sawEnter = strings.Contains(f.bodies[i], enter)
		default:
			if strings.Contains(f.bodies[i], "stake1") || strings.Contains(f.bodies[i], "addr1") {
				t.Errorf("an address was sent to %s", p)
			}
		}
	}
	if !sawStake || !sawEnter {
		t.Errorf("requests %v", f.paths)
	}

	b, err := os.ReadFile(jsonl)
	if err != nil {
		t.Fatal(err)
	}
	// The JSON keeps the metadata's text as written, with the characters
	// that could reorder a line escaped.
	for _, r := range []rune{0x202e, 0x200b} {
		if bytes.ContainsRune(b, r) {
			t.Errorf("U+%04X written raw to the JSON output", r)
		}
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 11 {
		t.Fatalf("%d JSONL records", len(lines))
	}
	byName := map[string]map[string]any{}
	for _, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		byName[m["asset_name"].(string)] = m
	}
	bud := byName[hx("Bud1")]
	if bud["quantity"] != "3" || bud["name"] != "Bud \u001b[31mOne" || bud["outcome"] != "ipfs" {
		t.Errorf("Bud1 record %v", bud)
	}
	refs := bud["references"].([]any)
	if len(refs) != 3 || refs[1].(map[string]any)["form"] != tokenmeta.FormGateway || refs[1].(map[string]any)["file_name"] != "clip" {
		t.Errorf("Bud1 references %v", refs)
	}
	if r := byName[hx("Sub")]; r["name"] != "Sub\u202eXYZ\u200b" || len(r["references"].([]any)) != 3 {
		t.Errorf("Sub record %v", r)
	} else if item := r["references"].([]any)[2].(map[string]any); item["list_item"] != float64(1) || item["cid"] != cidV0 {
		t.Errorf("Sub second list item %v", item)
	}
	if r := byName["ff01"]; r["metadata_guess"] != "CIP-25: the asset name as hex text" {
		t.Errorf("guess record %v", r)
	}
	again := byName[hx("Again")]
	if again["metadata_source"] != "cip25-mint-history" || again["minting_tx"] != "t1" {
		t.Errorf("Again record %v", again)
	}
	if old := byName[hx("Old")]; old["metadata_source"] != "cip25-earlier-mint" || old["minting_tx"] != "o1" || !strings.Contains(fmt.Sprint(old["notes"]), "(o2) has no entry") {
		t.Errorf("Old record %v", old)
	}
	if r := byName[hex.EncodeToString(append(tokenmeta.LabelPrefix(333), "FT"...))]; r["label"] != float64(333) || r["references"].([]any)[0].(map[string]any)["field"] != "logo" {
		t.Errorf("333 record %v", r)
	} else if x := r["references"].([]any)[1].(map[string]any); x["field"] != "extra.standard_image" || x["datum_extra"] != true || x["cid"] != cidV1 {
		t.Errorf("333 reference in the datum's extra field %v", x)
	}
	// A metadata key named "extra" is not the datum's extra field.
	if x := byName[hx("Two")]["references"].([]any)[1].(map[string]any); x["field"] != "extra.deep" || x["datum_extra"] != nil {
		t.Errorf("Two reference under a metadata key named extra %v", x)
	}
	if r := byName[hx("Gone")]; r["metadata_source"] != "koios-has-no-information" || r["outcome"] != "no-metadata" {
		t.Errorf("Gone record %v", r)
	}
	if r := byName[hx("Deep")]; r["metadata_source"] != "koios-answer-unreadable" || !strings.Contains(fmt.Sprint(r["notes"]), "could not be read") {
		t.Errorf("Deep record %v", r)
	}
	if r := byName[hx("Odd")]; r["fingerprint_matches"] != false || r["metadata_source"] != "token-registry-only" {
		t.Errorf("Odd record %v", r)
	}

	kinds := map[string]bool{}
	for _, l := range readLines(t, raw) {
		var m struct {
			Kind string          `json:"kind"`
			JSON json.RawMessage `json:"json"`
		}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("raw line %q: %v", l, err)
		}
		if kinds[m.Kind] {
			t.Errorf("kind %q written twice", m.Kind)
		}
		kinds[m.Kind] = true
	}
	for _, k := range []string{
		"cip25 policy key text, name key text, version absent",
		"cip25 policy key bytes, name key bytes, version 2",
		"cip68 label 222, nested 721 map, 2 fields, version 4",
		"cip68 label 333, direct map, 3 fields, version 1",
		"image written as a list (cip68)",
		"files src written as a list (cip25)",
		"label 333 logo (ipfs)",
		"cip68 datum with a reference in its extra field",
		"cip25 from the mint history",
		"cip25 entry found by a guess",
		"token registry only",
	} {
		if !kinds[k] {
			t.Errorf("raw shapes lack %q; have %v", k, kinds)
		}
	}
	if b, _ := os.ReadFile(sum); !bytes.HasPrefix(b, []byte("Summary\n")) {
		t.Errorf("summary file %q", b)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 3 {
		t.Errorf("files left in the output folder: %v", entries)
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// A base address whose stake address is also given is covered by it, so it
// is not sent.
func TestBaseAddressCoveredByStake(t *testing.T) {
	f := newWallet(t)
	out, code := runWallet(t, f, "", base1, stake1)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	for i, p := range f.paths {
		if p == "/address_assets" || strings.Contains(f.bodies[i], base1) {
			t.Errorf("the base address was sent to %s", p)
		}
	}
	if !strings.Contains(out, "is covered by its stake address") {
		t.Errorf("output %s", out)
	}
}

// A payment address with a stake part is read as its whole wallet: the stake
// address CIP-19 derives from it is sent, once however many of the wallet's
// addresses are given, and the payment address itself is sent nowhere.
func TestBaseAddressScansWholeWallet(t *testing.T) {
	// base1 and script1 share the stake key of stake1 (CIP-19 §Test Vectors,
	// type-00 and type-01); base2 has the script stake part of stake2.
	const script1 = "addr1z8phkx6acpnf78fuvxn0mkew3l0fd058hzquvz7w36x4gten0d3vllmyqwsx5wktcd8cc3sq835lu7drv2xwl2wywfgs9yc0hh"
	f := newWallet(t)
	out, code := runWallet(t, f, "", base1, script1, base2, enter)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	var account, atAddress string
	for i, p := range f.paths {
		switch p {
		case "/account_assets":
			account += f.bodies[i]
		case "/address_assets":
			atAddress += f.bodies[i]
		}
		for _, a := range []string{base1, script1, base2} {
			if strings.Contains(f.bodies[i], a) {
				t.Errorf("a payment address of a wallet was sent to %s", p)
			}
		}
	}
	// The listing is asked for until a page comes back empty, so each
	// address is in two request bodies.
	if strings.Count(account, stake1) != 2 || strings.Count(account, stake2) != 2 {
		t.Errorf("account_assets bodies %s", account)
	}
	if !strings.Contains(atAddress, enter) {
		t.Errorf("the address with no stake part was not read on its own: %s", atAddress)
	}
	for _, want := range []string{
		"  " + stake1 + "\n",
		"  " + stake2 + "\n",
		"  " + enter + "\n",
		"The whole wallet is read, through its stake address " + stake1,
		"The whole wallet is read, through its stake address " + stake2,
		"is covered by its stake address",
		"has no stake part",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q: %s", want, out)
		}
	}
	if strings.Contains(out, "  "+base1+"\n") {
		t.Errorf("the payment address is listed as sent: %s", out)
	}
}

// The shared-asset form of label 721, older than CIP-25, is read: the file
// under asset.ipfs and the gallery's files, for a token named under tokens,
// and as a guess for one minted by the transaction but not named there.
// Metadata in that form for another policy is not taken.
func TestSharedAssetForm(t *testing.T) {
	shared := func(policy string) string {
		return `{"721": {"policyId": "` + policy + `", "cnftFormatVersion": "0.01", "publisher": ["https://example.org"],
			"asset": {"url": "https://ipfs.io/ipfs", "ipfs": "` + cidV0 + `", "mimeType": "image/gif", "assetName": "Knit",
				"gallery": [{"url": "https://ipfs.io/ipfs", "ipfs": "ipfs://ipfs://` + cidV1 + `", "mimeType": "video/mp4"}],
				"attributes": {"print": "ipfs://` + cidV1 + `/print.pdf"}},
			"tokens": {"Knit001": "Knit #001", "Knit002": "Knit #002"}}}`
	}
	f := &fakeKoios{}
	f.holdings = []map[string]string{holding(polA, hx("Knit001")), holding(polA, hx("KNIT003")), holding(polB, hx("Knit001"))}
	for i, h := range f.holdings {
		// The third asset's transaction carries the form for another policy.
		f.infos = append(f.infos, map[string]any{"policy_id": h["policy_id"], "asset_name": h["asset_name"], "fingerprint": h["fingerprint"],
			"mint_cnt": 1, "minting_tx_hash": fmt.Sprint("tx", i), "minting_tx_metadata": json.RawMessage(shared(polA))})
	}
	jsonl := filepath.Join(t.TempDir(), "scan.jsonl")
	out, code := runWallet(t, f, "", "-out", jsonl, stake1)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, want := range []string{
		"an early format from before CIP-25 (721.asset and 721.tokens), in the mint transaction Koios picked: 2",
		"721.asset and 721.tokens, cnftFormatVersion 0.01",
		`"Knit #001"`,
		"found by a guess: early format: the asset is not among the names under tokens",
		"asset.ipfs (early format): 2",
		"asset.gallery ipfs (early format): 2",
		"elsewhere in the metadata: 2",
		"bare CID: 2",
		"ipfs:// written twice: 2",
		"image/gif",
		"video/mp4",
		"none found: 1",
		"Assets with at least one IPFS file: 2 of 3",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, l := range readLines(t, jsonl) {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		refs := m["references"].([]any)
		switch {
		case m["policy_id"] == polB:
			if m["metadata_source"] != "none" || len(refs) != 0 {
				t.Errorf("another policy's metadata was taken: %v", m)
			}
		case len(refs) != 3 || m["metadata_source"] != "pre-cip25-shared-asset":
			t.Errorf("record %v", m)
		default:
			first, third := refs[0].(map[string]any), refs[2].(map[string]any)
			if first["field"] != "asset.ipfs" || first["cid"] != cidV0 || first["media_type"] != "image/gif" || third["field"] != "asset.attributes.print" || third["path"] != "print.pdf" {
				t.Errorf("references %v", refs)
			}
		}
	}
}

// Metadata in CIP-25's layout under a label that is not 721 is read as a
// guess, only when label 721 has no entry for the token, and never for
// another policy.
func TestOtherLabelForm(t *testing.T) {
	entry := func(name, cid string) string {
		return `{"` + polA + `": {"` + name + `": {"id": 76, "name": "Awaken", "image": "ipfs://ipfs/` + cid + `"}}}`
	}
	f := &fakeKoios{}
	f.holdings = []map[string]string{holding(polA, hx("Mint76")), holding(polA, hx("Mint77")), holding(polB, hx("Mint76"))}
	metas := []string{
		`{"76": ` + entry("Mint76", cidV0) + `, "674": {"msg": ["hi"]}}`,
		// Label 721 has the token's entry, so the other label is not looked at.
		`{"77": ` + entry("Mint77", cidV0) + `, "721": {"` + polA + `": {"Mint77": {"name": "Standard", "image": "ipfs://` + cidV1 + `"}}}}`,
		// The third asset's transaction carries the entry of another policy.
		`{"76": ` + entry("Mint76", cidV0) + `}`,
	}
	for i, h := range f.holdings {
		f.infos = append(f.infos, map[string]any{"policy_id": h["policy_id"], "asset_name": h["asset_name"], "fingerprint": h["fingerprint"],
			"mint_cnt": 1, "minting_tx_hash": fmt.Sprint("tx", i), "minting_tx_metadata": json.RawMessage(metas[i])})
	}
	jsonl := filepath.Join(t.TempDir(), "scan.jsonl")
	out, code := runWallet(t, f, "", "-out", jsonl, stake1)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, want := range []string{
		"CIP-25's layout under a label other than 721, in the mint transaction Koios picked: 1",
		"CIP-25, in the mint transaction Koios picked: 1",
		"found by a guess: CIP-25: the entry is under a label other than 721",
		"the metadata is under label 76, not 721",
		"Metadata found only through a form no standard defines (a guess): 1",
		`"Awaken"`,
		"ipfs://ipfs/: 1",
		"none found: 1",
		"Assets with at least one IPFS file: 2 of 3",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, l := range readLines(t, jsonl) {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		refs := m["references"].([]any)
		switch {
		case m["policy_id"] == polB:
			if m["metadata_source"] != "none" || len(refs) != 0 {
				t.Errorf("another policy's metadata was taken: %v", m)
			}
		case m["asset_name"] == hx("Mint77"):
			if m["metadata_source"] != "cip25" || m["metadata_guess"] != nil || len(refs) != 1 || refs[0].(map[string]any)["cid"] != cidV1 {
				t.Errorf("label 721 did not win: %v", m)
			}
		default:
			if m["metadata_source"] != "cip25-layout-other-label" || len(refs) != 1 || refs[0].(map[string]any)["field"] != "image" || refs[0].(map[string]any)["cid"] != cidV0 {
				t.Errorf("record %v", m)
			}
		}
	}
}

// -address-only reads the one address and leaves the rest of the wallet.
func TestAddressOnly(t *testing.T) {
	f := newWallet(t)
	out, code := runWallet(t, f, "", "-address-only", base1)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	sent := false
	for i, p := range f.paths {
		if p == "/account_assets" || strings.Contains(f.bodies[i], stake1) {
			t.Errorf("the stake address was sent to %s", p)
		}
		sent = sent || (p == "/address_assets" && strings.Contains(f.bodies[i], base1))
	}
	if !sent || !strings.Contains(out, "only the tokens at that one address are read (-address-only)") {
		t.Errorf("sent %v, output %s", sent, out)
	}
}

// With a token, the program says that Koios can tie the addresses to the
// token's account, and sends the token only in the Authorization header.
func TestTokenNotice(t *testing.T) {
	f := newWallet(t)
	srv := httptest.NewServer(f)
	defer srv.Close()
	t.Setenv("REPINIT_KOIOS_URL", srv.URL)
	t.Setenv("REPINIT_KOIOS_TOKEN", "secret-token")
	var out bytes.Buffer
	if code := realMain([]string{stake1}, strings.NewReader(""), &out, &out); code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	if !strings.Contains(out.String(), "Koios can tie these addresses to that account. Running without the token avoids that.") {
		t.Errorf("no token notice: %s", out.String())
	}
	if strings.Contains(out.String(), "secret-token") || f.auth[0] != "Bearer secret-token" {
		t.Errorf("token printed or not sent: %v", f.auth)
	}
	for i := range f.paths {
		if strings.Contains(f.queries[i]+f.bodies[i], "secret-token") {
			t.Error("token sent outside the header")
		}
	}
	f2 := newWallet(t)
	o2, _ := runWallet(t, f2, "", stake1)
	if strings.Contains(o2, "Koios token is in use") {
		t.Error("token notice without a token")
	}
}

// -check says what would be sent and sends nothing.
func TestCheckOnly(t *testing.T) {
	f := newWallet(t)
	t.Setenv("REPINIT_KOIOS_TOKEN", "")
	out, code := runWallet(t, f, stake1+" "+base1+" "+enter+"\n", "-check")
	if code != 0 || len(f.paths) != 0 {
		t.Fatalf("exit %d, requests %v: %s", code, f.paths, out)
	}
	for _, want := range []string{"These addresses would be sent to Koios", "  " + stake1, "is covered by its stake address", "  " + enter, "nothing was sent"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q: %s", want, out)
		}
	}
	if _, code := runWallet(t, f, "", "-check", "-policy", polA); code != 2 {
		t.Errorf("-check with -policy: exit %d", code)
	}
}

// A run that stops leaves an earlier summary file as it was.
func TestStopsOn429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	t.Setenv("REPINIT_KOIOS_URL", srv.URL)
	sum := filepath.Join(t.TempDir(), "summary.txt")
	os.WriteFile(sum, []byte("earlier"), 0o600)
	var out bytes.Buffer
	if code := realMain([]string{"-summary", sum, stake1}, strings.NewReader(""), &out, &out); code != 1 {
		t.Errorf("exit %d", code)
	}
	if !strings.Contains(out.String(), "The scan stopped: Koios is refusing more requests") {
		t.Errorf("output %s", out.String())
	}
	if b, _ := os.ReadFile(sum); string(b) != "earlier" {
		t.Errorf("summary file now %q", b)
	}
}

func TestUsageErrors(t *testing.T) {
	cases := [][]string{
		{"-policy", "abc"},
		{"-limit", "5", stake1},
		{"-policy", polA, stake1},
		{"addr_test1vz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzerspjrlsz"},
		{"-label", "70000", "-policy", polA},
	}
	for _, args := range cases {
		var out bytes.Buffer
		if code := realMain(args, strings.NewReader(""), &out, &out); code != 2 {
			t.Errorf("%v: exit %d, %s", args, code, out.String())
		}
	}
	var out bytes.Buffer
	if code := realMain(nil, strings.NewReader("\n"), &out, &out); code != 2 || !strings.Contains(out.String(), "No address given") {
		t.Errorf("empty input: %s", out.String())
	}
}

func TestEscapeControls(t *testing.T) {
	in := []byte(`{"a":"x` + "\u009b" + `y` + "\x7f" + `z` + "\u2028" + `w` + "\u202e" + `v` + "\U000e0001" + `"}`)
	got := escapeControls(in)
	if string(got) != `{"a":"x\u009by\u007fz\u2028w\u202ev\udb40\udc01"}` {
		t.Errorf("got %s", got)
	}
	var v map[string]string
	if err := json.Unmarshal(got, &v); err != nil || v["a"] != "x\u009by\x7fz\u2028w\u202ev\U000e0001" {
		t.Errorf("does not decode back: %v %q", err, v["a"])
	}
}

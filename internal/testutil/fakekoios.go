package testutil

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/crypto2099/repinit/internal/tokenmeta"
)

// Fixtures shared by the wallet tests: an address of each kind from CIP-19
// §Test Vectors, three policy IDs, and two CIDs of one object.
const (
	Enter  = "addr1vx2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzers66hrl8"
	Stake1 = "stake1uyehkck0lajq8gr28t9uxnuvgcqrc6070x3k9r8048z8y5gh6ffgw"
)

// Two CIDs of one object: its CIDv0 and the CIDv1 with the same hash.
const (
	CidV0 = "QmbQDvKJeo2NgGcGdnUiUFibTzuKNK5Uij7jzmK8ZccmWp"
	CidV1 = "bafybeigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi"
)

var (
	PolA = strings.Repeat("a1", 28)
	PolB = strings.Repeat("b2", 28)
	PolC = strings.Repeat("c3", 28)
)

// Hx is the hex text of s.
func Hx(s string) string { return hex.EncodeToString([]byte(s)) }

// PB is the JSON of a datum byte string holding the text s.
func PB(s string) string { return `{"bytes":"` + Hx(s) + `"}` }

// FakeKoios serves one wallet's assets the way Koios does, and records every
// request.
type FakeKoios struct {
	// Mu guards the request records below while the fake serves.
	Mu      sync.Mutex
	Paths   []string
	Queries []string
	Bodies  []string
	Auth    []string
	// Agents holds each request's User-Agent.
	Agents   []string
	Holdings []map[string]string
	AtAddr   []map[string]string
	Infos    []map[string]any
	// History holds each asset's mint history, by asset name in hex.
	History map[string]string
	// Deep is an asset name (hex) whose asset_info row the fake nests
	// deeper than Go's JSON decoder accepts.
	Deep string
	// Refuse, if set, is the HTTP status every request is answered with.
	Refuse int
}

func (f *FakeKoios) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.Mu.Lock()
	f.Paths = append(f.Paths, r.URL.Path)
	f.Queries = append(f.Queries, r.URL.RawQuery)
	f.Bodies = append(f.Bodies, string(body))
	f.Auth = append(f.Auth, r.Header.Get("Authorization"))
	f.Agents = append(f.Agents, r.Header.Get("User-Agent"))
	f.Mu.Unlock()
	if f.Refuse != 0 {
		w.WriteHeader(f.Refuse)
		fmt.Fprint(w, "refused")
		return
	}
	switch r.URL.Path {
	case "/policy_asset_list":
		if r.URL.Query().Get("offset") != "0" {
			fmt.Fprint(w, "[]")
			return
		}
		var out []map[string]string
		for _, h := range f.Holdings {
			if h["policy_id"] == r.URL.Query().Get("_asset_policy") {
				out = append(out, map[string]string{"asset_name": h["asset_name"], "fingerprint": h["fingerprint"], "total_supply": h["quantity"]})
			}
		}
		json.NewEncoder(w).Encode(out)
	case "/account_assets", "/address_assets":
		if r.URL.Query().Get("offset") != "0" {
			fmt.Fprint(w, "[]")
			return
		}
		if r.URL.Path == "/address_assets" {
			json.NewEncoder(w).Encode(f.AtAddr)
			return
		}
		json.NewEncoder(w).Encode(f.Holdings)
	case "/asset_info":
		var req struct {
			List [][]string `json:"_asset_list"`
		}
		json.Unmarshal(body, &req)
		var out []map[string]any
		deep := false
		for _, a := range req.List {
			for _, in := range f.Infos {
				if in["policy_id"] == a[0] && in["asset_name"] == a[1] {
					out = append(out, in)
				}
			}
			deep = deep || a[1] == f.Deep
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
		h, ok := f.History[r.URL.Query().Get("_asset_name")]
		if !ok {
			h = `[]`
		}
		fmt.Fprint(w, h)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// Holding is one row of Koios's account_assets answer for an asset of the
// wallet whose stake address is Stake1.
func Holding(policy, nameHex string) map[string]string {
	p, _ := hex.DecodeString(policy)
	n, _ := hex.DecodeString(nameHex)
	return map[string]string{"stake_address": Stake1, "policy_id": policy, "asset_name": nameHex, "fingerprint": tokenmeta.Fingerprint(p, n), "quantity": "1"}
}

// V1Of is the CIDv1 form of a CIDv0: the same codec and multihash.
func V1Of(t testing.TB, v0 string) string {
	c, err := cid.Decode(v0)
	if err != nil {
		t.Fatal(err)
	}
	return cid.NewCidV1(c.Type(), c.Hash()).String()
}

// NewWallet is a fake wallet of eleven assets that cover the metadata forms
// the scan reads.
func NewWallet(t testing.TB) *FakeKoios {
	f := &FakeKoios{}
	n222 := hex.EncodeToString(append(tokenmeta.LabelPrefix(222), "N1"...))
	n333 := hex.EncodeToString(append(tokenmeta.LabelPrefix(333), "FT"...))
	hexy := "ff01"
	f.Holdings = []map[string]string{
		Holding(PolA, Hx("Bud1")),
		Holding(PolA, Hx("Again")),
		Holding(PolB, Hx("Two")),
		Holding(PolC, n222),
		Holding(PolC, n333),
		Holding(PolC, Hx("Gone")),
		Holding(PolB, Hx("Odd")),
		Holding(PolB, Hx("Sub")),
		Holding(PolB, hexy),
		Holding(PolA, Hx("Old")),
		Holding(PolC, Hx("Deep")),
	}
	// The same asset held at another address is counted once.
	dup := Holding(PolA, Hx("Bud1"))
	delete(dup, "stake_address")
	dup["address"] = Enter
	dup["quantity"] = "2"
	f.AtAddr = []map[string]string{dup}
	f.Holdings[6]["fingerprint"] = "asset1wrong"

	datum222 := `{"constructor": 0, "fields": [{"map": [{"k": ` + PB("721") + `, "v": {"map": [{"k": {"bytes": "` + PolC + `"}, "v": {"map": [{"k": ` + PB("N1") + `, "v": {"map": [{"k": ` + PB("name") + `, "v": ` + PB("Nested One") + `}, {"k": ` + PB("image") + `, "v": {"list": [` + PB("ipfs://") + `, ` + PB(CidV1) + `]}}]}}]}}]}}]}, {"int": 4}]}`
	datum333 := `{"constructor": 0, "fields": [{"map": [{"k": ` + PB("name") + `, "v": ` + PB("Fun") + `}, {"k": ` + PB("logo") + `, "v": ` + PB("ipfs://"+CidV0) + `}]}, {"int": 1}, {"map": [{"k": ` + PB("standard_image") + `, "v": ` + PB("ipfs://"+CidV1) + `}, {"k": ` + PB("portal") + `, "v": {"bytes": ""}}]}]}`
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
	hs := f.Holdings
	f.Infos = []map[string]any{
		info(hs[0], 1, `{"721": {"`+PolA+`": {"Bud1": {"name": "Bud \u001b[31mOne", "image": "ipfs://`+CidV0+`", "files": [{"src": "https://ipfs.io/ipfs/`+CidV1+`", "mediaType": "video/mp4", "name": "clip"}, {"src": "data:image/png;base64,AAAA", "mediaType": "image/png"}]}}}}`),
		info(hs[1], 2, `{"674": {"msg": "later"}}`),
		info(hs[2], 1, `{"721": {"version": 2, "0x`+PolB+`": {"0x`+Hx("Two")+`": {"name": "Two", "image": "ar://abc", "extra": {"deep": ["ipfs://", "`+CidV0+`"]}}}}}`),
		info(hs[3], 1, `{"721": {"nonce": "x"}}`, "cip68_metadata", raw(`{"222": `+datum222+`}`)),
		info(hs[4], 1, "", "cip68_metadata", raw(`{"333": `+datum333+`}`)),
		info(hs[6], 1, "", "fingerprint", "asset1wrong", "registry_name", "Odd Coin"),
		info(hs[7], 1, `{"721": {"`+PolB+`": {"Sub": {"name": "Sub\u202eXYZ\u200b", "image": "https://`+V1Of(t, CidV0)+`.ipfs.nftstorage.link/", "files": [{"src": ["ipfs://`+CidV1+`", "ipfs://`+CidV0+`"], "mediaType": "image/png"}]}}}}`),
		info(hs[8], 1, `{"721": {"version": 2, "0x`+PolB+`": {"`+hexy+`": {"name": "Hexy", "image": "ipfs://`+CidV0+`"}}}}`),
		info(hs[9], 3, `{"674": {"msg": "later"}}`),
		info(hs[10], 1, `{}`),
	}
	f.History = map[string]string{
		Hx("Again"): fmt.Sprintf(`[{"minting_txs": [
			{"tx_hash": "t3", "quantity": "1", "metadata": [{"key": "674", "json": {"msg": "later"}}]},
			{"tx_hash": "t2", "quantity": "-1", "metadata": [{"key": "721", "json": {"%[1]s": {"Again": {"name": "burned", "image": "ipfs://%[2]s"}}}}]},
			{"tx_hash": "t1", "quantity": "1", "metadata": [{"key": "721", "json": {"%[1]s": {"Again": {"name": "first", "image": "ipfs://%[3]s/1.png"}}}}]}
		]}]`, PolA, CidV1, CidV0),
		// The latest mint with label 721 names another asset only; an
		// earlier one names this one.
		Hx("Old"): fmt.Sprintf(`[{"minting_txs": [
			{"tx_hash": "o3", "block_time": 30, "quantity": "1", "metadata": [{"key": "674", "json": {"msg": "later"}}]},
			{"tx_hash": "o1", "block_time": 10, "quantity": "1", "metadata": [{"key": "721", "json": {"%[1]s": {"Old": {"name": "old", "image": "ipfs://%[2]s"}}}}]},
			{"tx_hash": "o2", "block_time": 20, "quantity": "1", "metadata": [{"key": "721", "json": {"%[1]s": {"Other": {"name": "other"}}}}]}
		]}]`, PolA, CidV1),
	}
	return f
}

package koios

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/crypto2099/repinit/internal/netutil"
)

// Holding is one asset held by an address, or one asset of a policy.
type Holding struct {
	// Address is the stake or payment address that holds it; empty for a
	// policy listing.
	Address     string
	PolicyID    string
	AssetName   string // hex
	Fingerprint string
	// Quantity is the amount held, or for a policy listing the total supply.
	Quantity string
}

type holdingRow struct {
	StakeAddress string `json:"stake_address"`
	Address      string `json:"address"`
	PolicyID     string `json:"policy_id"`
	AssetName    string `json:"asset_name"`
	Fingerprint  string `json:"fingerprint"`
	Quantity     string `json:"quantity"`
	TotalSupply  string `json:"total_supply"`
}

func (r holdingRow) holding(policy string) Holding {
	h := Holding{Address: r.StakeAddress, PolicyID: r.PolicyID, AssetName: r.AssetName, Fingerprint: r.Fingerprint, Quantity: r.Quantity}
	if h.Address == "" {
		h.Address = r.Address
	}
	if h.PolicyID == "" {
		h.PolicyID = policy
	}
	if h.Quantity == "" {
		h.Quantity = r.TotalSupply
	}
	return h
}

// AccountAssets lists the assets held by the given stake addresses, which
// cover every address of a wallet (POST /account_assets).
func (c *Client) AccountAssets(ctx context.Context, stakeAddresses []string) ([]Holding, error) {
	q := url.Values{}
	q.Set("select", "stake_address,policy_id,asset_name,fingerprint,quantity")
	q.Set("order", "stake_address.asc,policy_id.asc,asset_name.asc")
	return c.holdings(ctx, "/account_assets", "_stake_addresses", stakeAddresses, q)
}

// AddressAssets lists the assets held at the given payment addresses
// (POST /address_assets).
func (c *Client) AddressAssets(ctx context.Context, addresses []string) ([]Holding, error) {
	q := url.Values{}
	q.Set("select", "address,policy_id,asset_name,fingerprint,quantity")
	q.Set("order", "address.asc,policy_id.asc,asset_name.asc")
	return c.holdings(ctx, "/address_assets", "_addresses", addresses, q)
}

func (c *Client) holdings(ctx context.Context, path, field string, addrs []string, q url.Values) ([]Holding, error) {
	items := make([]json.RawMessage, len(addrs))
	for i, a := range addrs {
		items[i], _ = json.Marshal(a)
	}
	var out []Holding
	err := c.batches(ctx, field, items, func(body []byte, n int) error {
		return c.pageAll(ctx, http.MethodPost, path, q, body, 0, func(b []byte) (int, error) {
			var rows []holdingRow
			if err := json.Unmarshal(b, &rows); err != nil {
				return 0, fmt.Errorf("reading Koios's list of assets: %w", err)
			}
			for _, r := range rows {
				out = append(out, r.holding(""))
			}
			return len(rows), nil
		})
	})
	return out, err
}

// PolicyAssets lists the assets of a policy (GET /policy_asset_list), at
// most max of them when max is above zero, and only those whose hex name
// starts with prefix when prefix is not empty.
func (c *Client) PolicyAssets(ctx context.Context, policy, prefix string, max int) ([]Holding, error) {
	q := url.Values{}
	q.Set("_asset_policy", policy)
	if prefix != "" {
		q.Set("asset_name", "like."+prefix+"*")
	}
	q.Set("select", "asset_name,fingerprint,total_supply")
	q.Set("order", "asset_name.asc")
	var out []Holding
	err := c.pageAll(ctx, http.MethodGet, "/policy_asset_list", q, nil, max, func(b []byte) (int, error) {
		var rows []holdingRow
		if err := json.Unmarshal(b, &rows); err != nil {
			return 0, fmt.Errorf("reading Koios's list of assets: %w", err)
		}
		for _, r := range rows {
			out = append(out, r.holding(policy))
		}
		return len(rows), nil
	})
	return out, err
}

// pageAll asks for pages of PageSize rows until one comes back empty or max
// rows have been read. A short page is not taken as the end, so a server
// that caps pages below PageSize cannot cut the list short.
func (c *Client) pageAll(ctx context.Context, method, path string, q url.Values, body []byte, max int, add func([]byte) (int, error)) error {
	for offset, pages := 0, 0; ; pages++ {
		n := PageSize
		if max > 0 {
			n = min(n, max-offset)
		}
		if n <= 0 {
			return nil
		}
		if pages >= 10000 {
			return errors.New("Koios kept sending pages; stopping")
		}
		qq := url.Values{}
		for k, v := range q {
			qq[k] = v
		}
		qq.Set("limit", strconv.Itoa(n))
		qq.Set("offset", strconv.Itoa(offset))
		b, err := c.do(ctx, method, path, qq, body)
		if err != nil {
			var t *TimeoutError
			if errors.As(err, &t) {
				t.What = "listing the assets"
			}
			return err
		}
		got, err := add(b)
		if err != nil {
			return err
		}
		if got == 0 {
			return nil
		}
		offset += got
	}
}

// batches sends items as JSON bodies {"<field>": [items]} kept under the
// body limit, calling send for each. After a 413 it lowers the limit to
// SmallBodyLimit and sends the refused items again in smaller bodies.
func (c *Client) batches(ctx context.Context, field string, items []json.RawMessage, send func(body []byte, n int) error) error {
	for i := 0; i < len(items); {
		body, n := buildBody(field, items[i:], c.BodyLimit)
		err := send(body, n)
		var big *BodyTooLargeError
		if errors.As(err, &big) && c.BodyLimit > SmallBodyLimit {
			c.BodyLimit = SmallBodyLimit
			if c.Note != nil {
				c.Note(fmt.Sprintf("%s; continuing with requests under %d bytes", big.Error(), SmallBodyLimit))
			}
			continue
		}
		if err != nil {
			return err
		}
		i += n
	}
	return nil
}

// buildBody packs as many items as fit under limit bytes, and always at
// least one.
func buildBody(field string, items []json.RawMessage, limit int) ([]byte, int) {
	head := `{"` + field + `":[`
	body := []byte(head)
	n := 0
	for _, it := range items {
		// The body with this item: a comma, the item and the closing "]}".
		if n > 0 && len(body)+1+len(it)+2 >= limit {
			break
		}
		if n > 0 {
			body = append(body, ',')
		}
		body = append(body, it...)
		n++
	}
	return append(body, ']', '}'), n
}

// AssetID names one asset: the policy ID and asset name in hex.
type AssetID struct {
	PolicyID  string
	AssetName string
}

// AssetInfo is the part of Koios's asset_info answer this package asks
// for. The registry logo, a base64 image that can be tens of kilobytes, is
// left out.
type AssetInfo struct {
	PolicyID      string `json:"policy_id"`
	AssetName     string `json:"asset_name"`
	Fingerprint   string `json:"fingerprint"`
	MintingTxHash string `json:"minting_tx_hash"`
	MintCount     int64  `json:"mint_cnt"`
	// MintingTxMetadata is the whole metadata of the transaction Koios
	// picked: the latest mint of the asset that carries any metadata.
	MintingTxMetadata json.RawMessage `json:"minting_tx_metadata"`
	// CIP68Metadata is the datum of the output holding the token's
	// reference NFT, keyed by the token's label.
	CIP68Metadata  json.RawMessage `json:"cip68_metadata"`
	RegistryName   *string         `json:"registry_name"`
	RegistryTicker *string         `json:"registry_ticker"`
	// Problem is set, and nothing else but the policy ID and asset name, when
	// Koios's answer for this one asset could not be read.
	Problem string `json:"-"`
}

const assetInfoSelect = "policy_id,asset_name,fingerprint,minting_tx_hash,mint_cnt,minting_tx_metadata,cip68_metadata," +
	"registry_name:token_registry_metadata->>name,registry_ticker:token_registry_metadata->>ticker"

// AssetInfo fetches information and metadata for the given assets
// (POST /asset_info), in requests sized to the body limit. Koios leaves out
// assets it knows nothing about, so the answer may be shorter than ids.
// progress, if set, is called after each request with the number of assets
// asked about so far.
//
// A request that times out (HTTP 504), or whose answer cannot be decoded,
// is asked again in halves, down to one asset. An asset whose own answer
// cannot be decoded, such as metadata nested deeper than the JSON decoder
// allows, comes back with Problem set instead of stopping the scan. An
// answer that is not a JSON list at all stops the scan.
func (c *Client) AssetInfo(ctx context.Context, ids []AssetID, progress func(done, total int)) ([]AssetInfo, error) {
	items := make([]json.RawMessage, len(ids))
	for i, id := range ids {
		items[i], _ = json.Marshal([]string{id.PolicyID, id.AssetName})
	}
	q := url.Values{}
	q.Set("select", assetInfoSelect)
	var out []AssetInfo
	done := 0
	var fetch func(body []byte, from, to int) error
	halves := func(from, to int) error {
		mid := from + (to-from)/2
		for _, r := range [][2]int{{from, mid}, {mid, to}} {
			sub, _ := buildBody("_asset_list", items[r[0]:r[1]], 1<<30)
			if err := fetch(sub, r[0], r[1]); err != nil {
				return err
			}
		}
		return nil
	}
	fetch = func(body []byte, from, to int) error {
		b, err := c.do(ctx, http.MethodPost, "/asset_info", q, body)
		var t *TimeoutError
		if errors.As(err, &t) {
			if to-from == 1 {
				t.What = "reading one asset's information"
				return err
			}
			// A smaller query may finish in time.
			return halves(from, to)
		}
		if err != nil {
			return err
		}
		var rows []AssetInfo
		if err := json.Unmarshal(b, &rows); err != nil {
			// Only an answer that at least starts as a list is worth
			// asking for again in halves. Anything else, such as an error
			// page sent with status 200, would fail the same way for every
			// asset and spend the day's requests for nothing.
			if !bytes.HasPrefix(bytes.TrimLeft(b, " \t\r\n"), []byte("[")) {
				return fmt.Errorf("Koios's answer about the assets is not a list of assets: %s", netutil.Clean(string(b[:min(len(b), 400)]), 200))
			}
			if to-from > 1 {
				return halves(from, to)
			}
			out = append(out, AssetInfo{
				PolicyID:  ids[from].PolicyID,
				AssetName: ids[from].AssetName,
				Problem:   "Koios's answer for this asset could not be read (" + netutil.Clean(err.Error(), 200) + ")",
			})
			return nil
		}
		out = append(out, rows...)
		return nil
	}
	err := c.batches(ctx, "_asset_list", items, func(body []byte, n int) error {
		if err := fetch(body, done, done+n); err != nil {
			return err
		}
		done += n
		if progress != nil {
			progress(done, len(ids))
		}
		return nil
	})
	return out, err
}

// Mint is one mint or burn of an asset, with that transaction's metadata.
type Mint struct {
	TxHash    string `json:"tx_hash"`
	BlockTime int64  `json:"block_time"`
	// Quantity is negative for a burn.
	Quantity string `json:"quantity"`
	Metadata []struct {
		Key  string          `json:"key"`
		JSON json.RawMessage `json:"json"`
	} `json:"metadata"`
}

// AssetHistory returns every mint and burn of one asset, newest first
// (GET /asset_history). Koios lists a transaction once for each metadata
// label it carries.
func (c *Client) AssetHistory(ctx context.Context, policy, name string) ([]Mint, error) {
	q := url.Values{}
	q.Set("_asset_policy", policy)
	q.Set("_asset_name", name)
	q.Set("select", "minting_txs")
	b, err := c.do(ctx, http.MethodGet, "/asset_history", q, nil)
	if err != nil {
		var t *TimeoutError
		if errors.As(err, &t) {
			t.What = "reading an asset's mint history"
		}
		return nil, err
	}
	var rows []struct {
		MintingTxs []Mint `json:"minting_txs"`
	}
	if err := json.Unmarshal(b, &rows); err != nil {
		return nil, fmt.Errorf("reading Koios's mint history: %w", err)
	}
	var out []Mint
	for _, r := range rows {
		out = append(out, r.MintingTxs...)
	}
	return out, nil
}

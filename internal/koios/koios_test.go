package koios

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

// fake is a small stand-in for Koios. It serves only what the client asks
// for and records every request.
type fake struct {
	mu       sync.Mutex
	holdings []holdingRow // account_assets and policy_asset_list rows
	known    map[string]bool
	// bodyCap refuses POST bodies of this many bytes or more with 413.
	bodyCap int
	// timeoutOver answers 504 to an asset_info request asking about more
	// than this many assets.
	timeoutOver int
	// fail holds statuses to answer in turn before behaving normally.
	fail []int
	// deep is an asset ID (policy and name joined) whose metadata the fake
	// nests deeper than Go's JSON decoder accepts.
	deep string
	// notJSON answers every asset_info request with an HTML page and
	// status 200.
	notJSON bool

	requests []recorded
}

type recorded struct {
	method, path string
	query        map[string][]string
	body         string
	header       http.Header
	status       int
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	rec := recorded{method: r.Method, path: r.URL.Path, query: r.URL.Query(), body: string(body), header: r.Header.Clone()}
	status := http.StatusOK
	defer func() {
		rec.status = status
		f.requests = append(f.requests, rec)
		f.mu.Unlock()
	}()
	if len(f.fail) > 0 {
		status, f.fail = f.fail[0], f.fail[1:]
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "60")
		}
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"message": "fake refusal %d"}`, status)
		return
	}
	if r.Method == http.MethodPost && f.bodyCap > 0 && len(body) >= f.bodyCap {
		status = http.StatusRequestEntityTooLarge
		w.WriteHeader(status)
		// Koios answers a 413 in plain text, as seen on 2026-12-08.
		fmt.Fprintf(w, "Payload too large, body length was %d. Please ensure your request body size is below %d bytes", len(body), f.bodyCap)
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	page := func(rows []holdingRow) []holdingRow {
		if offset >= len(rows) {
			return []holdingRow{}
		}
		end := len(rows)
		if limit > 0 && offset+limit < end {
			end = offset + limit
		}
		return rows[offset:end]
	}
	switch r.URL.Path {
	case "/account_assets":
		var req struct {
			Stake []string `json:"_stake_addresses"`
		}
		json.Unmarshal(body, &req)
		var rows []holdingRow
		for _, h := range f.holdings {
			for _, s := range req.Stake {
				if h.StakeAddress == s {
					rows = append(rows, h)
				}
			}
		}
		json.NewEncoder(w).Encode(page(rows))
	case "/policy_asset_list":
		json.NewEncoder(w).Encode(page(f.holdings))
	case "/asset_info":
		var req struct {
			List [][]string `json:"_asset_list"`
		}
		json.Unmarshal(body, &req)
		if f.notJSON {
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "<html><body>Service temporarily unavailable</body></html>")
			return
		}
		if f.timeoutOver > 0 && len(req.List) > f.timeoutOver {
			status = http.StatusGatewayTimeout
			w.WriteHeader(status)
			return
		}
		out := []map[string]any{}
		for _, a := range req.List {
			if f.known != nil && !f.known[a[0]+a[1]] {
				continue
			}
			out = append(out, map[string]any{"policy_id": a[0], "asset_name": a[1], "fingerprint": "asset1x", "mint_cnt": 1, "minting_tx_metadata": nil, "cip68_metadata": nil, "registry_name": nil})
		}
		b, _ := json.Marshal(out)
		for _, a := range req.List {
			if a[0]+a[1] == f.deep {
				// Splice a value nested 10,001 levels into the asset's row.
				nested := strings.Repeat("[", 10001) + strings.Repeat("]", 10001)
				mark := `"asset_name":"` + a[1] + `",`
				b = []byte(strings.Replace(string(b), mark, mark+`"minting_tx_metadata":`+nested+`,`, 1))
			}
		}
		w.Write(b)
	case "/asset_history":
		fmt.Fprint(w, `[{"minting_txs": [{"tx_hash": "bb", "block_time": 2, "quantity": "1", "metadata": [{"key": "721", "json": {"v": 2}}]}, {"tx_hash": "aa", "block_time": 1, "quantity": "-1", "metadata": []}]}]`)
	default:
		status = http.StatusNotFound
		w.WriteHeader(status)
	}
}

func (f *fake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func newTest(t *testing.T, f *fake, token string) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := New(token)
	c.BaseURL = srv.URL
	c.Backoff = time.Millisecond
	c.limiter = rate.NewLimiter(rate.Inf, 1)
	return c
}

const stake = "stake1uyehkck0lajq8gr28t9uxnuvgcqrc6070x3k9r8048z8y5gh6ffgw"

func TestAccountAssetsPaging(t *testing.T) {
	f := &fake{}
	for i := 0; i < 2500; i++ {
		f.holdings = append(f.holdings, holdingRow{StakeAddress: stake, PolicyID: "aa", AssetName: fmt.Sprintf("%04x", i), Quantity: "1"})
	}
	f.holdings = append(f.holdings, holdingRow{StakeAddress: "stake1other", PolicyID: "bb", AssetName: "00", Quantity: "1"})
	c := newTest(t, f, "")
	got, err := c.AccountAssets(context.Background(), []string{stake})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2500 || got[0].AssetName != "0000" || got[2499].AssetName != "09c3" || got[0].Address != stake {
		t.Fatalf("got %d holdings, first %+v", len(got), got[0])
	}
	// Three full or partial pages, then an empty one that ends the list.
	if f.count() != 4 || c.Requests() != 4 {
		t.Errorf("%d requests seen, %d counted", f.count(), c.Requests())
	}
	for i, r := range f.requests {
		if r.query["offset"][0] != strconv.Itoa(1000*i) && !(i == 3 && r.query["offset"][0] == "2500") {
			t.Errorf("request %d offset %v", i, r.query["offset"])
		}
		if r.query["limit"][0] != "1000" || r.query["order"] == nil || r.query["select"] == nil {
			t.Errorf("request %d query %v", i, r.query)
		}
		if r.header.Get("User-Agent") != "repinit" || r.header.Get("Authorization") != "" {
			t.Errorf("request %d headers %v", i, r.header)
		}
	}
}

func TestTokenSentAsBearer(t *testing.T) {
	f := &fake{}
	c := newTest(t, f, " secret-token ")
	if _, err := c.AccountAssets(context.Background(), []string{stake}); err != nil {
		t.Fatal(err)
	}
	r := f.requests[0]
	if r.header.Get("Authorization") != "Bearer secret-token" {
		t.Errorf("Authorization %q", r.header.Get("Authorization"))
	}
	if strings.Contains(r.body, "secret") || strings.Contains(fmt.Sprint(r.query), "secret") {
		t.Error("token leaked into the body or the query")
	}
}

func TestPolicyAssetsMax(t *testing.T) {
	f := &fake{}
	for i := 0; i < 50; i++ {
		f.holdings = append(f.holdings, holdingRow{AssetName: fmt.Sprintf("%02x", i), TotalSupply: "1"})
	}
	c := newTest(t, f, "")
	got, err := c.PolicyAssets(context.Background(), "aa", "000de140", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 20 || got[0].PolicyID != "aa" || got[0].Quantity != "1" || f.count() != 1 {
		t.Errorf("%d holdings in %d requests: %+v", len(got), f.count(), got[0])
	}
	if q := f.requests[0].query; q["limit"][0] != "20" || q["asset_name"][0] != "like.000de140*" {
		t.Errorf("query %v", q)
	}
}

func ids(n int) []AssetID {
	out := make([]AssetID, n)
	for i := range out {
		out[i] = AssetID{PolicyID: strings.Repeat("ab", 28), AssetName: fmt.Sprintf("%064x", i)}
	}
	return out
}

func TestAssetInfoBatching(t *testing.T) {
	f := &fake{}
	c := newTest(t, f, "")
	want := ids(300)
	var lastDone int
	got, err := c.AssetInfo(context.Background(), want, func(done, total int) { lastDone = done })
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 300 || lastDone != 300 {
		t.Fatalf("got %d, progress %d", len(got), lastDone)
	}
	asked := map[string]int{}
	for _, r := range f.requests {
		if len(r.body) >= BodyLimit {
			t.Errorf("body of %d bytes", len(r.body))
		}
		var req struct {
			List [][]string `json:"_asset_list"`
		}
		if err := json.Unmarshal([]byte(r.body), &req); err != nil {
			t.Fatal(err)
		}
		for _, a := range req.List {
			asked[a[1]]++
		}
		if !strings.Contains(r.query["select"][0], "cip68_metadata") || strings.Contains(r.query["select"][0], "logo") {
			t.Errorf("select %v", r.query["select"])
		}
	}
	if len(asked) != 300 {
		t.Errorf("asked about %d assets", len(asked))
	}
	for k, n := range asked {
		if n != 1 {
			t.Errorf("asset %s asked %d times", k, n)
		}
	}
	// 300 entries of 128 bytes need 8 requests under 5,000 bytes.
	if len(f.requests) != 8 || c.LargestBody() >= BodyLimit {
		t.Errorf("%d requests, largest body %d", len(f.requests), c.LargestBody())
	}
}

func TestAssetInfoStepsDownAfter413(t *testing.T) {
	f := &fake{bodyCap: 1500}
	c := newTest(t, f, "")
	var notes []string
	c.Note = func(s string) { notes = append(notes, s) }
	got, err := c.AssetInfo(context.Background(), ids(40), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 40 {
		t.Fatalf("got %d", len(got))
	}
	if f.requests[0].status != http.StatusRequestEntityTooLarge {
		t.Fatalf("first request status %d", f.requests[0].status)
	}
	for _, r := range f.requests[1:] {
		if len(r.body) >= SmallBodyLimit || r.status != http.StatusOK {
			t.Errorf("after the 413: body %d bytes, status %d", len(r.body), r.status)
		}
	}
	if c.BodyLimit != SmallBodyLimit || len(notes) != 1 || !strings.Contains(notes[0], "below 1500 bytes") {
		t.Errorf("limit %d, notes %q", c.BodyLimit, notes)
	}
	// A 413 at the small size is not retried again.
	f2 := &fake{bodyCap: 100}
	c2 := newTest(t, f2, "")
	_, err = c2.AssetInfo(context.Background(), ids(40), nil)
	var big *BodyTooLargeError
	if !errors.As(err, &big) || f2.count() != 2 {
		t.Errorf("err %v after %d requests", err, f2.count())
	}
}

func Test429StopsAtOnce(t *testing.T) {
	f := &fake{fail: []int{429, 429, 429}}
	c := newTest(t, f, "")
	_, err := c.AssetInfo(context.Background(), ids(100), nil)
	var rl *RateLimitError
	if !errors.As(err, &rl) {
		t.Fatalf("err %v", err)
	}
	if f.count() != 1 || c.Requests() != 1 {
		t.Errorf("%d requests after a 429", f.count())
	}
	if rl.RetryAfter != time.Minute || !strings.Contains(err.Error(), "fake refusal 429") || !IsStop(err) {
		t.Errorf("error %q, retry after %s", err, rl.RetryAfter)
	}
}

func Test504SplitsTheBatch(t *testing.T) {
	f := &fake{timeoutOver: 5}
	c := newTest(t, f, "")
	got, err := c.AssetInfo(context.Background(), ids(20), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 20 {
		t.Errorf("got %d", len(got))
	}
	// One asset that still times out is an error that says what it was.
	f2 := &fake{fail: []int{504}}
	c2 := newTest(t, f2, "")
	_, err = c2.AssetInfo(context.Background(), ids(1), nil)
	var to *TimeoutError
	if !errors.As(err, &to) || !strings.Contains(err.Error(), "30-second") {
		t.Errorf("err %v", err)
	}
	// A listing that times out stops.
	f3 := &fake{fail: []int{504}}
	c3 := newTest(t, f3, "")
	if _, err := c3.AccountAssets(context.Background(), []string{stake}); !errors.As(err, &to) || f3.count() != 1 {
		t.Errorf("err %v after %d requests", err, f3.count())
	}
}

// One asset whose answer the JSON decoder refuses does not stop the scan:
// the batch is asked again in halves, and that asset alone is marked.
func TestAssetInfoUndecodableAssetIsolated(t *testing.T) {
	f := &fake{}
	all := ids(3)
	f.deep = all[1].PolicyID + all[1].AssetName
	c := newTest(t, f, "")
	got, err := c.AssetInfo(context.Background(), all, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d rows", len(got))
	}
	bad := 0
	for _, g := range got {
		if g.Problem != "" {
			bad++
			if g.PolicyID != all[1].PolicyID || g.AssetName != all[1].AssetName || !strings.Contains(g.Problem, "could not be read") {
				t.Errorf("marked %+v", g)
			}
		}
	}
	// Three assets, then one and two, then one and one.
	if bad != 1 || f.count() != 5 {
		t.Errorf("%d marked after %d requests", bad, f.count())
	}
}

// An answer that is not a list of assets stops the scan at once. Asking
// again in halves would cost two requests an asset and tell nothing.
func TestAssetInfoNotAListStops(t *testing.T) {
	f := &fake{notJSON: true}
	c := newTest(t, f, "")
	got, err := c.AssetInfo(context.Background(), ids(40), nil)
	if err == nil || !strings.Contains(err.Error(), "not a list of assets") {
		t.Fatalf("err %v with %d rows", err, len(got))
	}
	if f.count() != 1 {
		t.Errorf("%d requests, want 1", f.count())
	}
}

func TestRetriesServiceUnavailable(t *testing.T) {
	f := &fake{fail: []int{503, 502}}
	c := newTest(t, f, "")
	if _, err := c.AssetInfo(context.Background(), ids(3), nil); err != nil {
		t.Fatal(err)
	}
	if f.count() != 3 {
		t.Errorf("%d requests", f.count())
	}
}

func TestAuthAndOtherErrors(t *testing.T) {
	f := &fake{fail: []int{401}}
	c := newTest(t, f, "bad")
	_, err := c.AccountAssets(context.Background(), []string{stake})
	var a *AuthError
	if !errors.As(err, &a) || !IsStop(err) || f.count() != 1 {
		t.Errorf("err %v after %d requests", err, f.count())
	}
	f2 := &fake{fail: []int{400}}
	c2 := newTest(t, f2, "")
	_, err = c2.PolicyAssets(context.Background(), "zz", "", 0)
	var h *HTTPError
	if !errors.As(err, &h) || h.Status != 400 || IsStop(err) {
		t.Errorf("err %v", err)
	}
}

func TestAssetHistory(t *testing.T) {
	f := &fake{}
	c := newTest(t, f, "")
	m, err := c.AssetHistory(context.Background(), "aa", "bb")
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 2 || m[0].TxHash != "bb" || m[0].Metadata[0].Key != "721" || m[1].Quantity != "-1" {
		t.Errorf("got %+v", m)
	}
	q := f.requests[0].query
	if q["_asset_policy"][0] != "aa" || q["_asset_name"][0] != "bb" {
		t.Errorf("query %v", q)
	}
}

func TestRedirectToOtherHostRefused(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("followed a redirect to another host, Authorization %q", r.Header.Get("Authorization"))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/asset_info", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c := New("tok")
	c.BaseURL = srv.URL
	c.Backoff = time.Millisecond
	c.limiter = rate.NewLimiter(rate.Inf, 1)
	if _, err := c.AssetInfo(context.Background(), ids(1), nil); err == nil {
		t.Error("redirect followed")
	}
	// A refused redirect is not sent again.
	if c.Requests() != 1 {
		t.Errorf("%d requests", c.Requests())
	}
}

// An answer larger than MaxAnswer is not asked for again.
func TestOversizeAnswerNotRetried(t *testing.T) {
	f := &fake{}
	c := newTest(t, f, "")
	c.MaxAnswer = 50
	_, err := c.AssetInfo(context.Background(), ids(3), nil)
	if err == nil || !strings.Contains(err.Error(), "larger than 50 bytes") || f.count() != 1 {
		t.Errorf("err %v after %d requests", err, f.count())
	}
}

// Koios going quiet is retried once, then reported.
func TestIdleTimeoutRetriedOnce(t *testing.T) {
	var n sync.Mutex
	count := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Lock()
		count++
		n.Unlock()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer srv.Close()
	c := New("")
	c.BaseURL = srv.URL
	c.Backoff = time.Millisecond
	c.Idle = 50 * time.Millisecond
	c.limiter = rate.NewLimiter(rate.Inf, 1)
	_, err := c.AssetHistory(context.Background(), "aa", "bb")
	n.Lock()
	defer n.Unlock()
	if err == nil || !strings.Contains(err.Error(), "did not answer") || count != 2 {
		t.Errorf("err %v after %d requests", err, count)
	}
}

func TestBuildBody(t *testing.T) {
	items := []json.RawMessage{json.RawMessage(`"aaaa"`), json.RawMessage(`"bbbb"`), json.RawMessage(`"cccc"`)}
	body, n := buildBody("_x", items, 29)
	if string(body) != `{"_x":["aaaa","bbbb"]}` || n != 2 {
		t.Errorf("%s %d", body, n)
	}
	if body, n := buildBody("_x", items, 30); len(body) != 29 || n != 3 {
		t.Errorf("%s %d", body, n)
	}
	// One item always goes in, even over the limit.
	if _, n := buildBody("_x", items, 1); n != 1 {
		t.Errorf("n %d", n)
	}
}

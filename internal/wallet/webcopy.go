package wallet

// A web link in metadata is fetched only as a copy that cannot be verified
// (decision 5 of wallet-scan.md). The link is written by whoever minted the
// token, so the request may go only to a public address over https: the
// address is checked when the connection is made, after DNS, so neither a
// name that resolves to the user's own network nor a redirect can reach a
// router, a printer or the user's own IPFS node. No proxy is used, because
// a proxy would make the request on the program's behalf to any address.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/crypto2099/repinit/internal/mediatype"
	"github.com/crypto2099/repinit/internal/netutil"
)

var errNotPublic = errors.New("the link leads to an address that is not on the public internet")

// globalUnicast6 is the only IPv6 range in use for public unicast.
var globalUnicast6 = netip.MustParsePrefix("2000::/3")

// publicAddr says an address is a public unicast one. An IPv6 address must
// be in 2000::/3, which leaves out the IPv4-compatible, site-local and
// other legacy forms.
func publicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if a.Is6() && !globalUnicast6.Contains(a) {
		return false
	}
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsUnspecified() ||
		a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() ||
		a.IsMulticast() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// nonPublic are ranges netip's own tests leave out: shared address space
// for carrier NAT, IETF protocol assignments, documentation, benchmarking,
// reserved and broadcast, NAT64 and the IPv6 documentation range.
var nonPublic = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "255.255.255.255/32",
		"64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001:db8::/32", "2002::/16",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

func webClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout: 15 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !publicAddr(ap.Addr()) {
				return errNotPublic
			}
			return nil
		},
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: 15 * time.Second,
			MaxIdleConns:        4,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "https" {
				return errors.New("the link redirects away from https")
			}
			return nil
		},
	}
}

// fetchWeb gets at most limit bytes from an https link.
func fetchWeb(ctx context.Context, client *http.Client, link string, limit int64) ([]byte, string, error) {
	if strings.HasSuffix(link, "…") {
		return nil, "", errors.New("the link was too long to keep in the scan's record")
	}
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Host == "" {
		return nil, "", errors.New("the link does not parse")
	}
	if u.Scheme != "https" {
		return nil, "", errors.New("only https links are fetched")
	}
	if u.User != nil {
		return nil, "", errors.New("the link carries a user name or password")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "repinit")
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errNotPublic) {
			return nil, "", errNotPublic
		}
		return nil, "", errors.New(netutil.Clean(err.Error(), 200))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("the site answered HTTP %d", resp.StatusCode)
	}
	if limit > 0 && resp.ContentLength > limit {
		return nil, "", fmt.Errorf("the site says it is %s, over the %s limit", human(resp.ContentLength), human(limit))
	}
	r := io.Reader(resp.Body)
	if limit > 0 {
		r = io.LimitReader(resp.Body, limit+1)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, "", errors.New(netutil.Clean(err.Error(), 200))
	}
	if limit > 0 && int64(len(data)) > limit {
		return nil, "", fmt.Errorf("it is over the %s limit", human(limit))
	}
	return data, resp.Header.Get("Content-Type"), nil
}

func (n *namer) webCopy(ctx context.Context, r bref, row *indexRow, base string) {
	if r.role == roleOther && !r.chosen {
		row.Status = selListed
		return
	}
	if !n.web {
		row.Status = stWebOff
		return
	}
	if base == "" {
		row.Status = stNoName
		return
	}
	if n.client == nil {
		n.client = webClient(2 * time.Minute)
	}
	data, ct, err := fetchWeb(ctx, n.client, r.value, n.sel.capFor(r))
	if err != nil {
		row.Status, row.Note = stWebFailed, err.Error()
		return
	}
	declared := r.declared
	if declared == "" {
		declared = ct
	}
	row.Declared, row.Bytes = netutil.Clean(declared, 100), int64(len(data))
	d := mediatype.Decide(data[:min(len(data), mediatype.HeadSize)], declared)
	setType(row, d)
	name, err := n.write(base, d.Ext, "web:"+r.value, func(w io.Writer) error { _, err := w.Write(data); return err })
	if err != nil {
		row.Status, row.Note = stWebFailed, netutil.Clean(err.Error(), 200)
		return
	}
	row.Status, row.File = stWeb, mediaDirName+"/"+name
	noteRenamed(row, base+d.Ext, name)
	fmt.Fprintf(n.out, "web copy saved for %s (%s)\n", base, human(int64(len(data))))
}

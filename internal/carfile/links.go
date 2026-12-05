package carfile

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/go-cid"
	"github.com/ipld/go-ipld-prime/codec/dagcbor"
	"github.com/ipld/go-ipld-prime/codec/dagjson"
	"github.com/ipld/go-ipld-prime/datamodel"
	cidlink "github.com/ipld/go-ipld-prime/linking/cid"
	"github.com/ipld/go-ipld-prime/node/basicnode"
	"github.com/ipld/go-ipld-prime/traversal"
)

// ErrUnsupportedCodec means a block's links cannot be read, so the DAG under
// it cannot be checked for completeness.
var ErrUnsupportedCodec = errors.New("unsupported IPLD codec")

// Links returns the CIDs a block links to, in order. It understands the
// codecs IPFS content uses: dag-pb and raw (everything `ipfs add` makes),
// and dag-cbor and dag-json.
func Links(c cid.Cid, data []byte) ([]cid.Cid, error) {
	switch c.Type() {
	case cid.Raw:
		return nil, nil
	case cid.DagProtobuf:
		n, err := merkledag.DecodeProtobuf(data)
		if err != nil {
			return nil, fmt.Errorf("%s: decoding dag-pb: %w", c, err)
		}
		out := make([]cid.Cid, 0, len(n.Links()))
		for _, l := range n.Links() {
			out = append(out, l.Cid)
		}
		return out, nil
	case cid.DagCBOR, cid.DagJSON:
		nb := basicnode.Prototype.Any.NewBuilder()
		var err error
		if c.Type() == cid.DagCBOR {
			err = dagcbor.Decode(nb, bytes.NewReader(data))
		} else {
			err = dagjson.Decode(nb, bytes.NewReader(data))
		}
		if err != nil {
			return nil, fmt.Errorf("%s: decoding: %w", c, err)
		}
		links, err := traversal.SelectLinks(nb.Build())
		if err != nil {
			return nil, fmt.Errorf("%s: reading links: %w", c, err)
		}
		return linkCIDs(c, links)
	default:
		return nil, fmt.Errorf("%s: codec 0x%x: %w", c, c.Type(), ErrUnsupportedCodec)
	}
}

func linkCIDs(c cid.Cid, links []datamodel.Link) ([]cid.Cid, error) {
	out := make([]cid.Cid, 0, len(links))
	for _, l := range links {
		cl, ok := l.(cidlink.Link)
		if !ok {
			return nil, fmt.Errorf("%s: link of unexpected type %T", c, l)
		}
		out = append(out, cl.Cid)
	}
	return out, nil
}

// decodeHeader decodes a CARv1 header and returns its roots.
func decodeHeader(buf []byte) ([]cid.Cid, error) {
	nb := basicnode.Prototype.Any.NewBuilder()
	if err := dagcbor.Decode(nb, bytes.NewReader(buf)); err != nil {
		return nil, fmt.Errorf("decoding CAR header: %w", err)
	}
	n := nb.Build()
	vn, err := n.LookupByString("version")
	if err != nil {
		return nil, fmt.Errorf("CAR header has no version: %w", ErrNotCARv1)
	}
	v, err := vn.AsInt()
	if err != nil || v != 1 {
		return nil, ErrNotCARv1
	}
	rn, err := n.LookupByString("roots")
	if err != nil {
		return nil, errors.New("CAR header has no roots")
	}
	var roots []cid.Cid
	it := rn.ListIterator()
	if it == nil {
		return nil, errors.New("CAR header roots is not a list")
	}
	for !it.Done() {
		_, e, err := it.Next()
		if err != nil {
			return nil, err
		}
		l, err := e.AsLink()
		if err != nil {
			return nil, fmt.Errorf("CAR header root is not a CID: %w", err)
		}
		cl, ok := l.(cidlink.Link)
		if !ok {
			return nil, fmt.Errorf("CAR header root of unexpected type %T", l)
		}
		roots = append(roots, cl.Cid)
	}
	return roots, nil
}

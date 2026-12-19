// Package carfile verifies IPFS blocks, holds them in a temporary on-disk
// store, and writes and checks CARv1 files.
//
// Every block that enters a Store is checked against its CID first, and a CAR
// is only written from a complete DAG: every block reachable from the root
// must be present. Together these give the backup its guarantee that a CAR on
// disk holds exactly the content its root CID names.
package carfile

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/crypto2099/repinit/internal/fsutil"
)

// MaxBlockSize is the largest block accepted from any source. IPFS
// implementations do not exchange blocks over 2 MiB.
const MaxBlockSize = 2 << 20

// maxCIDSize bounds the CID part of a CAR section, so a section can be
// rejected before its body is read.
const maxCIDSize = 512

// maxHeaderSize bounds a CAR header. Real headers are under 100 bytes.
const maxHeaderSize = 1 << 16

var (
	ErrHashMismatch  = errors.New("block does not match its CID")
	ErrBlockTooLarge = errors.New("block is larger than 2 MiB")
	ErrMissingBlock  = errors.New("block missing from the DAG")
	ErrNotCARv1      = errors.New("not a version 1 CAR")
	ErrWrongRoot     = errors.New("CAR is for a different root")
	ErrSpoolFull     = errors.New("more data than this CID should need")
)

// VerifyBlock reports whether data is the block that c names and is within
// the size limit. Identity CIDs carry their data inline and are checked the
// same way.
func VerifyBlock(c cid.Cid, data []byte) error {
	if len(data) > MaxBlockSize {
		return fmt.Errorf("%s: %w (%d bytes)", c, ErrBlockTooLarge, len(data))
	}
	got, err := c.Prefix().Sum(data)
	if err != nil {
		return fmt.Errorf("%s: cannot hash block: %w", c, err)
	}
	if !got.Equals(c) {
		return fmt.Errorf("%s: %w", c, ErrHashMismatch)
	}
	return nil
}

func isIdentity(c cid.Cid) bool {
	return c.Prefix().MhType == mh.IDENTITY
}

// identityData returns the data an identity CID carries inline.
func identityData(c cid.Cid) ([]byte, error) {
	d, err := mh.Decode(c.Hash())
	if err != nil {
		return nil, err
	}
	return d.Digest, nil
}

type span struct {
	off int64
	n   int
}

// Store is a set of verified blocks kept in one file on disk, indexed in
// memory by multihash. A spool Store (NewSpool) is a temporary file that
// blocks are appended to and that Close deletes. An indexed Store (IndexCAR)
// reads blocks in place from an existing CAR and leaves the file alone.
type Store struct {
	f     *os.File
	temp  bool
	keep  bool // Close leaves the file in place
	end   int64
	limit int64
	recv  int64 // bytes of every block offered to Put, repeats included
	index map[string]span
}

// recvSlack is how much more than its limit a spool is offered, counting
// blocks it already holds, before Put refuses: a source may repeat a few
// blocks, but not without end.
const recvSlack = 4 << 20

// Bytes is the size of the blocks held.
func (s *Store) Bytes() int64 { return s.end }

// Received is the number of bytes of blocks offered to Put and verified,
// whether held already or not.
func (s *Store) Received() int64 { return s.recv }

// SetLimit caps the bytes a spool will accept, so a source that sends
// endless or unrelated blocks cannot fill the disk. Zero means no cap.
func (s *Store) SetLimit(n int64) { s.limit = n }

// NewSpool creates an empty temporary Store in dir.
func NewSpool(dir string) (*Store, error) {
	f, err := os.CreateTemp(dir, "spool-*.tmp")
	if err != nil {
		return nil, err
	}
	return &Store{f: f, temp: true, index: map[string]span{}}, nil
}

// Close releases the file, and deletes it if the Store is a spool.
func (s *Store) Close() error {
	name := s.f.Name()
	err := s.f.Close()
	if s.temp && !s.keep {
		if rerr := os.Remove(name); rerr != nil && err == nil {
			err = rerr
		}
	}
	return err
}

// Len is the number of distinct blocks held.
func (s *Store) Len() int { return len(s.index) }

// Put verifies a block and stores it. A block already held is not written
// again.
func (s *Store) Put(c cid.Cid, data []byte) error {
	if !s.temp {
		return errors.New("carfile: Put on a read-only store")
	}
	if err := VerifyBlock(c, data); err != nil {
		return err
	}
	// Every byte offered counts, repeats too, so a source that sends one
	// block over and over is stopped like one that sends many.
	s.recv += int64(len(data))
	if s.limit > 0 && s.recv > s.limit+recvSlack {
		return fmt.Errorf("%w (more than %d bytes sent)", ErrSpoolFull, s.limit+recvSlack)
	}
	key := string(c.Hash())
	if _, ok := s.index[key]; ok {
		return nil
	}
	if s.limit > 0 && s.end+int64(len(data)) > s.limit {
		return fmt.Errorf("%w (over %d bytes)", ErrSpoolFull, s.limit)
	}
	if _, err := s.f.WriteAt(data, s.end); err != nil {
		return err
	}
	s.index[key] = span{off: s.end, n: len(data)}
	s.end += int64(len(data))
	return nil
}

// Has reports whether the block is held. Identity CIDs are always held.
func (s *Store) Has(c cid.Cid) bool {
	if isIdentity(c) {
		return true
	}
	_, ok := s.index[string(c.Hash())]
	return ok
}

// Get returns a held block. The bytes are checked against c again, so a CID
// that shares a multihash with a stored block but names a different codec
// still gets the right answer, and a file changed on disk is caught.
func (s *Store) Get(c cid.Cid) ([]byte, error) {
	if isIdentity(c) {
		return identityData(c)
	}
	sp, ok := s.index[string(c.Hash())]
	if !ok {
		return nil, fmt.Errorf("%s: %w", c, ErrMissingBlock)
	}
	data := make([]byte, sp.n)
	if _, err := s.f.ReadAt(data, sp.off); err != nil {
		// A file cut short since it was indexed ends a block early. That
		// is never the end of the content, so it must not reach a reader
		// as io.EOF.
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("reading block %s: %w", c, err)
	}
	if err := VerifyBlock(c, data); err != nil {
		return nil, err
	}
	return data, nil
}

// carReader reads a CARv1 stream section by section.
type carReader struct {
	r   *bufio.Reader
	pos int64
}

func (cr *carReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	cr.pos += int64(n)
	return n, err
}

func (cr *carReader) ReadByte() (byte, error) {
	b, err := cr.r.ReadByte()
	if err == nil {
		cr.pos++
	}
	return b, err
}

func (cr *carReader) readHeader() ([]cid.Cid, error) {
	n, err := binary.ReadUvarint(cr)
	if err != nil {
		return nil, fmt.Errorf("reading CAR header: %w", err)
	}
	if n == 0 || n > maxHeaderSize {
		return nil, fmt.Errorf("CAR header size %d is out of range", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(cr, buf); err != nil {
		return nil, fmt.Errorf("reading CAR header: %w", err)
	}
	return decodeHeader(buf)
}

// next returns the next section's CID and the length of its data, leaving the
// reader at the start of the data. It returns io.EOF at a clean end of stream.
func (cr *carReader) next() (cid.Cid, int, error) {
	n, err := binary.ReadUvarint(cr)
	if err == io.EOF {
		return cid.Undef, 0, io.EOF
	}
	if err != nil {
		return cid.Undef, 0, fmt.Errorf("reading CAR section: %w", err)
	}
	if n == 0 {
		return cid.Undef, 0, errors.New("CAR section has zero length")
	}
	if n > MaxBlockSize+maxCIDSize {
		return cid.Undef, 0, fmt.Errorf("CAR section of %d bytes: %w", n, ErrBlockTooLarge)
	}
	cidLen, c, err := cid.CidFromReader(cr)
	if err != nil {
		// The section's length has been read, so an end of stream here is
		// the end of a section, not of the CAR.
		if errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			err = io.ErrUnexpectedEOF
		}
		return cid.Undef, 0, fmt.Errorf("reading CID in CAR section: %w", err)
	}
	if uint64(cidLen) > n {
		return cid.Undef, 0, errors.New("CAR section is shorter than its CID")
	}
	return c, int(n) - cidLen, nil
}

// ReadCAR reads a CARv1 stream for root into the spool, verifying every
// block. The header must name root as its first root, which is checked
// before any block is read. Blocks that fail verification stop the read
// with an error: a source that sends one bad block is not trusted for the
// rest.
func ReadCAR(r io.Reader, s *Store, root cid.Cid) error {
	cr := &carReader{r: bufio.NewReaderSize(r, 1<<16)}
	roots, err := cr.readHeader()
	if err != nil {
		return err
	}
	if len(roots) == 0 || !roots[0].Equals(root) {
		return fmt.Errorf("%w: wanted %s, got %v", ErrWrongRoot, root, roots)
	}
	return readBlocks(cr, s)
}

// ReadCARAnyRoot reads a CARv1 stream into the spool like ReadCAR, but
// accepts whatever roots the header names and returns them. The trustless
// gateway spec leaves the roots of an answer unspecified and tells clients
// to ignore them, so a caller that asked for a path resolves it from the
// blocks it holds. The roots are returned also when the read fails later.
func ReadCARAnyRoot(r io.Reader, s *Store) ([]cid.Cid, error) {
	cr := &carReader{r: bufio.NewReaderSize(r, 1<<16)}
	roots, err := cr.readHeader()
	if err != nil {
		return nil, err
	}
	return roots, readBlocks(cr, s)
}

func readBlocks(cr *carReader, s *Store) error {
	for {
		c, n, err := cr.next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(cr, data); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return fmt.Errorf("reading block %s: %w", c, err)
		}
		if err := s.Put(c, data); err != nil {
			return err
		}
	}
}

// ReadRoot returns the block of root from the CARv1 file at path, verified,
// reading only as far as that block. The header must name root as its only
// root. A CAR written by WriteCAR holds the root first, so this reads the
// header and one block, which makes it cheap enough to ask of every backup.
func ReadRoot(path string, root cid.Cid) ([]byte, error) {
	if isIdentity(root) {
		return identityData(root)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cr := &carReader{r: bufio.NewReaderSize(f, 1<<16)}
	roots, err := cr.readHeader()
	if err != nil {
		return nil, err
	}
	if len(roots) != 1 || !roots[0].Equals(root) {
		return nil, fmt.Errorf("%w: wanted %s, got %v", ErrWrongRoot, root, roots)
	}
	for {
		c, n, err := cr.next()
		if err == io.EOF {
			return nil, fmt.Errorf("%s: %w", root, ErrMissingBlock)
		}
		if err != nil {
			return nil, err
		}
		if string(c.Hash()) != string(root.Hash()) {
			if _, err := io.CopyN(io.Discard, cr, int64(n)); err != nil {
				return nil, fmt.Errorf("reading block %s: %w", c, err)
			}
			continue
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(cr, data); err != nil {
			return nil, fmt.Errorf("reading block %s: %w", c, err)
		}
		if err := VerifyBlock(root, data); err != nil {
			return nil, err
		}
		return data, nil
	}
}

// IndexCAR opens a CARv1 file and indexes its blocks in place, verifying each
// one. The returned Store reads from the file and does not delete it.
func IndexCAR(path string) (*Store, []cid.Cid, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	s := &Store{f: f, index: map[string]span{}}
	cr := &carReader{r: bufio.NewReaderSize(f, 1<<16)}
	roots, err := cr.readHeader()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	for {
		c, n, err := cr.next()
		if err == io.EOF {
			return s, roots, nil
		}
		if err != nil {
			f.Close()
			return nil, nil, err
		}
		off := cr.pos
		data := make([]byte, n)
		if _, err := io.ReadFull(cr, data); err != nil {
			f.Close()
			return nil, nil, fmt.Errorf("reading block %s: %w", c, err)
		}
		if err := VerifyBlock(c, data); err != nil {
			f.Close()
			return nil, nil, err
		}
		if _, ok := s.index[string(c.Hash())]; !ok {
			s.index[string(c.Hash())] = span{off: off, n: n}
		}
	}
}

// Stats describes a DAG.
type Stats struct {
	Blocks int   // distinct blocks, identity blocks excluded
	Bytes  int64 // sum of block sizes
}

// BlockGetter is anything blocks can be read from by CID.
type BlockGetter interface {
	Get(cid.Cid) ([]byte, error)
}

// Walk visits every block reachable from root once, depth first, children in
// link order: the order Kubo's dag export uses. It fails if any block is
// missing or cannot be decoded, so a successful Walk proves the DAG is
// complete.
func Walk(root cid.Cid, src BlockGetter, visit func(c cid.Cid, data []byte) error) (Stats, error) {
	var st Stats
	seen := map[string]bool{}
	stack := []cid.Cid{root}
	for len(stack) > 0 {
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[c.KeyString()] {
			continue
		}
		seen[c.KeyString()] = true
		data, err := src.Get(c)
		if err != nil {
			return st, err
		}
		links, err := Links(c, data)
		if err != nil {
			return st, err
		}
		if !isIdentity(c) {
			st.Blocks++
			st.Bytes += int64(len(data))
		}
		if visit != nil {
			if err := visit(c, data); err != nil {
				return st, err
			}
		}
		for i := len(links) - 1; i >= 0; i-- {
			stack = append(stack, links[i])
		}
	}
	return st, nil
}

// WriteCAR writes the complete DAG under root as a CARv1 at path. It writes
// to a temporary file beside path and renames it into place only once every
// block has been written, so path never holds a partial CAR.
func WriteCAR(path string, root cid.Cid, src BlockGetter) (Stats, error) {
	tmp, err := os.CreateTemp(dirOf(path), ".partial-*.car")
	if err != nil {
		return Stats{}, err
	}
	keep := false
	defer func() {
		if !keep {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	w := bufio.NewWriterSize(tmp, 1<<16)
	if err := writeHeader(w, root); err != nil {
		return Stats{}, err
	}
	st, err := Walk(root, src, func(c cid.Cid, data []byte) error {
		if isIdentity(c) {
			return nil
		}
		return writeSection(w, c, data)
	})
	if err != nil {
		return st, err
	}
	if err := w.Flush(); err != nil {
		return st, err
	}
	if err := tmp.Sync(); err != nil {
		return st, err
	}
	if err := tmp.Close(); err != nil {
		return st, err
	}
	if err := fsutil.Rename(tmp.Name(), path); err != nil {
		return st, err
	}
	keep = true
	return st, nil
}

// VerifyFile checks that the CAR at path names root as its only root, that
// every block in it matches its CID, and that it holds every block reachable
// from root.
func VerifyFile(path string, root cid.Cid) (Stats, error) {
	s, roots, err := IndexCAR(path)
	if err != nil {
		return Stats{}, err
	}
	defer s.Close()
	if len(roots) != 1 || !roots[0].Equals(root) {
		return Stats{}, fmt.Errorf("CAR roots are %v, expected only %s", roots, root)
	}
	return Walk(root, s, nil)
}

func dirOf(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if os.IsPathSeparator(path[i]) {
			return path[:i]
		}
	}
	return "."
}

func writeSection(w io.Writer, c cid.Cid, data []byte) error {
	cb := c.Bytes()
	var lb [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(lb[:], uint64(len(cb)+len(data)))
	if _, err := w.Write(lb[:n]); err != nil {
		return err
	}
	if _, err := w.Write(cb); err != nil {
		return err
	}
	_, err := w.Write(data)
	return err
}

// writeHeader writes a CARv1 header with a single root. The header is the
// DAG-CBOR map {"roots": [root], "version": 1}, encoded by hand because its
// shape never changes; keys are in DAG-CBOR canonical order (shorter first).
func writeHeader(w io.Writer, root cid.Cid) error {
	var h bytes.Buffer
	h.WriteByte(0xa2) // map of 2
	cborText(&h, "roots")
	h.WriteByte(0x81)         // array of 1
	h.Write([]byte{0xd8, 42}) // tag 42: CID
	cb := root.Bytes()
	cborHead(&h, 2, uint64(len(cb)+1)) // byte string
	h.WriteByte(0x00)                  // multibase identity prefix
	h.Write(cb)
	cborText(&h, "version")
	h.WriteByte(0x01)
	var lb [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(lb[:], uint64(h.Len()))
	if _, err := w.Write(lb[:n]); err != nil {
		return err
	}
	_, err := w.Write(h.Bytes())
	return err
}

func cborText(b *bytes.Buffer, s string) {
	cborHead(b, 3, uint64(len(s)))
	b.WriteString(s)
}

func cborHead(b *bytes.Buffer, major byte, n uint64) {
	m := major << 5
	switch {
	case n < 24:
		b.WriteByte(m | byte(n))
	case n <= 0xff:
		b.Write([]byte{m | 24, byte(n)})
	case n <= 0xffff:
		b.Write([]byte{m | 25, byte(n >> 8), byte(n)})
	case n <= 0xffffffff:
		b.Write([]byte{m | 26, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)})
	default:
		b.WriteByte(m | 27)
		var x [8]byte
		binary.BigEndian.PutUint64(x[:], n)
		b.Write(x[:])
	}
}

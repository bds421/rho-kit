package encryption

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math"

	"github.com/tink-crypto/tink-go/v2/streamingaead/subtle"

	"github.com/bds421/rho-kit/infra/v2/storage"
)

// Ranged reads open single segments of the format stream.go describes.
// Tink's Go streaming AEAD only decrypts from the start, so the segment
// key and nonces are derived here as Tink derives them; the tests check
// every boundary against objects Tink wrote.

var _ storage.RangeReader = (*EncryptedStorage)(nil)

// GetRange returns the plaintext of r; the meta's Size is the plaintext
// size. It reads the header and then only the segments the range falls in,
// and authenticates each before any of its bytes are returned: the first
// before GetRange returns, so a wrong key fails here. A changed, moved or
// reordered segment, a cut-off object or one moved to another storage key
// fails with [ErrInvalidCiphertext] at the segment read. What the range
// returns is authentic and in place; the object's length is authenticated
// only by a read of its last segment, as an offset at or past the end does
// before it fails with [storage.ErrInvalidRange] ([storage.OpenReaderAt]
// reads the last block at once).
//
// The meta's ETag names the version by its header, whose salt every Put
// draws anew, so it is the same on every backend; r.IfMatch is checked
// against it, and a replaced object fails with [storage.ErrObjectChanged].
// The segments are read with the backend's ETag of the header's read as
// If-Match, so both reads see one version. Over a backend without ranged
// reads GetRange fails with [storage.ErrRangeUnavailable].
func (e *EncryptedStorage) GetRange(ctx context.Context, key string, r storage.Range) (io.ReadCloser, storage.ObjectMeta, error) {
	if err := storage.ValidateKey(key); err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	if err := storage.ValidateRange(r); err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	rr, ok := storage.AsRangeReader(e.backend)
	if !ok {
		return nil, storage.ObjectMeta{}, storage.ErrRangeUnavailable
	}
	mainKey, err := e.mainKey(ctx)
	if err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	defer clear(mainKey)
	opener, meta, err := openHeader(ctx, rr, key, mainKey)
	if err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	if r.IfMatch != "" && r.IfMatch != opener.version {
		return nil, storage.ObjectMeta{}, storage.ErrObjectChanged
	}
	plain, _ := plaintextSize(meta.Size) // checked by openHeader
	end := min(plain, r.Offset+r.Length)
	from, to := segmentOf(r.Offset), segmentOf(end-1)
	skip := r.Offset - plainStart(from)
	if r.Offset >= plain {
		// Authenticate the last segment, so the size the refusal rests on is
		// the object's, then refuse the range.
		from, to, end, skip = opener.last, opener.last, r.Offset, 0
	}
	start := cipherStart(from)
	body, _, err := rr.GetRange(ctx, key, storage.Range{
		Offset: start, Length: cipherEnd(to, meta.Size) - start, IfMatch: meta.ETag,
	})
	if err != nil {
		return nil, storage.ObjectMeta{}, rangeReadError(err)
	}
	sr := &segmentReader{
		body: body, opener: opener, size: meta.Size, next: from, to: to,
		skip: skip, remain: max(end-r.Offset, 0),
		sealed: make([]byte, SegmentSize), buf: make([]byte, 0, plainSegment),
	}
	if err := sr.openNext(); err != nil {
		_ = body.Close()
		return nil, storage.ObjectMeta{}, err
	}
	if r.Offset >= plain {
		_ = body.Close()
		return nil, storage.ObjectMeta{}, storage.ErrInvalidRange
	}
	meta.Size, meta.ETag = plain, opener.version
	return sr, meta, nil
}

// openHeader reads the object's header and derives the cipher of its
// segments; the meta's Size is the stored size and its ETag the backend's.
func openHeader(ctx context.Context, rr storage.RangeReader, key string, mainKey []byte) (segmentOpener, storage.ObjectMeta, error) {
	body, meta, err := rr.GetRange(ctx, key, storage.Range{Length: headerSize})
	if err != nil {
		return segmentOpener{}, storage.ObjectMeta{}, rangeReadError(err)
	}
	defer func() { _ = body.Close() }()
	var header [headerSize]byte
	if _, err := io.ReadFull(body, header[:]); err != nil {
		return segmentOpener{}, storage.ObjectMeta{}, rangeReadError(err)
	}
	if _, ok := plaintextSize(meta.Size); !ok || header[0] != headerSize {
		return segmentOpener{}, storage.ObjectMeta{}, ErrInvalidCiphertext
	}
	last := (meta.Size - 1) / SegmentSize
	if last >= math.MaxUint32 {
		return segmentOpener{}, storage.ObjectMeta{}, ErrInvalidCiphertext
	}
	salt, prefix := header[1:1+keySize], header[1+keySize:]
	segmentKey, err := hkdf.Key(sha256.New, mainKey, salt, string(aadForKey(key)), keySize)
	if err != nil {
		return segmentOpener{}, storage.ObjectMeta{}, err
	}
	defer clear(segmentKey)
	block, err := aes.NewCipher(segmentKey)
	if err != nil {
		return segmentOpener{}, storage.ObjectMeta{}, err
	}
	aead, err := cipher.NewGCMWithTagSize(block, tagSize)
	if err != nil {
		return segmentOpener{}, storage.ObjectMeta{}, err
	}
	sum := sha256.Sum256(header[:])
	o := segmentOpener{aead: aead, last: last, version: `"` + hex.EncodeToString(sum[:16]) + `"`}
	copy(o.prefix[:], prefix)
	return o, meta, nil
}

// rangeReadError reports a backend's failure as a failed read, and an
// object shorter than its format as [ErrInvalidCiphertext].
func rangeReadError(err error) error {
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, storage.ErrInvalidRange):
		return ErrInvalidCiphertext
	case errors.Is(err, storage.ErrObjectNotFound), errors.Is(err, storage.ErrValidation),
		errors.Is(err, storage.ErrObjectChanged):
		return err
	}
	return redactRead(err)
}

// segmentOpener opens the segments of one object.
type segmentOpener struct {
	aead   cipher.AEAD
	prefix [subtle.AESGCMHKDFNoncePrefixSizeInBytes]byte
	last   int64 // the number of the last segment
	// version names the object by its header, as GetRange's ETag.
	version string
}

// open authenticates and decrypts segment i into dst's storage.
func (o segmentOpener) open(dst, sealed []byte, i int64) ([]byte, error) {
	var nonce [subtle.AESGCMHKDFNonceSizeInBytes]byte
	copy(nonce[:], o.prefix[:])
	binary.BigEndian.PutUint32(nonce[len(o.prefix):], uint32(i)) //nolint:gosec // below MaxUint32, checked by openHeader
	if i == o.last {
		nonce[len(nonce)-1] = 1
	}
	plain, err := o.aead.Open(dst[:0], nonce[:], sealed, nil)
	if err != nil {
		return nil, ErrInvalidCiphertext
	}
	return plain, nil
}

// segmentOf is the number of the segment that holds plaintext offset p.
func segmentOf(p int64) int64 {
	if p < firstPlain {
		return 0
	}
	return 1 + (p-firstPlain)/plainSegment
}

// plainStart is the plaintext offset at which segment i begins.
func plainStart(i int64) int64 {
	if i == 0 {
		return 0
	}
	return firstPlain + (i-1)*plainSegment
}

// cipherStart is the stored offset of segment i's sealed bytes; the first
// segment's follow the header.
func cipherStart(i int64) int64 {
	if i == 0 {
		return headerSize
	}
	return i * SegmentSize
}

// cipherEnd is the stored offset after segment i of an object of size
// bytes.
func cipherEnd(i, size int64) int64 { return min((i+1)*SegmentSize, size) }

// segmentReader returns the plaintext of a range, opening one segment at a
// time from the ranged ciphertext.
type segmentReader struct {
	body     io.ReadCloser
	opener   segmentOpener
	size     int64 // stored size
	next, to int64 // the next segment to open, the last of the range
	skip     int64 // plaintext of the first segment before the range
	remain   int64 // plaintext of the range not yet opened
	sealed   []byte
	buf      []byte
	plain    []byte // opened, not yet returned
	err      error
}

func (s *segmentReader) Read(p []byte) (int, error) {
	for len(s.plain) == 0 {
		if s.remain == 0 {
			return 0, io.EOF
		}
		if s.err != nil {
			return 0, s.err
		}
		s.err = s.openNext()
	}
	n := copy(p, s.plain)
	s.plain = s.plain[n:]
	return n, nil
}

// openNext reads, authenticates and decrypts the next segment of the
// range.
func (s *segmentReader) openNext() error {
	if s.next > s.to {
		return ErrInvalidCiphertext
	}
	sealed := s.sealed[:cipherEnd(s.next, s.size)-cipherStart(s.next)]
	if _, err := io.ReadFull(s.body, sealed); err != nil {
		return rangeReadError(err)
	}
	plain, err := s.opener.open(s.buf, sealed, s.next)
	if err != nil {
		return err
	}
	if s.skip > int64(len(plain)) {
		return ErrInvalidCiphertext
	}
	plain = plain[s.skip:]
	s.skip = 0
	plain = plain[:min(int64(len(plain)), s.remain)]
	s.remain -= int64(len(plain))
	s.plain = plain
	s.next++
	return nil
}

func (s *segmentReader) Close() error { return s.body.Close() }

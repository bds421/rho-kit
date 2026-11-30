package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
)

var (
	// ErrInvalidRange is returned by [RangeReader.GetRange] for an offset
	// at or past the end of the object (an empty object has no range).
	ErrInvalidRange = errors.New("storage: range starts past the end of the object")

	// ErrRangeUnavailable is returned for a ranged read of a store whose
	// backend chain cannot read part of an object.
	ErrRangeUnavailable = errors.New("storage: ranged reads unavailable")

	// ErrObjectChanged is returned for a ranged read of an object that is no
	// longer the version an earlier read saw ([Range.IfMatch], [ReaderAt]).
	ErrObjectChanged = errors.New("storage: object changed while read")
)

// Range is the part of an object a [RangeReader.GetRange] reads.
type Range struct {
	// Offset is the first byte, at least zero.
	Offset int64
	// Length is the most bytes to read, above zero; fewer come back when
	// the object ends first.
	Length int64
	// IfMatch, when set, is the ETag an earlier GetRange of the same store
	// reported: the read fails with [ErrObjectChanged] unless the object is
	// still that version. A backend that reports no ETag matches none.
	IfMatch string
}

// RangeReader is the optional capability of reading part of an object
// without reading what comes before it. The local, in-memory and S3
// backends implement it; the hooks decorator forwards it with its read
// hook, and the encryption wrapper implements it over a backend that does,
// authenticating every segment it reads. Find it with [AsRangeReader].
type RangeReader interface {
	// GetRange returns the bytes of r. The meta's Size is the whole
	// object's, and its ETag and LastModified name the version read where
	// the backend has them. r must pass [ValidateRange]; an offset at or
	// past the end fails with [ErrInvalidRange], a missing key with
	// [ErrObjectNotFound], an IfMatch of another version with
	// [ErrObjectChanged]. Callers MUST Close the reader.
	GetRange(ctx context.Context, key string, r Range) (io.ReadCloser, ObjectMeta, error)
}

// AsRangeReader walks the Unwrap chain to find a RangeReader
// implementation. Returns (nil, false) if no backend in the chain
// implements RangeReader, or if traversal hits an [OpaqueDecorator] that
// does not itself implement RangeReader.
func AsRangeReader(s Storage) (RangeReader, bool) {
	return asImpl[RangeReader](s)
}

// ValidateRange checks a [Range]: an offset of at least zero, a length
// above zero, and their sum within int64.
func ValidateRange(r Range) error {
	if r.Offset < 0 || r.Length <= 0 || r.Length > math.MaxInt64-r.Offset {
		return fmt.Errorf("%w: a range needs an offset of at least zero and a length above zero", ErrValidation)
	}
	return nil
}

// LimitRange is a reader of at most length bytes of rc that closes rc, for
// a backend that reads a range from an opened object.
func LimitRange(rc io.ReadCloser, length int64) io.ReadCloser {
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(rc, length), rc}
}

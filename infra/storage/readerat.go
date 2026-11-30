package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
)

const (
	// ReaderAtBlockSize is how much a [ReaderAt] reads from the backend at
	// once: small reads (a zip's headers, a decompressor's buffer) are
	// served from the block they fall in.
	ReaderAtBlockSize = 1 << 20
	// readerAtBlocks is how many blocks a ReaderAt keeps.
	readerAtBlocks = 4
)

// ReaderAt reads one version of an object at any offset through its
// store's [RangeReader], an [io.ReaderAt] for a format with random access
// such as a zip, whose directory is at its end. It reads
// [ReaderAtBlockSize] at a time and keeps the last few blocks it read. It
// is safe for concurrent use; reads run one at a time.
type ReaderAt struct {
	ctx     context.Context
	r       RangeReader
	key     string
	version objectVersion

	mu     sync.Mutex
	blocks map[int64][]byte
	order  []int64 // block numbers, the most recently used last
}

// objectVersion is what a ReaderAt pins of the object it opened.
type objectVersion struct {
	size     int64
	etag     string
	modified time.Time
}

func versionOf(meta ObjectMeta) objectVersion {
	return objectVersion{size: meta.Size, etag: meta.ETag, modified: meta.LastModified}
}

func (v objectVersion) equal(o objectVersion) bool {
	return v.size == o.size && v.etag == o.etag && v.modified.Equal(o.modified)
}

var _ io.ReaderAt = (*ReaderAt)(nil)

// OpenReaderAt opens key of s for reads at any offset, under ctx for every
// read. It reads the first block and pins the version it saw (size, ETag,
// last modification): every later block is asked for with that ETag
// (If-Match on S3) and fails with [ErrObjectChanged] when the object was
// replaced, even by one of the same size. It also reads the last block, so
// over the encryption wrapper the size is authenticated before Size
// returns it. A store without ranged reads fails with
// [ErrRangeUnavailable].
func OpenReaderAt(ctx context.Context, s Storage, key string) (*ReaderAt, error) {
	r, ok := AsRangeReader(s)
	if !ok {
		return nil, ErrRangeUnavailable
	}
	ra := &ReaderAt{ctx: ctx, r: r, key: key, blocks: map[int64][]byte{}}
	first, meta, err := ra.fetch(0)
	switch {
	case errors.Is(err, ErrInvalidRange):
		return ra, nil // an empty object
	case err != nil:
		return nil, err
	}
	ra.version = versionOf(meta)
	if err := ra.keep(0, first); err != nil {
		return nil, err
	}
	if last := (ra.version.size - 1) / ReaderAtBlockSize; last > 0 {
		if _, err := ra.block(last); err != nil {
			return nil, err
		}
	}
	return ra, nil
}

// Size is the object's size.
func (ra *ReaderAt) Size() int64 { return ra.version.size }

// ReadAt implements [io.ReaderAt].
func (ra *ReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset", ErrValidation)
	}
	ra.mu.Lock()
	defer ra.mu.Unlock()
	n := 0
	for n < len(p) && off < ra.version.size {
		data, err := ra.block(off / ReaderAtBlockSize)
		if err != nil {
			return n, err
		}
		c := copy(p[n:], data[off%ReaderAtBlockSize:])
		n += c
		off += int64(c)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// block is block number i, read now unless it is kept.
func (ra *ReaderAt) block(i int64) ([]byte, error) {
	if data, ok := ra.blocks[i]; ok {
		ra.order = append(slices.DeleteFunc(ra.order, func(b int64) bool { return b == i }), i)
		return data, nil
	}
	data, meta, err := ra.fetch(i)
	switch {
	case errors.Is(err, ErrInvalidRange):
		return nil, ErrObjectChanged // shorter than at open
	case err != nil:
		return nil, err
	case !versionOf(meta).equal(ra.version):
		return nil, ErrObjectChanged
	}
	return data, ra.keep(i, data)
}

// fetch reads block number i from the backend, of the pinned version once
// one is.
func (ra *ReaderAt) fetch(i int64) ([]byte, ObjectMeta, error) {
	rc, meta, err := ra.r.GetRange(ra.ctx, ra.key, Range{
		Offset: i * ReaderAtBlockSize, Length: ReaderAtBlockSize, IfMatch: ra.version.etag,
	})
	if err != nil {
		return nil, ObjectMeta{}, err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, ReaderAtBlockSize))
	if err != nil {
		return nil, ObjectMeta{}, err
	}
	return data, meta, nil
}

// keep holds a block read, dropping the least recently used one past
// readerAtBlocks; a block of the wrong size means the object changed.
func (ra *ReaderAt) keep(i int64, data []byte) error {
	if want := min(ReaderAtBlockSize, ra.version.size-i*ReaderAtBlockSize); int64(len(data)) != want {
		return ErrObjectChanged
	}
	ra.blocks[i] = data
	ra.order = append(ra.order, i)
	if len(ra.order) > readerAtBlocks {
		delete(ra.blocks, ra.order[0])
		ra.order = ra.order[1:]
	}
	return nil
}

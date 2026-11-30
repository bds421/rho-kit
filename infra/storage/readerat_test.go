package storage_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/infra/v2/storage"
	"github.com/bds421/rho-kit/infra/v2/storage/membackend"
)

// countingRanges counts the ranged reads its backend serves.
type countingRanges struct {
	*membackend.Backend
	reads int
}

func (c *countingRanges) GetRange(ctx context.Context, key string, r storage.Range) (io.ReadCloser, storage.ObjectMeta, error) {
	c.reads++
	return c.Backend.GetRange(ctx, key, r)
}

// plainOnly hides its backend's ranged reads.
type plainOnly struct{ storage.Storage }

func TestReaderAtReadsAnyOffsetInBlocks(t *testing.T) {
	const size = 3*storage.ReaderAtBlockSize + 123
	body := make([]byte, size)
	for i := range body {
		body[i] = byte(i * 7)
	}
	backend := &countingRanges{Backend: membackend.New()}
	require.NoError(t, backend.Put(t.Context(), "obj", bytes.NewReader(body), storage.ObjectMeta{}))

	ra, err := storage.OpenReaderAt(t.Context(), backend, "obj")
	require.NoError(t, err)
	assert.Equal(t, int64(size), ra.Size())
	assert.Equal(t, 2, backend.reads, "the first and the last block")

	for _, c := range []struct{ off, n int64 }{
		{0, 10}, {storage.ReaderAtBlockSize - 5, 10}, {2*storage.ReaderAtBlockSize - 1, storage.ReaderAtBlockSize + 2}, {size - 3, 3},
	} {
		p := make([]byte, c.n)
		n, err := ra.ReadAt(p, c.off)
		require.NoError(t, err, "at %d", c.off)
		assert.Equal(t, body[c.off:c.off+c.n], p[:n])
	}
	p := make([]byte, 10)
	n, err := ra.ReadAt(p, size-4)
	assert.Equal(t, 4, n)
	assert.ErrorIs(t, err, io.EOF)
	n, err = ra.ReadAt(p, size)
	assert.Zero(t, n)
	assert.ErrorIs(t, err, io.EOF)
	_, err = ra.ReadAt(p, -1)
	assert.ErrorIs(t, err, storage.ErrValidation)

	reads := backend.reads
	_, err = ra.ReadAt(p, 5)
	require.NoError(t, err)
	assert.Equal(t, reads, backend.reads, "a kept block is not read again")
}

func TestReaderAtOfAnEmptyObject(t *testing.T) {
	backend := membackend.New()
	require.NoError(t, backend.Put(t.Context(), "empty", bytes.NewReader(nil), storage.ObjectMeta{}))
	ra, err := storage.OpenReaderAt(t.Context(), backend, "empty")
	require.NoError(t, err)
	assert.Zero(t, ra.Size())
	_, err = ra.ReadAt(make([]byte, 1), 0)
	assert.ErrorIs(t, err, io.EOF)
}

func TestReaderAtNeedsRangedReads(t *testing.T) {
	backend := membackend.New()
	_, err := storage.OpenReaderAt(t.Context(), plainOnly{backend}, "obj")
	assert.ErrorIs(t, err, storage.ErrRangeUnavailable)
	_, err = storage.OpenReaderAt(t.Context(), backend, "missing")
	assert.ErrorIs(t, err, storage.ErrObjectNotFound)
}

// An object replaced after open, by a shorter one or by one of the same
// size, fails the next block's read instead of mixing two versions.
func TestReaderAtNoticesAReplacedObject(t *testing.T) {
	body := make([]byte, 2*storage.ReaderAtBlockSize+1)
	for name, replacement := range map[string][]byte{
		"shorter":   body[:10],
		"same size": bytes.Repeat([]byte{1}, len(body)),
	} {
		t.Run(name, func(t *testing.T) {
			backend := membackend.New()
			require.NoError(t, backend.Put(t.Context(), "obj", bytes.NewReader(body), storage.ObjectMeta{}))
			ra, err := storage.OpenReaderAt(t.Context(), backend, "obj")
			require.NoError(t, err)
			require.NoError(t, backend.Put(t.Context(), "obj", bytes.NewReader(replacement), storage.ObjectMeta{}))
			_, err = ra.ReadAt(make([]byte, 1), storage.ReaderAtBlockSize)
			assert.ErrorIs(t, err, storage.ErrObjectChanged)
			assert.False(t, errors.Is(err, io.EOF))
		})
	}
}

// pinned answers every ranged read with one ETag and records the
// If-Match it was asked with.
type pinned struct {
	*membackend.Backend
	etag    string
	ifMatch []string
}

func (p *pinned) GetRange(ctx context.Context, key string, r storage.Range) (io.ReadCloser, storage.ObjectMeta, error) {
	p.ifMatch = append(p.ifMatch, r.IfMatch)
	rc, meta, err := p.Backend.GetRange(ctx, key, storage.Range{Offset: r.Offset, Length: r.Length})
	meta.ETag = p.etag
	return rc, meta, err
}

// The ETag of the first read is asked for on every later one, and another
// ETag fails the read.
func TestReaderAtPinsTheETag(t *testing.T) {
	backend := &pinned{Backend: membackend.New(), etag: `"v1"`}
	body := make([]byte, 3*storage.ReaderAtBlockSize)
	require.NoError(t, backend.Put(t.Context(), "obj", bytes.NewReader(body), storage.ObjectMeta{}))
	ra, err := storage.OpenReaderAt(t.Context(), backend, "obj")
	require.NoError(t, err)
	assert.Equal(t, []string{"", `"v1"`}, backend.ifMatch)
	backend.etag = `"v2"`
	_, err = ra.ReadAt(make([]byte, 1), storage.ReaderAtBlockSize)
	assert.ErrorIs(t, err, storage.ErrObjectChanged)
}

func TestValidateRange(t *testing.T) {
	assert.NoError(t, storage.ValidateRange(storage.Range{Length: 1}))
	for _, c := range [][2]int64{{-1, 1}, {0, 0}, {5, -1}, {1, 1<<63 - 1}} {
		assert.ErrorIs(t, storage.ValidateRange(storage.Range{Offset: c[0], Length: c[1]}), storage.ErrValidation, "%v", c)
	}
}

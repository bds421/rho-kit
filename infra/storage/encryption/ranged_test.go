package encryption

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/infra/v2/storage"
	"github.com/bds421/rho-kit/infra/v2/storage/localbackend"
	"github.com/bds421/rho-kit/infra/v2/storage/membackend"
)

// readRange reads a range of key through enc.
func readRange(t testing.TB, enc storage.Storage, key string, offset, length int64) ([]byte, storage.ObjectMeta, error) {
	t.Helper()
	rr, ok := storage.AsRangeReader(enc)
	require.True(t, ok, "the encrypted store reads ranges")
	rc, meta, err := rr.GetRange(context.Background(), key, storage.Range{Offset: offset, Length: length})
	if err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	return got, meta, err
}

// boundaryOffsets are offsets around every segment boundary of n bytes.
func boundaryOffsets(n int64) []int64 {
	out := []int64{0, 1}
	for b := int64(firstPlain); b < n+2; b += plainSegment {
		out = append(out, b-1, b, b+1)
	}
	return append(out, n-1, n-2)
}

// Every range around a segment boundary decrypts to that range of the
// plaintext, for objects of every size around the boundaries.
func TestGetRangeAtSegmentBoundaries(t *testing.T) {
	t.Parallel()
	backend := membackend.New()
	enc := New(backend, StaticKey(testKey(t)))
	for _, n := range boundarySizes {
		plaintext := randomBytes(t, n)
		stored(t, enc, backend, "obj", plaintext)
		for _, off := range boundaryOffsets(n) {
			if off < 0 || off >= n {
				continue
			}
			for _, length := range []int64{1, 2, plainSegment - 1, plainSegment, plainSegment + 1, n} {
				got, meta, err := readRange(t, enc, "obj", off, length)
				require.NoError(t, err, "size %d at %d for %d", n, off, length)
				assert.Equal(t, n, meta.Size)
				require.True(t, bytes.Equal(plaintext[off:min(n, off+length)], got), "size %d at %d for %d", n, off, length)
			}
		}
		for _, past := range []int64{n, n + 1, n + SegmentSize} {
			_, _, err := readRange(t, enc, "obj", past, 1)
			assert.ErrorIs(t, err, storage.ErrInvalidRange, "size %d at %d past the end", n, past)
		}
	}
}

// FuzzGetRange: any range of an object of any size decrypts to that
// range of its plaintext.
func FuzzGetRange(f *testing.F) {
	backend := membackend.New()
	enc := New(backend, StaticKey(bytes.Repeat([]byte{7}, keySize)))
	plaintext := make([]byte, fourSegments+plainSegment)
	for i := range plaintext {
		plaintext[i] = byte(i * 31)
	}
	f.Add(uint32(firstPlain+plainSegment), uint32(firstPlain-1), uint32(2))
	f.Add(uint32(fourSegments), uint32(0), uint32(fourSegments))
	f.Add(uint32(0), uint32(0), uint32(1))
	f.Fuzz(func(t *testing.T, size, offset, length uint32) {
		n := int64(size) % int64(len(plaintext)+1)
		key := "fuzz"
		require.NoError(t, enc.Put(t.Context(), key, bytes.NewReader(plaintext[:n]), storage.ObjectMeta{Size: n}))
		off, l := int64(offset)%(n+2*plainSegment), int64(length)%(2*plainSegment)+1
		got, meta, err := readRange(t, enc, key, off, l)
		if off >= n {
			require.ErrorIs(t, err, storage.ErrInvalidRange)
			return
		}
		require.NoError(t, err)
		require.Equal(t, n, meta.Size)
		require.True(t, bytes.Equal(plaintext[off:min(n, off+l)], got))
	})
}

// rangedBytes counts the ciphertext its backend serves to ranged reads.
type rangedBytes struct {
	*membackend.Backend
	served int64
}

func (r *rangedBytes) GetRange(ctx context.Context, key string, rg storage.Range) (io.ReadCloser, storage.ObjectMeta, error) {
	rc, meta, err := r.Backend.GetRange(ctx, key, rg)
	if err == nil {
		r.served += min(rg.Length, meta.Size-rg.Offset)
	}
	return rc, meta, err
}

// A range reads the header and its own segments only.
func TestGetRangeReadsOnlyItsSegments(t *testing.T) {
	t.Parallel()
	backend := &rangedBytes{Backend: membackend.New()}
	enc := New(backend, StaticKey(testKey(t)))
	stored(t, enc, backend, "obj", randomBytes(t, fourSegments))
	_, _, err := readRange(t, enc, "obj", firstPlain+plainSegment+5, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(headerSize+SegmentSize), backend.served)
}

// A ranged read of a truncated, reordered, changed or moved segment
// fails; a range of segments in place returns them.
func TestGetRangeAuthenticatesEverySegment(t *testing.T) {
	t.Parallel()
	backend := membackend.New()
	enc := New(backend, StaticKey(testKey(t)))
	plaintext := randomBytes(t, fourSegments)
	raw := stored(t, enc, backend, "obj", plaintext)
	second := int64(firstPlain + 10) // in segment 1

	swapped := bytes.Clone(raw)
	copy(swapped[SegmentSize:2*SegmentSize], raw[2*SegmentSize:3*SegmentSize])
	copy(swapped[2*SegmentSize:3*SegmentSize], raw[SegmentSize:2*SegmentSize])
	tampered := bytes.Clone(raw)
	tampered[SegmentSize+3] ^= 1
	badHeader := bytes.Clone(raw)
	badHeader[3] ^= 1

	for name, c := range map[string]struct {
		raw    []byte
		offset int64
	}{
		"reordered":                  {swapped, second},
		"changed":                    {tampered, second},
		"header changed":             {badHeader, 0},
		"cut inside the last":        {raw[:len(raw)-1], fourSegments - 5},
		"cut after a segment":        {raw[:2*SegmentSize], firstPlain + plainSegment - 5},
		"cut, read past its new end": {raw[:2*SegmentSize], fourSegments - 5},
		"cut inside the header":      {raw[:headerSize-1], 0},
		"one byte appended":          {append(bytes.Clone(raw), 0), fourSegments - 5},
	} {
		replace(t, backend, "obj", c.raw)
		_, _, err := readRange(t, enc, "obj", c.offset, 5)
		assert.ErrorIs(t, err, ErrInvalidCiphertext, name)
	}

	// The first segment is in place in the reordered object.
	replace(t, backend, "obj", swapped)
	got, _, err := readRange(t, enc, "obj", 5, 10)
	require.NoError(t, err)
	assert.Equal(t, plaintext[5:15], got)

	// Moved to another key, nothing decrypts.
	replace(t, backend, "other", raw)
	_, _, err = readRange(t, enc, "other", 0, 5)
	assert.ErrorIs(t, err, ErrInvalidCiphertext)
	_, _, err = readRange(t, New(backend, StaticKey(testKey(t))), "obj", 0, 5)
	assert.ErrorIs(t, err, ErrInvalidCiphertext, "another key")
}

func TestGetRangeNeedsTheKeyAndARangedBackend(t *testing.T) {
	t.Parallel()
	backend := membackend.New()
	_, _, err := readRange(t, WithoutKey(backend), "obj", 0, 1)
	require.ErrorIs(t, err, ErrNoKey)
	unranged := New(plainBackend{backend}, StaticKey(testKey(t)))
	_, _, err = readRange(t, unranged, "obj", 0, 1)
	require.ErrorIs(t, err, storage.ErrRangeUnavailable)
	_, err = storage.OpenReaderAt(t.Context(), unranged, "obj")
	require.ErrorIs(t, err, storage.ErrRangeUnavailable)
	_, _, err = readRange(t, New(backend, StaticKey(testKey(t))), "missing", 0, 1)
	assert.ErrorIs(t, err, storage.ErrObjectNotFound)
}

// plainBackend hides its backend's ranged reads.
type plainBackend struct{ storage.Storage }

// A zip kept as one encrypted object opens through a ReaderAt, on disk
// and in memory, and its size is authenticated at open.
func TestZipThroughReaderAt(t *testing.T) {
	t.Parallel()
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	files := map[string][]byte{"a.jsonl": randomBytes(t, 3*storage.ReaderAtBlockSize), "b/c.txt": []byte("hello")}
	for name, data := range files {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		require.NoError(t, err)
		_, err = w.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())

	local, err := localbackend.New(t.TempDir())
	require.NoError(t, err)
	for name, backend := range map[string]storage.Storage{"local": local, "memory": membackend.New()} {
		t.Run(name, func(t *testing.T) {
			enc := New(backend, StaticKey(testKey(t)))
			raw := stored(t, enc, backend, "archive.zip", archive.Bytes())
			ra, err := storage.OpenReaderAt(t.Context(), enc, "archive.zip")
			require.NoError(t, err)
			zr, err := zip.NewReader(ra, ra.Size())
			require.NoError(t, err)
			require.Len(t, zr.File, len(files))
			for _, f := range zr.File {
				rc, err := f.Open()
				require.NoError(t, err)
				got, err := io.ReadAll(rc)
				require.NoError(t, err)
				require.NoError(t, rc.Close())
				assert.True(t, bytes.Equal(files[f.Name], got), f.Name)
			}

			replace(t, backend, "archive.zip", raw[:len(raw)-SegmentSize])
			_, err = storage.OpenReaderAt(t.Context(), enc, "archive.zip")
			assert.ErrorIs(t, err, ErrInvalidCiphertext, "a cut-off archive fails at open")
		})
	}
}

// An encrypted object replaced after a ReaderAt opened it, even by the
// same plaintext, fails the next block's read on disk and in memory: its
// header, drawn anew by every Put, names another version.
func TestReaderAtNoticesAReplacedEncryptedObject(t *testing.T) {
	t.Parallel()
	local, err := localbackend.New(t.TempDir())
	require.NoError(t, err)
	plaintext := randomBytes(t, 3*storage.ReaderAtBlockSize)
	for name, backend := range map[string]storage.Storage{"local": local, "memory": membackend.New()} {
		t.Run(name, func(t *testing.T) {
			enc := New(backend, StaticKey(testKey(t)))
			stored(t, enc, backend, "obj", plaintext)
			ra, err := storage.OpenReaderAt(t.Context(), enc, "obj")
			require.NoError(t, err)
			first, meta, err := readRange(t, enc, "obj", 0, 1)
			require.NoError(t, err)
			require.Equal(t, plaintext[:1], first)

			stored(t, enc, backend, "obj", plaintext) // same size, same plaintext
			_, err = ra.ReadAt(make([]byte, 1), storage.ReaderAtBlockSize)
			assert.ErrorIs(t, err, storage.ErrObjectChanged)

			rr, _ := storage.AsRangeReader(enc)
			_, _, err = rr.GetRange(t.Context(), "obj", storage.Range{Length: 1, IfMatch: meta.ETag})
			assert.ErrorIs(t, err, storage.ErrObjectChanged, "If-Match of the version before")
		})
	}
}

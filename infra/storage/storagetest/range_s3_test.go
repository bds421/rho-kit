//go:build integration && s3

package storagetest

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/infra/storage/s3backend/v2"
	"github.com/bds421/rho-kit/infra/v2/storage"
	"github.com/bds421/rho-kit/infra/v2/storage/encryption"
)

// S3 answers a Range with the part and the object's size in
// Content-Range; an offset past the end and any range of an empty object
// fail with ErrInvalidRange, an If-Match of a replaced version with
// ErrObjectChanged; and an encrypted zip kept as one object opens through
// a ReaderAt, which a replacement after open fails.
func TestS3RangedReadsOfAnEncryptedArchive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	backend, err := s3backend.NewContext(ctx, StartSeaweedFS(t, "rho-kit-range"))
	require.NoError(t, err)

	require.NoError(t, backend.Put(ctx, "plain", bytes.NewReader([]byte("0123456789")), storage.ObjectMeta{Size: 10}))
	rc, meta, err := backend.GetRange(ctx, "plain", storage.Range{Offset: 3, Length: 4})
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	require.Equal(t, "3456", string(got))
	require.Equal(t, int64(10), meta.Size)
	_, _, err = backend.GetRange(ctx, "plain", storage.Range{Offset: 10, Length: 1})
	require.ErrorIs(t, err, storage.ErrInvalidRange)
	_, _, err = backend.GetRange(ctx, "missing", storage.Range{Length: 1})
	require.ErrorIs(t, err, storage.ErrObjectNotFound)
	require.NoError(t, backend.Put(ctx, "empty", bytes.NewReader(nil), storage.ObjectMeta{}))
	_, _, err = backend.GetRange(ctx, "empty", storage.Range{Length: 1})
	require.ErrorIs(t, err, storage.ErrInvalidRange, "an empty object has no range")
	empty, err := storage.OpenReaderAt(ctx, backend, "empty")
	require.NoError(t, err)
	require.Zero(t, empty.Size())
	require.NoError(t, backend.Put(ctx, "plain", bytes.NewReader([]byte("9876543210")), storage.ObjectMeta{Size: 10}))
	_, _, err = backend.GetRange(ctx, "plain", storage.Range{Length: 1, IfMatch: meta.ETag})
	require.ErrorIs(t, err, storage.ErrObjectChanged, "If-Match of the replaced version")

	key := make([]byte, 32)
	_, err = rand.Read(key)
	require.NoError(t, err)
	enc := encryption.New(backend, encryption.StaticKey(key))
	payload := make([]byte, 3*storage.ReaderAtBlockSize+5)
	_, err = rand.Read(payload)
	require.NoError(t, err)
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: "export.jsonl", Method: zip.Deflate})
	require.NoError(t, err)
	_, err = w.Write(payload)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	require.NoError(t, enc.Put(ctx, "archive.zip", bytes.NewReader(archive.Bytes()), storage.ObjectMeta{Size: int64(archive.Len())}))

	ra, err := storage.OpenReaderAt(ctx, enc, "archive.zip")
	require.NoError(t, err)
	require.Equal(t, int64(archive.Len()), ra.Size())
	zr, err := zip.NewReader(ra, ra.Size())
	require.NoError(t, err)
	require.Len(t, zr.File, 1)
	f, err := zr.File[0].Open()
	require.NoError(t, err)
	read, err := io.ReadAll(f)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.True(t, bytes.Equal(payload, read))

	// Replaced after open, by the same archive: the next block fails.
	pinned, err := storage.OpenReaderAt(ctx, enc, "archive.zip")
	require.NoError(t, err)
	require.NoError(t, enc.Put(ctx, "archive.zip", bytes.NewReader(archive.Bytes()), storage.ObjectMeta{Size: int64(archive.Len())}))
	_, err = pinned.ReadAt(make([]byte, 1), storage.ReaderAtBlockSize)
	require.ErrorIs(t, err, storage.ErrObjectChanged)

	// The ciphertext cut at a segment: opening the archive fails.
	raw, _, err := backend.Get(ctx, "archive.zip")
	require.NoError(t, err)
	sealed, err := io.ReadAll(raw)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	cut := sealed[:len(sealed)-encryption.SegmentSize]
	require.NoError(t, backend.Put(ctx, "archive.zip", bytes.NewReader(cut), storage.ObjectMeta{Size: int64(len(cut))}))
	_, err = storage.OpenReaderAt(ctx, enc, "archive.zip")
	require.True(t, errors.Is(err, encryption.ErrInvalidCiphertext), "%v", err)
}

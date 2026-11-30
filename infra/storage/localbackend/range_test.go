package localbackend

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/infra/v2/storage"
)

func TestGetRange(t *testing.T) {
	b, err := New(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, b.Put(t.Context(), "dir/k", bytes.NewReader([]byte("0123456789")), storage.ObjectMeta{}))

	rc, meta, err := b.GetRange(t.Context(), "dir/k", storage.Range{Offset: 3, Length: 4})
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, "3456", string(got))
	assert.Equal(t, int64(10), meta.Size)

	rc, _, err = b.GetRange(t.Context(), "dir/k", storage.Range{Offset: 8, Length: 100})
	require.NoError(t, err)
	got, _ = io.ReadAll(rc)
	require.NoError(t, rc.Close())
	assert.Equal(t, "89", string(got))

	_, _, err = b.GetRange(t.Context(), "dir/k", storage.Range{Offset: 10, Length: 1})
	assert.ErrorIs(t, err, storage.ErrInvalidRange)
	_, _, err = b.GetRange(t.Context(), "dir/k", storage.Range{Offset: -1, Length: 1})
	assert.ErrorIs(t, err, storage.ErrValidation)
	_, _, err = b.GetRange(t.Context(), "missing", storage.Range{Offset: 0, Length: 1})
	assert.ErrorIs(t, err, storage.ErrObjectNotFound)
}

// A file replaced by one of the same size and modification time is a
// version of its own: its inode differs, so the ETag does, and a reader
// pinned to the first fails instead of mixing the two.
func TestGetRangeTellsASameSizeSameTimeReplacementApart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no inode: the version is size and modification time")
	}
	dir := t.TempDir()
	b, err := New(dir)
	require.NoError(t, err)
	body := bytes.Repeat([]byte{1}, 3*storage.ReaderAtBlockSize) // the middle block is read after open
	require.NoError(t, b.Put(t.Context(), "k", bytes.NewReader(body), storage.ObjectMeta{}))
	when := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	require.NoError(t, os.Chtimes(filepath.Join(dir, "k"), when, when))

	rc, meta, err := b.GetRange(t.Context(), "k", storage.Range{Length: 1})
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	require.NotEmpty(t, meta.ETag)
	ra, err := storage.OpenReaderAt(t.Context(), b, "k")
	require.NoError(t, err)

	require.NoError(t, b.Put(t.Context(), "k", bytes.NewReader(bytes.Repeat([]byte{2}, len(body))), storage.ObjectMeta{}))
	require.NoError(t, os.Chtimes(filepath.Join(dir, "k"), when, when))

	_, again, err := b.GetRange(t.Context(), "k", storage.Range{Length: 1})
	require.NoError(t, err)
	assert.Equal(t, meta.Size, again.Size)
	assert.True(t, meta.LastModified.Equal(again.LastModified))
	assert.NotEqual(t, meta.ETag, again.ETag)

	_, _, err = b.GetRange(t.Context(), "k", storage.Range{Length: 1, IfMatch: meta.ETag})
	assert.ErrorIs(t, err, storage.ErrObjectChanged)
	_, err = ra.ReadAt(make([]byte, 1), storage.ReaderAtBlockSize)
	assert.ErrorIs(t, err, storage.ErrObjectChanged)
}

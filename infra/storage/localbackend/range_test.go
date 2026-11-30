package localbackend

import (
	"bytes"
	"io"
	"testing"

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

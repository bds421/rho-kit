package membackend

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/infra/v2/storage"
)

func TestGetRange(t *testing.T) {
	b := New()
	require.NoError(t, b.Put(t.Context(), "k", bytes.NewReader([]byte("0123456789")), storage.ObjectMeta{ContentType: "text/plain"}))
	rc, meta, err := b.GetRange(t.Context(), "k", storage.Range{Offset: 3, Length: 4})
	require.NoError(t, err)
	got, _ := io.ReadAll(rc)
	assert.Equal(t, "3456", string(got))
	assert.Equal(t, int64(10), meta.Size)
	assert.Equal(t, "text/plain", meta.ContentType)

	rc, _, err = b.GetRange(t.Context(), "k", storage.Range{Offset: 8, Length: 100})
	require.NoError(t, err)
	got, _ = io.ReadAll(rc)
	assert.Equal(t, "89", string(got))

	_, _, err = b.GetRange(t.Context(), "k", storage.Range{Offset: 10, Length: 1})
	assert.ErrorIs(t, err, storage.ErrInvalidRange)
	_, _, err = b.GetRange(t.Context(), "k", storage.Range{Offset: 0, Length: 0})
	assert.ErrorIs(t, err, storage.ErrValidation)
	_, _, err = b.GetRange(t.Context(), "missing", storage.Range{Offset: 0, Length: 1})
	assert.ErrorIs(t, err, storage.ErrObjectNotFound)
}

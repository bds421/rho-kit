package membackend

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/bds421/rho-kit/infra/v2/storage"
)

var _ storage.RangeReader = (*Backend)(nil)

// GetRange implements [storage.RangeReader]: a copy of the bytes of r. The
// meta's LastModified names the version (the backend keeps no ETag, so an
// IfMatch matches none).
func (b *Backend) GetRange(ctx context.Context, key string, r storage.Range) (io.ReadCloser, storage.ObjectMeta, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	if err := storage.ValidateKey(key); err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	if err := storage.ValidateRange(r); err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	obj, ok := b.objects[key]
	switch {
	case !ok:
		return nil, storage.ObjectMeta{}, fmt.Errorf("membackend: get range: %w", storage.ErrObjectNotFound)
	case r.IfMatch != "" && r.IfMatch != obj.meta.ETag:
		return nil, storage.ObjectMeta{}, storage.ErrObjectChanged
	}
	size := int64(len(obj.data))
	if r.Offset >= size {
		return nil, storage.ObjectMeta{}, storage.ErrInvalidRange
	}
	part := bytes.Clone(obj.data[r.Offset:min(size, r.Offset+r.Length)])
	meta := storage.CloneObjectMeta(obj.meta)
	meta.Size, meta.LastModified = size, obj.modTime
	return io.NopCloser(bytes.NewReader(part)), meta, nil
}

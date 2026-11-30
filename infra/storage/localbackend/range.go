package localbackend

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/bds421/rho-kit/infra/v2/storage"
)

var _ storage.RangeReader = (*Backend)(nil)

// GetRange implements [storage.RangeReader]: it opens the file as [Get]
// does and reads r from it. The meta's LastModified (the file's
// modification time) names the version; files have no ETag, so an IfMatch
// matches none.
func (b *Backend) GetRange(ctx context.Context, key string, r storage.Range) (io.ReadCloser, storage.ObjectMeta, error) {
	if err := storage.ValidateRange(r); err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	if r.IfMatch != "" {
		return nil, storage.ObjectMeta{}, storage.ErrObjectChanged
	}
	rc, _, err := b.Get(ctx, key)
	if err != nil {
		return nil, storage.ObjectMeta{}, err
	}
	f, ok := rc.(*os.File)
	if !ok {
		_ = rc.Close()
		return nil, storage.ObjectMeta{}, errors.New("localbackend: get range: not a file")
	}
	// The open file's own size and time, so they name what is read.
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, storage.ObjectMeta{}, localFileError("stat object", err)
	}
	meta := storage.ObjectMeta{Size: info.Size(), LastModified: info.ModTime()}
	if r.Offset >= meta.Size {
		_ = f.Close()
		return nil, storage.ObjectMeta{}, storage.ErrInvalidRange
	}
	if _, err := f.Seek(r.Offset, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, storage.ObjectMeta{}, localFileError("seek object", err)
	}
	return storage.LimitRange(f, r.Length), meta, nil
}

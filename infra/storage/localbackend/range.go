package localbackend

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"

	"github.com/bds421/rho-kit/infra/v2/storage"
)

var _ storage.RangeReader = (*Backend)(nil)

// GetRange implements [storage.RangeReader]: it opens the file as [Get]
// does and reads r from it. The meta's ETag names the version by the
// file's device, inode, size and modification time (in nanoseconds), so a
// replacement of the same size and time is told apart by its inode; on a
// platform without inodes it is left empty and LastModified alone names
// the version. An IfMatch of another ETag fails with
// [storage.ErrObjectChanged].
func (b *Backend) GetRange(ctx context.Context, key string, r storage.Range) (io.ReadCloser, storage.ObjectMeta, error) {
	if err := storage.ValidateRange(r); err != nil {
		return nil, storage.ObjectMeta{}, err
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
	// The open file's own identity, so it names what is read.
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, storage.ObjectMeta{}, localFileError("stat object", err)
	}
	meta := storage.ObjectMeta{Size: info.Size(), LastModified: info.ModTime(), ETag: fileETag(info)}
	switch {
	case r.IfMatch != "" && r.IfMatch != meta.ETag:
		_ = f.Close()
		return nil, storage.ObjectMeta{}, storage.ErrObjectChanged
	case r.Offset >= meta.Size:
		_ = f.Close()
		return nil, storage.ObjectMeta{}, storage.ErrInvalidRange
	}
	if _, err := f.Seek(r.Offset, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, storage.ObjectMeta{}, localFileError("seek object", err)
	}
	return storage.LimitRange(f, r.Length), meta, nil
}

// fileETag is a quoted digest of the file's device, inode, size and
// modification time; empty where the platform gives no inode.
func fileETag(info os.FileInfo) string {
	dev, ino, ok := fileID(info)
	if !ok {
		return ""
	}
	var id [32]byte
	binary.BigEndian.PutUint64(id[0:], dev)
	binary.BigEndian.PutUint64(id[8:], ino)
	binary.BigEndian.PutUint64(id[16:], uint64(info.Size()))               //nolint:gosec // a size, only its bits are used
	binary.BigEndian.PutUint64(id[24:], uint64(info.ModTime().UnixNano())) //nolint:gosec // a time, only its bits are used
	sum := sha256.Sum256(id[:])
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

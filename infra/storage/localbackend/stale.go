package localbackend

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bds421/rho-kit/core/v2/redact"
)

// tempPrefix starts the basename of every temp file Put and Copy stage before
// the atomic rename. [storage.ValidateKey] rejects key segments with it, so no
// object can carry it.
const tempPrefix = ".tmp-"

// isTempName reports whether a basename is one of the backend's temp files.
func isTempName(name string) bool { return strings.HasPrefix(name, tempPrefix) }

// RemoveStaleTemporaries removes the temp files a crashed Put or Copy left
// behind: regular files anywhere under the root whose basename starts with
// ".tmp-" and whose modification time is older than olderThan. A write in
// progress keeps its temp file's modification time fresh, so pick olderThan
// well above the longest write; live writes are then untouched. Delete does
// not remove such a file and List skips it, so a service that runs this
// backend calls this method periodically (for example from a cron job).
//
// The walk goes through the same [os.Root] as every other method: it never
// follows a symlink, never leaves the root and removes neither directories
// nor objects. A file that vanished meanwhile is not an error. The errors of
// single removals are joined and do not stop the walk; a cancelled ctx stops
// it and is returned. olderThan must be positive.
func (b *Backend) RemoveStaleTemporaries(ctx context.Context, olderThan time.Duration) (int, error) {
	if olderThan <= 0 {
		return 0, fmt.Errorf("localbackend: remove stale temporaries: olderThan must be positive: %w", os.ErrInvalid)
	}
	if err := ctxErr(ctx); err != nil {
		return 0, err
	}
	root, err := b.openRoot()
	if err != nil {
		return 0, redact.WrapError("localbackend: unsafe root", err)
	}
	defer func() { _ = root.Close() }()

	sweep := staleSweep{root: root, cutoff: time.Now().Add(-olderThan)}
	walkErr := walkStale(ctx, root, sweep.visit)
	return sweep.removed, errors.Join(walkErr, errors.Join(sweep.errs...))
}

// walkStale walks the whole root, checking ctx before every entry so a
// cancelled sweep stops with ctx.Err() instead of looking complete.
func walkStale(ctx context.Context, root *os.Root, visit fs.WalkDirFunc) error {
	return fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctxErr(ctx); err != nil {
			return err
		}
		return visit(p, d, walkErr)
	})
}

// staleSweep holds the state of one RemoveStaleTemporaries walk.
type staleSweep struct {
	root    *os.Root
	cutoff  time.Time
	removed int
	errs    []error
}

// visit handles one walk entry. fs.WalkDir does not follow symlinks, and
// only a regular file (d.Type() == 0) with the temp prefix is considered.
func (s *staleSweep) visit(p string, d fs.DirEntry, walkErr error) error {
	if walkErr != nil {
		if errors.Is(walkErr, fs.ErrNotExist) {
			return nil // vanished meanwhile
		}
		if d == nil {
			return localFileError("walk root", walkErr)
		}
		s.errs = append(s.errs, localFileError("walk temporaries", walkErr))
		return nil // the unreadable directory is skipped
	}
	if !d.Type().IsRegular() || !isTempName(d.Name()) {
		return nil
	}
	info, err := d.Info() // an lstat: a symlink swapped in is not followed
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.errs = append(s.errs, localFileError("inspect temporary", err))
		}
		return nil
	}
	if !info.Mode().IsRegular() || !info.ModTime().Before(s.cutoff) {
		return nil
	}
	// Remove unlinks the name; were it swapped for a symlink since the lstat,
	// the link goes, never its target. os.Root refuses a parent that escapes.
	switch err := s.root.Remove(filepath.FromSlash(p)); {
	case err == nil:
		s.removed++
	case errors.Is(err, fs.ErrNotExist), isEscapeError(err):
	default:
		s.errs = append(s.errs, localFileError("remove temporary", err))
	}
	return nil
}

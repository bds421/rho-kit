package localbackend

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/infra/v2/storage"
)

// writeAged writes a file under the backend's root and sets its modification
// time age into the past.
func writeAged(t *testing.T, b *Backend, rel string, age time.Duration) string {
	t.Helper()
	p := filepath.Join(b.root, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
	require.NoError(t, os.WriteFile(p, []byte("x"), 0o600))
	when := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(p, when, when))
	return p
}

func requireGone(t *testing.T, p string) {
	t.Helper()
	_, err := os.Lstat(p)
	require.ErrorIs(t, err, os.ErrNotExist, "%s should be removed", p)
}

func requireKept(t *testing.T, p string) {
	t.Helper()
	_, err := os.Lstat(p)
	require.NoError(t, err, "%s should be kept", p)
}

func TestRemoveStaleTemporaries_RemovesOnlyOldTemps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := newBackend(t)
	require.NoError(t, b.Put(ctx, "a/object.txt", bytes.NewReader([]byte("keep")), storage.ObjectMeta{}))
	object := filepath.Join(b.root, "a", "object.txt")
	when := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(object, when, when))

	oldRoot := writeAged(t, b, ".tmp-old-root", 2*time.Hour)
	oldNested := writeAged(t, b, "a/b/.tmp-old-nested", 2*time.Hour)
	fresh := writeAged(t, b, "a/.tmp-fresh", time.Minute)
	infix := writeAged(t, b, "a/name.tmp-like", 2*time.Hour)
	tempDir := filepath.Join(b.root, ".tmp-dir")
	require.NoError(t, os.Mkdir(tempDir, 0o750))
	require.NoError(t, os.Chtimes(tempDir, when, when))

	removed, err := b.RemoveStaleTemporaries(ctx, time.Hour)
	require.NoError(t, err)
	assert.Equal(t, 2, removed)
	requireGone(t, oldRoot)
	requireGone(t, oldNested)
	requireKept(t, fresh)
	requireKept(t, infix)
	requireKept(t, object)
	requireKept(t, tempDir)

	again, err := b.RemoveStaleTemporaries(ctx, time.Hour)
	require.NoError(t, err)
	assert.Zero(t, again)
}

func TestRemoveStaleTemporaries_RemovesCrashedPut(t *testing.T) {
	t.Parallel()
	b := newBackend(t)
	root, err := b.openRoot()
	require.NoError(t, err)
	dirRoot, err := b.openDestDir(root, "uploads")
	require.NoError(t, err)
	// A Put that died after creating its temp file and before the rename.
	name, f, err := createTempIn(dirRoot)
	require.NoError(t, err)
	_, err = f.WriteString("partial")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, dirRoot.Close())
	require.NoError(t, root.Close())
	p := filepath.Join(b.root, "uploads", name)

	removed, err := b.RemoveStaleTemporaries(context.Background(), time.Hour)
	require.NoError(t, err)
	assert.Zero(t, removed, "a fresh temp is a live write")
	requireKept(t, p)

	when := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(p, when, when))
	removed, err = b.RemoveStaleTemporaries(context.Background(), time.Hour)
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	requireGone(t, p)
}

func TestRemoveStaleTemporaries_DoesNotFollowSymlinks(t *testing.T) {
	t.Parallel()
	b := newBackend(t)
	outside := t.TempDir()
	target := filepath.Join(outside, ".tmp-target")
	require.NoError(t, os.WriteFile(target, []byte("outside"), 0o600))
	when := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(target, when, when))
	link := filepath.Join(b.root, ".tmp-link")
	require.NoError(t, os.Symlink(target, link))
	require.NoError(t, os.Symlink(outside, filepath.Join(b.root, "escape")))

	removed, err := b.RemoveStaleTemporaries(context.Background(), time.Hour)
	require.NoError(t, err)
	assert.Zero(t, removed)
	requireKept(t, target)
	requireKept(t, link)
}

func TestRemoveStaleTemporaries_RejectsNonPositiveAge(t *testing.T) {
	t.Parallel()
	b := newBackend(t)
	for _, age := range []time.Duration{0, -time.Second} {
		_, err := b.RemoveStaleTemporaries(context.Background(), age)
		require.ErrorIs(t, err, os.ErrInvalid)
	}
}

func TestRemoveStaleTemporaries_StopsOnCancelledContext(t *testing.T) {
	t.Parallel()
	b := newBackend(t)
	old := writeAged(t, b, ".tmp-old", 2*time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	removed, err := b.RemoveStaleTemporaries(ctx, time.Hour)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, removed)
	requireKept(t, old)
}

func TestRemoveStaleTemporaries_CancelledDuringWalk(t *testing.T) {
	t.Parallel()
	b := newBackend(t)
	for _, dir := range []string{"a", "b", "c"} {
		writeAged(t, b, dir+"/.tmp-old", 2*time.Hour)
	}
	root, err := b.openRoot()
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	sweep := staleSweep{root: root, cutoff: time.Now().Add(-time.Hour)}
	// The first visited temp cancels; the walk then stops before the next.
	visited := 0
	walkErr := walkStale(ctx, root, func(p string, d fs.DirEntry, err error) error {
		if d != nil && isTempName(d.Name()) {
			visited++
			cancel()
		}
		return sweep.visit(p, d, err)
	})
	require.ErrorIs(t, walkErr, context.Canceled)
	assert.Equal(t, 1, visited)
	assert.Equal(t, 1, sweep.removed)
}

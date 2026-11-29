package cache

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ Taker = (*MemoryCache)(nil)

func TestMemoryCacheTakeReturnsAKeyOnce(t *testing.T) {
	mc := MustNewMemoryCache()
	t.Cleanup(func() { _ = mc.Close() })
	ctx := context.Background()
	require.NoError(t, mc.Set(ctx, "k", []byte("v"), time.Minute))

	var got atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if v, err := mc.Take(ctx, "k"); err == nil && string(v) == "v" {
				got.Add(1)
			}
		})
	}
	wg.Wait()
	assert.Equal(t, int32(1), got.Load())
	_, err := mc.Get(ctx, "k")
	assert.ErrorIs(t, err, ErrCacheMiss)
	_, err = mc.Take(ctx, "k")
	assert.ErrorIs(t, err, ErrCacheMiss)
}

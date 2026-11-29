package cache

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/auth/saml/v2"
	sharedcache "github.com/bds421/rho-kit/data/v2/cache"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	mc := sharedcache.MustNewMemoryCache()
	t.Cleanup(func() { _ = mc.Close() })
	return New(mc, "saml:")
}

func TestStoreTakesARequestOnce(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	want := saml.Request{ID: "_id", Key: "k", IdPEntityID: "https://idp.example.com", Binding: "b", CreatedAt: time.Unix(1, 0).UTC()}
	require.NoError(t, s.Put(ctx, "relay", want, time.Minute))

	var got atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if r, err := s.Take(ctx, "relay"); err == nil {
				assert.Equal(t, want, r)
				got.Add(1)
			}
		})
	}
	wg.Wait()
	assert.Equal(t, int32(1), got.Load())
	_, err := s.Take(ctx, "relay")
	assert.ErrorIs(t, err, saml.ErrRequestNotFound)
	_, err = s.Take(ctx, "")
	assert.ErrorIs(t, err, saml.ErrRequestNotFound)
}

func TestStoreRefusesBadInput(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	assert.Error(t, s.Put(ctx, "relay", saml.Request{}, 0))
	assert.Error(t, s.Put(ctx, "relay", saml.Request{Data: string(make([]byte, maxRequestBytes))}, time.Minute))
	_, err := s.Remember(ctx, "k", 0)
	assert.Error(t, err)
	assert.Panics(t, func() { New(nil, "p") })
}

func TestStoreRemembersOnce(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	first, err := s.Remember(ctx, "a", time.Minute)
	require.NoError(t, err)
	assert.True(t, first)
	first, err = s.Remember(ctx, "a", time.Minute)
	require.NoError(t, err)
	assert.False(t, first)
	require.NoError(t, s.Forget(ctx, "a"))
	first, err = s.Remember(ctx, "a", time.Minute)
	require.NoError(t, err)
	assert.True(t, first)
}

func TestStoreGetLeavesTheRequest(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	require.NoError(t, s.Put(ctx, "relay", saml.Request{ID: "_id"}, time.Minute))
	for range 2 {
		r, err := s.Get(ctx, "relay")
		require.NoError(t, err)
		assert.Equal(t, "_id", r.ID)
	}
	_, err := s.Take(ctx, "relay")
	require.NoError(t, err)
	_, err = s.Get(ctx, "relay")
	assert.ErrorIs(t, err, saml.ErrRequestNotFound)
}

//go:build integration

package sharedlimits

import (
	"context"
	"fmt"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/data/lock/redislock/v2"
	redisrl "github.com/bds421/rho-kit/data/ratelimit/redis/v2"
	mwrl "github.com/bds421/rho-kit/httpx/v2/middleware/ratelimit"
	"github.com/bds421/rho-kit/infra/redis/redistest/v2"
	"github.com/bds421/rho-kit/infra/redis/v2"
)

// clients are two connections to one real Redis, as two instances hold.
func clients(t *testing.T) (goredis.UniversalClient, goredis.UniversalClient) {
	t.Helper()
	url := redistest.Start(t)
	connect := func() goredis.UniversalClient {
		opts, err := goredis.ParseURL(url)
		require.NoError(t, err)
		conn, err := redis.Connect(opts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		return conn.Client()
	}
	t.Cleanup(func() { redistest.FlushDB(t) })
	return connect(), connect()
}

// Real Redis scripts: the bound holds across instances and a release frees it.
func TestSlotsAcrossInstances(t *testing.T) {
	a, b := clients(t)
	key := fmt.Sprintf("person-%d", time.Now().UnixNano())
	first, second := redislock.NewSlots(a, 1), redislock.NewSlots(b, 1)
	ctx := context.Background()

	release, ok, err := first.TryAcquire(ctx, key)
	require.NoError(t, err)
	require.True(t, ok)
	_, ok, err = second.TryAcquire(ctx, key)
	require.NoError(t, err)
	assert.False(t, ok)
	release()
	again, ok, err := second.TryAcquire(ctx, key)
	require.NoError(t, err)
	assert.True(t, ok)
	again()
}

// Two middleware limiters on one Redis admit the limit together.
func TestKeyedLimiterSharedAcrossInstances(t *testing.T) {
	a, b := clients(t)
	prefix := fmt.Sprintf("ratelimit:test-%d", time.Now().UnixNano())
	limiter := func(c goredis.UniversalClient) *mwrl.KeyedLimiter {
		return mwrl.NewKeyedLimiter(2, time.Minute, mwrl.WithKeyedShared(redisrl.New(c, time.Minute, 2, redisrl.WithKeyPrefix(prefix))))
	}
	first, second := limiter(a), limiter(b)
	ctx := context.Background()
	for _, l := range []*mwrl.KeyedLimiter{first, second} {
		ok, _, err := l.Allow(ctx, "key")
		require.NoError(t, err)
		require.True(t, ok)
	}
	ok, _, err := first.Allow(ctx, "key")
	require.NoError(t, err)
	assert.False(t, ok)
}

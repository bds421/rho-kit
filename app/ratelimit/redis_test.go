package ratelimit

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	appredis "github.com/bds421/rho-kit/app/redis/v2"
	"github.com/bds421/rho-kit/app/v2"
)

// initWithRedis initializes the redis module on mr and then each limiter,
// as the Builder does in registration order.
func initWithRedis(t *testing.T, mr *miniredis.Miniredis, limiters ...app.Module) {
	t.Helper()
	redis := appredis.Module(&goredis.Options{Addr: mr.Addr()})
	mc, err := app.TestModuleContext(append([]app.Module{redis}, limiters...)...)
	require.NoError(t, err)
	require.NoError(t, redis.Init(context.Background(), mc))
	t.Cleanup(func() { _ = redis.Stop(context.Background()) })
	for _, l := range limiters {
		require.NoError(t, l.Init(context.Background(), mc))
	}
}

// Two instances of a service, each with its own limiter modules on one
// Redis, admit the limit together: a client gets it once, not once per
// instance.
func TestWithRedisSharesTheLimitAcrossInstances(t *testing.T) {
	mr := miniredis.RunT(t)
	ctx := context.Background()
	first, second := Keyed("logins", 2, time.Minute, WithRedis()), Keyed("logins", 2, time.Minute, WithRedis())
	initWithRedis(t, mr, first)
	initWithRedis(t, mr, second)
	a, b := first.(*keyedModule).limiter, second.(*keyedModule).limiter

	for i, l := range []interface {
		Allow(context.Context, string) (bool, time.Duration, error)
	}{a, b} {
		ok, _, err := l.Allow(ctx, "198.51.100.7")
		require.NoError(t, err)
		assert.True(t, ok, "request %d", i+1)
	}
	ok, retryAfter, err := a.Allow(ctx, "198.51.100.7")
	require.NoError(t, err)
	assert.False(t, ok, "the third request across both instances")
	assert.Positive(t, retryAfter)

	ipFirst, ipSecond := IP(1, time.Minute, WithRedis()), IP(1, time.Minute, WithRedis())
	initWithRedis(t, mr, ipFirst)
	initWithRedis(t, mr, ipSecond)
	ok, _, err = ipFirst.(*ipModule).limiter.Allow(ctx, "203.0.113.9")
	require.NoError(t, err)
	assert.True(t, ok)
	ok, _, err = ipSecond.(*ipModule).limiter.Allow(ctx, "203.0.113.9")
	require.NoError(t, err)
	assert.False(t, ok, "the second request of one address on another instance")
}

// While Redis is down each instance counts alone instead of refusing all.
func TestWithRedisFallsBackToMemory(t *testing.T) {
	mr := miniredis.RunT(t)
	m := Keyed("api", 1, time.Minute, WithRedis())
	initWithRedis(t, mr, m)
	mr.Close()
	l := m.(*keyedModule).limiter
	ok, _, err := l.Allow(context.Background(), "key")
	require.NoError(t, err)
	assert.True(t, ok)
	ok, _, err = l.Allow(context.Background(), "key")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestWithRedisNeedsTheRedisModuleFirst(t *testing.T) {
	m := Keyed("api", 1, time.Minute, WithRedis())
	require.ErrorContains(t, m.Init(context.Background(), newMC(t)), "requires the redis module")
	assert.PanicsWithValue(t, "app/ratelimit: Keyed takes no trusted proxies; its caller picks the key", func() {
		Keyed("api", 1, time.Minute, WithTrustedProxies([]string{"10.0.0.0/8"}))
	})
}

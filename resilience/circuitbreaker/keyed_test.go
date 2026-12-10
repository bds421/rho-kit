package circuitbreaker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errDown = errors.New("down")

func fail(context.Context) error { return errDown }
func pass(context.Context) error { return nil }

func TestKeyed_OpensOnlyTheFailingKey(t *testing.T) {
	k := NewKeyed(2, time.Hour, 10)
	ctx := context.Background()
	for range 2 {
		assert.ErrorIs(t, k.ExecuteCtx(ctx, "a.example", fail), errDown)
	}
	assert.ErrorIs(t, k.ExecuteCtx(ctx, "a.example", pass), ErrCircuitOpen)
	assert.NoError(t, k.ExecuteCtx(ctx, "b.example", pass))
	assert.Equal(t, StateOpen, k.Breaker("a.example").StateValue())
	assert.Same(t, k.Breaker("a.example"), k.Breaker("a.example"))
}

func TestKeyed_KeepsAtMostMaxKeysAndTheOpenOnesFirst(t *testing.T) {
	k := NewKeyed(1, time.Hour, 3)
	ctx := context.Background()
	require.ErrorIs(t, k.ExecuteCtx(ctx, "down", fail), errDown)
	for i := range 10 {
		require.NoError(t, k.ExecuteCtx(ctx, fmt.Sprintf("up-%d", i), pass))
		assert.LessOrEqual(t, k.Len(), 3)
	}
	assert.ErrorIs(t, k.ExecuteCtx(ctx, "down", pass), ErrCircuitOpen, "the open breaker outlived the closed ones")
}

func TestKeyed_DropsAnOpenBreakerWhenAllAreOpen(t *testing.T) {
	k := NewKeyed(1, time.Hour, 2)
	ctx := context.Background()
	for _, key := range []string{"a", "b", "c"} {
		require.ErrorIs(t, k.ExecuteCtx(ctx, key, fail), errDown)
	}
	assert.Equal(t, 2, k.Len())
}

func TestKeyed_SharesTheOptions(t *testing.T) {
	excluded := errors.New("not the dependency's fault")
	k := NewKeyed(1, time.Hour, 2, WithIsExcluded(func(err error) bool { return errors.Is(err, excluded) }))
	ctx := context.Background()
	for range 3 {
		assert.ErrorIs(t, k.ExecuteCtx(ctx, "a", func(context.Context) error { return excluded }), excluded)
	}
	assert.Equal(t, StateClosed, k.Breaker("a").StateValue())
}

func TestNewKeyed_PanicsOnMisuse(t *testing.T) {
	assert.Panics(t, func() { NewKeyed(0, time.Second, 1) })
	assert.Panics(t, func() { NewKeyed(1, time.Second, 0) })
	assert.Panics(t, func() { NewKeyed(1, time.Second, 1, nil) })
}

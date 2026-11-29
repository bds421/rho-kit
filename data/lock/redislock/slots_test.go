package redislock

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredislib "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func slotsOn(t *testing.T, perKey int, opts ...SlotsOption) (*Slots, *Slots, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := func() goredislib.UniversalClient {
		c := goredislib.NewClient(&goredislib.Options{Addr: mr.Addr(), MaxRetries: -1})
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	// Two instances, each with a client of its own, on one Redis.
	return NewSlots(client(), perKey, opts...), NewSlots(client(), perKey, opts...), mr
}

// The bound holds across instances, per key, and a release frees the slot.
func TestSlotsBoundEachKeyAcrossInstances(t *testing.T) {
	a, b, _ := slotsOn(t, 2)
	ctx := context.Background()

	releaseA, ok, err := a.TryAcquire(ctx, "person-1")
	require.NoError(t, err)
	require.True(t, ok)
	releaseB, ok, err := b.TryAcquire(ctx, "person-1")
	require.NoError(t, err)
	require.True(t, ok)
	_, ok, err = a.TryAcquire(ctx, "person-1")
	require.NoError(t, err)
	assert.False(t, ok, "a third holder across both instances")

	other, ok, err := b.TryAcquire(ctx, "person-2")
	require.NoError(t, err)
	assert.True(t, ok, "another key has slots of its own")
	other()

	releaseA()
	releaseA() // a second release does nothing
	again, ok, err := b.TryAcquire(ctx, "person-1")
	require.NoError(t, err)
	assert.True(t, ok, "a released slot is free again")
	again()
	releaseB()
}

// A holder that never releases (its instance died) leaves when its lease
// ends; a held slot renews its lease meanwhile.
func TestSlotsLeaseEndsWithoutRenewal(t *testing.T) {
	a, b, mr := slotsOn(t, 1, WithSlotsLease(time.Second))
	ctx := context.Background()
	// A holder written by an instance that is gone: its lease ends at once.
	_, err := mr.ZAdd("slots:person", 0, "dead-holder")
	require.NoError(t, err)
	release, ok, err := a.TryAcquire(ctx, "person")
	require.NoError(t, err)
	require.True(t, ok, "an ended lease is no holder")
	defer release()

	a.renew("slots:person", "missing") // a lost slot is not taken back
	members, err := mr.ZMembers("slots:person")
	require.NoError(t, err)
	assert.NotContains(t, members, "missing")

	_, ok, err = b.TryAcquire(ctx, "person")
	require.NoError(t, err)
	assert.False(t, ok, "the live holder keeps its slot")

	mr.SetTime(time.Now().Add(time.Hour))
	late, ok, err := b.TryAcquire(ctx, "person")
	require.NoError(t, err)
	require.True(t, ok, "a lease past its end frees the slot")
	late()
}

func TestSlotsRefuseInvalidKeysAndFailures(t *testing.T) {
	a, _, mr := slotsOn(t, 1)
	_, ok, err := a.TryAcquire(context.Background(), "bad\nkey")
	assert.Error(t, err)
	assert.False(t, ok)

	mr.Close()
	_, ok, err = a.TryAcquire(context.Background(), "person")
	assert.Error(t, err, "Redis down is an error, not a refusal")
	assert.False(t, ok)

	assert.Panics(t, func() { NewSlots(nil, 1) })
	assert.Panics(t, func() { NewSlots(goredislib.NewClient(&goredislib.Options{}), 0) })
	assert.Panics(t, func() { WithSlotsLease(time.Millisecond) })
	assert.Panics(t, func() { WithSlotsPrefix("") })
}

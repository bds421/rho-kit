package batchworker

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// queue is due work in memory, claimed with a lease as a table would be.
type queue struct {
	due      []int
	leases   map[int]time.Time
	finished map[int]string
	claimErr error
}

func (q *queue) claim(_ context.Context, _, until time.Time) (int, bool, error) {
	if q.claimErr != nil {
		return 0, false, q.claimErr
	}
	if len(q.due) == 0 {
		return 0, false, nil
	}
	item := q.due[0]
	q.due = q.due[1:]
	q.leases[item] = until
	return item, true, nil
}

func (q *queue) finish(_ context.Context, item int, outcome string, until time.Time) error {
	if !q.leases[item].Equal(until) {
		return ErrLeaseLost
	}
	if outcome == "store fails" {
		return errors.New("store failed")
	}
	q.finished[item] = outcome
	return nil
}

func newQueue(items ...int) *queue {
	return &queue{due: items, leases: map[int]time.Time{}, finished: map[int]string{}}
}

func TestDrainLeased_ClaimsEachAloneUpToTheBatch(t *testing.T) {
	q := newQueue(1, 2, 3)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	lease := Lease{Duration: time.Minute, Batch: 2, Now: func() time.Time { return now }}
	attempt := func(ctx context.Context, item int) string {
		deadline, ok := ctx.Deadline()
		assert.True(t, ok, "the attempt ends with its lease")
		assert.WithinDuration(t, time.Now().Add(time.Minute), deadline, time.Second)
		return "done"
	}
	n, err := DrainLeased(t.Context(), lease, q.claim, attempt, q.finish)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Equal(t, now.Add(time.Minute), q.leases[1])
	assert.Equal(t, map[int]string{1: "done", 2: "done"}, q.finished)

	lease.Batch = 0
	n, err = DrainLeased(t.Context(), lease, q.claim, attempt, q.finish)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "0 drains until none is due")
}

func TestDrainLeased_Errors(t *testing.T) {
	q := newQueue(1, 2, 3)
	lease := Lease{Duration: time.Minute}
	attempt := func(_ context.Context, item int) string {
		switch item {
		case 1:
			q.leases[1] = time.Time{} // another worker took it
		case 2:
			return "store fails"
		}
		return "done"
	}
	n, err := DrainLeased(t.Context(), lease, q.claim, attempt, q.finish)
	assert.Equal(t, 3, n)
	require.EqualError(t, err, "store failed", "a lost lease is no error")
	assert.Equal(t, map[int]string{3: "done"}, q.finished)

	q = newQueue(1)
	q.claimErr = errors.New("database down")
	_, err = DrainLeased(t.Context(), lease, q.claim, attempt, q.finish)
	require.ErrorIs(t, err, q.claimErr)

	_, err = DrainLeased(t.Context(), Lease{}, q.claim, attempt, q.finish)
	require.Error(t, err)
}

func TestWorker_WakeRunsTheNextBatchAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runs := make(chan struct{}, 4)
		w := New("test-wake", time.Hour, func(context.Context) error {
			runs <- struct{}{}
			return nil
		}, WithRegisterer(prometheus.NewRegistry()), WithJitter(0))
		w.Wake()
		w.Wake() // coalesces with the first
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- w.Start(ctx) }()
		synctest.Wait()
		assert.Len(t, runs, 2, "the first batch and one for the coalesced wakes")
		w.Wake()
		synctest.Wait()
		assert.Len(t, runs, 3)
		cancel()
		require.NoError(t, <-done)
	})
}

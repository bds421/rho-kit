package outbox_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/core/v2/id"
	"github.com/bds421/rho-kit/infra/v2/outbox"
)

// scriptedPublisher records the message ids it published, in order, fails
// the message ids in fail, and calls afterPublish after each success.
type scriptedPublisher struct {
	mu           sync.Mutex
	published    []string
	attempts     int
	fail         map[string]bool
	afterPublish func(published int)
}

func (p *scriptedPublisher) Publish(_ context.Context, entry outbox.Entry) error {
	p.mu.Lock()
	p.attempts++
	if p.fail[entry.MessageID] {
		p.mu.Unlock()
		return errors.New("broker refused")
	}
	p.published = append(p.published, entry.MessageID)
	n := len(p.published)
	after := p.afterPublish
	p.mu.Unlock()
	if after != nil {
		after(n)
	}
	return nil
}

func (p *scriptedPublisher) snapshot() (published []string, attempts int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.published...), p.attempts
}

// seed inserts n pending entries msg-0 … msg-(n-1), oldest first, and
// returns their message ids and entry ids in that order.
func seed(t *testing.T, store interface {
	Insert(context.Context, outbox.Entry) error
}, n int) (messageIDs, ids []string) {
	t.Helper()
	base := time.Now().UTC()
	for i := range n {
		e := outbox.Entry{
			ID:          uuid.UUID(id.NewBytes()),
			Topic:       "t",
			RoutingKey:  "rk",
			MessageID:   "msg-" + strconv.Itoa(i),
			MessageType: "test.event",
			Payload:     []byte(`{}`),
			Status:      outbox.StatusPending,
			CreatedAt:   base.Add(time.Duration(i) * time.Microsecond),
		}
		require.NoError(t, store.Insert(t.Context(), e))
		messageIDs = append(messageIDs, e.MessageID)
		ids = append(ids, e.ID.String())
	}
	return messageIDs, ids
}

// startRelay runs relay until the test ends: the returned stop cancels
// the run and waits for Start to return.
func startRelay(t *testing.T, relay *outbox.Relay) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- relay.Start(ctx) }()
	return func() {
		cancel()
		require.NoError(t, <-done)
	}
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// TestRelay_DrainsABacklogWithoutATick pins KIT-25: a poll that claimed a
// full batch polls again at once, so a backlog of several batches drains
// without waiting for the poll interval, and each batch is marked
// published with one store call. The fake clock of the synctest bubble
// does not move: no tick was needed.
func TestRelay_DrainsABacklogWithoutATick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{}
		want, ids := seed(t, store, 45)
		pub := &scriptedPublisher{}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithBatchSize(10),
		)
		start := time.Now()
		stop := startRelay(t, relay)
		defer stop()

		synctest.Wait()
		assert.Zero(t, time.Since(start), "the backlog must drain without a tick")
		published, _ := pub.snapshot()
		assert.Equal(t, want, published, "every entry once, in FIFO order")
		for _, e := range store.snapshot() {
			assert.Equal(t, outbox.StatusPublished, e.Status, e.MessageID)
		}
		marks := store.markCalls()
		require.Len(t, marks, 5, "one MarkPublished per batch")
		for i, batch := range marks {
			assert.Equal(t, ids[i*10:min((i+1)*10, len(ids))], batch)
		}
	})
}

// TestRelay_FullBatchWithoutAPublishWaitsForTheTick: when nothing of a
// full batch went out (the publisher is down) the relay does not run
// through the backlog at once; it waits for the tick as before.
func TestRelay_FullBatchWithoutAPublishWaitsForTheTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{}
		_, _ = seed(t, store, 4)
		pub := &scriptedPublisher{fail: map[string]bool{"msg-0": true, "msg-1": true, "msg-2": true, "msg-3": true}}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithBatchSize(2),
		)
		stop := startRelay(t, relay)
		defer stop()

		synctest.Wait()
		_, attempts := pub.snapshot()
		assert.Equal(t, 2, attempts, "only the first batch is attempted before the tick")
		assert.Empty(t, store.markCalls())
	})
}

// TestRelay_FailureMidBatchKeepsOrderAndMarksOnlyPublished: a failed
// publish in the middle of a batch is recorded for retry at once, the
// entries after it still go out in FIFO order, and the one mark of the
// batch holds exactly the published entries. The failed entry is
// published when its retry is due, after its successors: the relay
// orders first attempts, not retries.
func TestRelay_FailureMidBatchKeepsOrderAndMarksOnlyPublished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{}
		_, ids := seed(t, store, 5)
		pub := &scriptedPublisher{fail: map[string]bool{"msg-2": true}}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithBatchSize(5),
		)
		stop := startRelay(t, relay)
		defer stop()

		synctest.Wait()
		published, _ := pub.snapshot()
		assert.Equal(t, []string{"msg-0", "msg-1", "msg-3", "msg-4"}, published)
		require.Equal(t, [][]string{{ids[0], ids[1], ids[3], ids[4]}}, store.markCalls())
		failed, ok := store.findByID(uuid.MustParse(ids[2]))
		require.True(t, ok)
		assert.Equal(t, outbox.StatusPending, failed.Status, "a failed entry is not marked published")
		assert.Equal(t, 1, failed.Attempts)
		require.NotNil(t, failed.NextRetryAt)

		pub.mu.Lock()
		pub.fail = nil
		pub.mu.Unlock()
		_, ok = store.forceRetryEligible(uuid.MustParse(ids[2]))
		require.True(t, ok)
		relay.Wake()
		synctest.Wait()
		published, _ = pub.snapshot()
		assert.Equal(t, []string{"msg-0", "msg-1", "msg-3", "msg-4", "msg-2"}, published)
		failed, _ = store.findByID(uuid.MustParse(ids[2]))
		assert.Equal(t, outbox.StatusPublished, failed.Status)
	})
}

// TestRelay_ShutdownDuringDrainMarksWhatWasPublished: shutdown in the
// middle of a drain stops before the next entry, marks the entries that
// went out with a fresh context (the run context is cancelled, and the
// store refuses writes on it), and returns only the rest of the batch to
// pending. Nothing is published twice; nothing stays in processing.
func TestRelay_ShutdownDuringDrainMarksWhatWasPublished(t *testing.T) {
	synctest.Test(t, shutdownDuringDrain)
}

func shutdownDuringDrain(t *testing.T) {
	store := &resetterStore{}
	want, ids := seed(t, store, 9)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Shut down right after the fifth publish, the second of batch two.
	pub := &scriptedPublisher{afterPublish: func(n int) {
		if n == 5 {
			cancel()
		}
	}}
	relay := outbox.NewRelay(store, pub, quietLogger(),
		outbox.WithPollInterval(time.Hour),
		outbox.WithBatchSize(3),
	)
	done := make(chan error, 1)
	go func() { done <- relay.Start(ctx) }()
	synctest.Wait()
	require.Error(t, ctx.Err(), "the drain must reach the fifth entry without a tick")
	require.NoError(t, <-done)

	published, _ := pub.snapshot()
	assert.Equal(t, want[:5], published)
	byID := make(map[string]outbox.Status)
	for _, e := range store.fakeStore.snapshot() {
		byID[e.ID.String()] = e.Status
	}
	for _, i := range []int{0, 1, 2, 3, 4} {
		assert.Equal(t, outbox.StatusPublished, byID[ids[i]], want[i])
	}
	for _, i := range []int{5, 6, 7, 8} {
		assert.Equal(t, outbox.StatusPending, byID[ids[i]], want[i])
	}
	calls, reset, ctxLive, _ := store.snapshot()
	assert.Equal(t, 1, calls)
	assert.Equal(t, []string{ids[5]}, reset, "only the unpublished rest of the batch is reset")
	assert.True(t, ctxLive)
	assert.Equal(t, [][]string{{ids[0], ids[1], ids[2]}, {ids[3], ids[4]}}, store.markCalls())
}

// staleOnMarkStore resets one row to pending just before the batch mark,
// as a concurrent stale recovery would while the publish is in flight.
type staleOnMarkStore struct {
	*fakeStore
	staleID string
}

func (s *staleOnMarkStore) MarkPublished(ctx context.Context, ids []string, publishedAt time.Time) (map[string]error, error) {
	s.mu.Lock()
	for i := range s.entries {
		if s.entries[i].ID.String() == s.staleID {
			s.entries[i] = withStatus(s.entries[i], outbox.StatusPending)
		}
	}
	s.mu.Unlock()
	return s.fakeStore.MarkPublished(ctx, ids, publishedAt)
}

// TestRelay_StaleRowAmongPublishedIsReportedPerRow pins KIT-24's per-row
// fence: a row of the batch that a stale recovery took back is reported
// lost and left pending, the other rows are marked, and only they count
// as published.
func TestRelay_StaleRowAmongPublishedIsReportedPerRow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &fakeStore{}
		_, ids := seed(t, inner, 3)
		store := &staleOnMarkStore{fakeStore: inner, staleID: ids[1]}
		logs := &syncBuffer{}
		reg := prometheus.NewRegistry()
		relay := outbox.NewRelay(store, &scriptedPublisher{}, slog.New(slog.NewTextHandler(logs, nil)),
			outbox.WithPollInterval(time.Hour),
			outbox.WithBatchSize(10),
			outbox.WithMetrics(outbox.NewMetrics(outbox.WithRegisterer(reg))),
		)
		stop := startRelay(t, relay)
		synctest.Wait()

		require.Len(t, inner.markCalls(), 1)
		status := make(map[string]outbox.Status)
		for _, e := range inner.snapshot() {
			status[e.ID.String()] = e.Status
		}
		assert.Equal(t, outbox.StatusPublished, status[ids[0]])
		assert.Equal(t, outbox.StatusPending, status[ids[1]])
		assert.Equal(t, outbox.StatusPublished, status[ids[2]])
		assert.Contains(t, logs.String(), "mark published lost row")
		assert.InDelta(t, 2, counterValue(t, reg, "outbox_published_total"), 0)
		stop()
	})
}

func counterValue(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() == name {
			var sum float64
			for _, m := range f.GetMetric() {
				sum += m.GetCounter().GetValue()
			}
			return sum
		}
	}
	t.Fatalf("metric %s not found", name)
	return 0
}

// TestRelay_FailedMarkDoesNotDrain: when the batch mark fails, the relay
// does not poll again at once. Draining on would publish the whole
// backlog unmarked, and stale recovery would then publish all of it again.
func TestRelay_FailedMarkDoesNotDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{markPublishedErr: errors.New("permission denied")}
		_, _ = seed(t, store, 4)
		pub := &scriptedPublisher{}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithBatchSize(2),
		)
		stop := startRelay(t, relay)
		defer stop()

		synctest.Wait()
		_, attempts := pub.snapshot()
		assert.Equal(t, 2, attempts, "only the first batch is published before the tick")
	})
}

// gatePublisher blocks the publish of one message id until gate closes.
type gatePublisher struct {
	scriptedPublisher
	blockID string
	gate    chan struct{}
}

func (p *gatePublisher) Publish(ctx context.Context, entry outbox.Entry) error {
	if entry.MessageID == p.blockID {
		<-p.gate
	}
	return p.scriptedPublisher.Publish(ctx, entry)
}

// TestRelay_PublishedEntryStaysHeartbeatedUntilTheMark: an entry that went
// out waits for the batch's mark. While a later entry of the batch blocks
// for longer than the stale window, the heartbeat must keep the published
// one claimed, or a stale recovery returns it to pending and it is
// published twice.
func TestRelay_PublishedEntryStaysHeartbeatedUntilTheMark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{}
		_, ids := seed(t, store, 2)
		pub := &gatePublisher{blockID: "msg-1", gate: make(chan struct{})}
		const stale = 300 * time.Millisecond
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithStaleDuration(stale),
			outbox.WithoutPublishTimeout(),
		)
		stop := startRelay(t, relay)
		defer stop()

		synctest.Wait()
		time.Sleep(4 * stale) // fake time: msg-1 blocks past the stale window
		reset, err := store.ResetStaleProcessing(t.Context(), stale)
		require.NoError(t, err)
		assert.Zero(t, reset, "published but unmarked msg-0 must still be heartbeated")

		close(pub.gate)
		synctest.Wait()
		published, _ := pub.snapshot()
		assert.Equal(t, []string{"msg-0", "msg-1"}, published, "each once")
		for _, i := range []int{0, 1} {
			e, ok := store.findByID(uuid.MustParse(ids[i]))
			require.True(t, ok)
			assert.Equal(t, outbox.StatusPublished, e.Status)
		}
	})
}

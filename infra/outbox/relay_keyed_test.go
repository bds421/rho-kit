package outbox_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/core/v2/id"
	"github.com/bds421/rho-kit/infra/v2/outbox"
)

// byRoutingKey is the publish key of the tests: the entry's routing key.
func byRoutingKey(e outbox.Entry) string { return e.RoutingKey }

// seedKeyed inserts one pending entry per element of keys, in that order,
// with the routing key and message id "<key>-<n>" (n counts per key), and
// returns the entry id of each message id.
func seedKeyed(t *testing.T, store interface {
	Insert(context.Context, outbox.Entry) error
}, keys ...string) map[string]string {
	t.Helper()
	ids := make(map[string]string, len(keys))
	count := make(map[string]int)
	base := time.Now().UTC()
	for i, k := range keys {
		e := outbox.Entry{
			ID:          uuid.UUID(id.NewBytes()),
			Topic:       "t",
			RoutingKey:  k,
			MessageID:   k + "-" + strconv.Itoa(count[k]),
			MessageType: "test.event",
			Payload:     []byte(`{}`),
			Status:      outbox.StatusPending,
			CreatedAt:   base.Add(time.Duration(i) * time.Microsecond),
		}
		count[k]++
		require.NoError(t, store.Insert(t.Context(), e))
		ids[e.MessageID] = e.ID.String()
	}
	return ids
}

// keyOrder returns the published message ids of key, in publish order.
func keyOrder(published []string, key string) []string {
	var out []string
	for _, m := range published {
		if strings.HasPrefix(m, key+"-") {
			out = append(out, m)
		}
	}
	return out
}

func TestWithPublishKey_PanicsOnNilAndWithoutResetter(t *testing.T) {
	assert.Panics(t, func() { outbox.WithPublishKey(nil) })
	assert.PanicsWithValue(t, "outbox: WithPublishKey requires a store that implements PendingResetter", func() {
		outbox.NewRelay(&fakeStore{}, &scriptedPublisher{}, quietLogger(), outbox.WithPublishKey(byRoutingKey))
	})
}

// TestRelay_PublishKeyKeepsOrderPerKey drains many keys over many batches
// on several workers: every entry goes out once, and each key's entries go
// out in their order, never two of one key at once.
func TestRelay_PublishKeyKeepsOrderPerKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const keyCount, perKey = 40, 25
		keys := make([]string, 0, keyCount*perKey)
		for i := range keyCount * perKey {
			keys = append(keys, "k"+strconv.Itoa(i%keyCount))
		}
		store := &resetterStore{}
		seedKeyed(t, store, keys...)
		pub := &perKeyPublisher{inFlight: make(map[string]int)}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithBatchSize(64),
			outbox.WithMaxConcurrentPublishes(8),
			outbox.WithPublishKey(byRoutingKey),
		)
		stop := startRelay(t, relay)
		defer stop()

		// Fake time: long enough for every 1 ms publish; then all is idle.
		time.Sleep(time.Minute)
		synctest.Wait()
		published, _ := pub.snapshot()
		require.Len(t, published, keyCount*perKey)
		for k := range keyCount {
			key := "k" + strconv.Itoa(k)
			want := make([]string, perKey)
			for n := range perKey {
				want[n] = key + "-" + strconv.Itoa(n)
			}
			assert.Equal(t, want, keyOrder(published, key))
		}
		assert.False(t, pub.overlapped.Load(), "two entries of one key were in flight at once")
		assert.Greater(t, pub.maxInFlight.Load(), int64(1), "keys must go out at once")
	})
}

// perKeyPublisher records publishes and notes whether two entries of one key
// were ever in flight together.
type perKeyPublisher struct {
	scriptedPublisher
	mu          sync.Mutex
	inFlight    map[string]int
	total       int64
	overlapped  atomic.Bool
	maxInFlight atomic.Int64
}

func (p *perKeyPublisher) Publish(ctx context.Context, entry outbox.Entry) error {
	p.mu.Lock()
	p.inFlight[entry.RoutingKey]++
	if p.inFlight[entry.RoutingKey] > 1 {
		p.overlapped.Store(true)
	}
	p.total++
	if p.total > p.maxInFlight.Load() {
		p.maxInFlight.Store(p.total)
	}
	p.mu.Unlock()
	// Yield so other workers enter while this one is in flight.
	time.Sleep(time.Millisecond) // fake time inside the synctest bubble
	err := p.scriptedPublisher.Publish(ctx, entry)
	p.mu.Lock()
	p.inFlight[entry.RoutingKey]--
	p.total--
	p.mu.Unlock()
	return err
}

// TestRelay_PublishKeyRunsKeysAtOnce: two keys go out at once. Each key's
// first publish blocks until the other key's has started, so a relay that
// published one key after the other would stop at one entered publish.
func TestRelay_PublishKeyRunsKeysAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &resetterStore{}
		seedKeyed(t, store, "a", "a", "b", "b")
		pub := &rendezvousPublisher{both: make(chan struct{}), release: make(chan struct{})}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithMaxConcurrentPublishes(2),
			outbox.WithPublishKey(byRoutingKey),
		)
		stop := startRelay(t, relay)
		defer stop()

		synctest.Wait()
		assert.Equal(t, int64(2), pub.entered.Load(), "both keys must be in flight together")
		close(pub.release)
		synctest.Wait()
		published, _ := pub.snapshot()
		assert.Equal(t, []string{"a-0", "a-1"}, keyOrder(published, "a"))
		assert.Equal(t, []string{"b-0", "b-1"}, keyOrder(published, "b"))
	})
}

// rendezvousPublisher holds the first publish of each key until two
// publishes have entered and the test releases them.
type rendezvousPublisher struct {
	scriptedPublisher
	entered atomic.Int64
	both    chan struct{}
	release chan struct{}
}

func (p *rendezvousPublisher) Publish(ctx context.Context, entry outbox.Entry) error {
	if entry.MessageID == "a-0" || entry.MessageID == "b-0" {
		if p.entered.Add(1) == 2 {
			close(p.both)
		}
		<-p.both
		<-p.release
	}
	return p.scriptedPublisher.Publish(ctx, entry)
}

// TestRelay_PublishKeyFailureHoldsBackOnlyItsKey: a failed entry holds back
// the rest of its key, due with the failed entry's retry, while the other
// key goes on. The held entries go out after the retry, in order.
func TestRelay_PublishKeyFailureHoldsBackOnlyItsKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &resetterStore{}
		ids := seedKeyed(t, store, "a", "a", "a", "b", "b")
		pub := &scriptedPublisher{fail: map[string]bool{"a-1": true}}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithMaxConcurrentPublishes(2),
			outbox.WithPublishKey(byRoutingKey),
		)
		stop := startRelay(t, relay)
		defer stop()

		synctest.Wait()
		published, _ := pub.snapshot()
		assert.Equal(t, []string{"a-0"}, keyOrder(published, "a"))
		assert.Equal(t, []string{"b-0", "b-1"}, keyOrder(published, "b"))
		failed, _ := store.findByID(uuid.MustParse(ids["a-1"]))
		held, _ := store.findByID(uuid.MustParse(ids["a-2"]))
		assert.Equal(t, outbox.StatusPending, held.Status)
		assert.Zero(t, held.Attempts, "a held-back entry was not attempted")
		require.NotNil(t, failed.NextRetryAt)
		require.NotNil(t, held.NextRetryAt)
		assert.True(t, held.NextRetryAt.Equal(*failed.NextRetryAt), "held back until the failed entry retries")

		pub.mu.Lock()
		pub.fail = nil
		pub.mu.Unlock()
		time.Sleep(time.Until(*failed.NextRetryAt) + time.Millisecond) // fake time
		relay.Wake()
		synctest.Wait()
		published, _ = pub.snapshot()
		assert.Equal(t, []string{"a-0", "a-1", "a-2"}, keyOrder(published, "a"))
	})
}

// TestRelay_PublishKeyHoldsAcrossBatches: the next batch claims a later
// entry of a held key before the failed entry is due. It is held back too,
// so the key's order holds across batches.
func TestRelay_PublishKeyHoldsAcrossBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &resetterStore{}
		ids := seedKeyed(t, store, "a", "a", "b", "a", "b", "b")
		pub := &scriptedPublisher{fail: map[string]bool{"a-0": true}}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithBatchSize(3),
			outbox.WithMaxConcurrentPublishes(2),
			outbox.WithPublishKey(byRoutingKey),
		)
		stop := startRelay(t, relay)
		defer stop()

		// Batch one: a-0 fails, a-1 is held, b-0 goes out; the full batch
		// drains on. Batch two: a-2 is held by the key's hold.
		synctest.Wait()
		published, _ := pub.snapshot()
		assert.Empty(t, keyOrder(published, "a"))
		assert.Equal(t, []string{"b-0", "b-1", "b-2"}, keyOrder(published, "b"))
		failed, _ := store.findByID(uuid.MustParse(ids["a-0"]))
		require.NotNil(t, failed.NextRetryAt)
		for _, m := range []string{"a-1", "a-2"} {
			e, _ := store.findByID(uuid.MustParse(ids[m]))
			assert.Equal(t, outbox.StatusPending, e.Status, m)
			require.NotNil(t, e.NextRetryAt, m)
			assert.True(t, e.NextRetryAt.Equal(*failed.NextRetryAt), m)
		}

		pub.mu.Lock()
		pub.fail = nil
		pub.mu.Unlock()
		time.Sleep(time.Until(*failed.NextRetryAt) + time.Millisecond) // fake time
		relay.Wake()
		synctest.Wait()
		published, _ = pub.snapshot()
		assert.Equal(t, []string{"a-0", "a-1", "a-2"}, keyOrder(published, "a"))
	})
}

// TestRelay_PublishKeyPermanentFailureHoldsOnlyTheBatch: an entry that
// fails for good holds back the rest of its key only for this batch; they
// are due at once and go out on the next poll.
func TestRelay_PublishKeyPermanentFailureHoldsOnlyTheBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &resetterStore{}
		ids := seedKeyed(t, store, "a", "a")
		pub := &scriptedPublisher{fail: map[string]bool{"a-0": true}}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithMaxAttempts(1),
			outbox.WithPublishKey(byRoutingKey),
		)
		stop := startRelay(t, relay)
		defer stop()

		synctest.Wait()
		held, _ := store.findByID(uuid.MustParse(ids["a-1"]))
		assert.Equal(t, outbox.StatusPending, held.Status)
		assert.Nil(t, held.NextRetryAt, "due at once")
		relay.Wake()
		synctest.Wait()
		published, _ := pub.snapshot()
		assert.Equal(t, []string{"a-1"}, published)
	})
}

// TestRelay_PublishKeyShutdownMidBatch: shutdown while keys are in flight
// marks what went out and returns the rest to pending, with nothing
// published twice. b-0 fails as the shutdown ends its publish: the rest of
// key b stays due no earlier than b-0's retry, so the relay started next
// publishes b-0 before b-1.
func TestRelay_PublishKeyShutdownMidBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &resetterStore{}
		ids := seedKeyed(t, store, "a", "a", "b", "b", "c")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pub := &shutdownPublisher{cancel: cancel, bEntered: make(chan struct{})}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithMaxConcurrentPublishes(2),
			outbox.WithPublishKey(byRoutingKey),
		)
		done := make(chan error, 1)
		go func() { done <- relay.Start(ctx) }()
		synctest.Wait()
		require.NoError(t, <-done)

		published, _ := pub.snapshot()
		assert.Equal(t, []string{"a-0"}, published)
		for m, entryID := range ids {
			e, _ := store.findByID(uuid.MustParse(entryID))
			if m == "a-0" {
				assert.Equal(t, outbox.StatusPublished, e.Status, m)
				continue
			}
			assert.Equal(t, outbox.StatusPending, e.Status, m)
			if m == "b-1" {
				require.NotNil(t, e.NextRetryAt, m)
				assert.True(t, e.NextRetryAt.After(time.Now()), "b-1 waits for b-0's retry")
				continue
			}
			assert.Nil(t, e.NextRetryAt, m)
		}

		next := &scriptedPublisher{}
		restarted := outbox.NewRelay(store, next, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithMaxConcurrentPublishes(2),
			outbox.WithPublishKey(byRoutingKey),
		)
		stop := startRelay(t, restarted)
		defer stop()
		synctest.Wait()
		published, _ = next.snapshot()
		assert.ElementsMatch(t, []string{"a-1", "b-0", "c-0"}, published)
		held, _ := store.findByID(uuid.MustParse(ids["b-1"]))
		time.Sleep(time.Until(*held.NextRetryAt) + time.Millisecond) // fake time
		restarted.Wake()
		synctest.Wait()
		published, _ = next.snapshot()
		assert.Equal(t, []string{"b-0", "b-1"}, keyOrder(published, "b"))
	})
}

// shutdownPublisher publishes a-0 once b-0 is in flight on the other
// worker, then shuts the relay down; b-0 ends with the shutdown.
type shutdownPublisher struct {
	scriptedPublisher
	cancel   context.CancelFunc
	bEntered chan struct{}
}

func (p *shutdownPublisher) Publish(ctx context.Context, entry outbox.Entry) error {
	switch entry.MessageID {
	case "a-0":
		<-p.bEntered
		err := p.scriptedPublisher.Publish(ctx, entry)
		p.cancel()
		return err
	case "b-0":
		close(p.bEntered)
		<-ctx.Done()
		return errors.Join(errors.New("broker gone"), ctx.Err())
	}
	return p.scriptedPublisher.Publish(ctx, entry)
}

// incrementFailsOnce fails the first IncrementAttempts with a transient
// error, as a database blip would, leaving the row claimed.
type incrementFailsOnce struct {
	*resetterStore
	failed bool
}

func (s *incrementFailsOnce) IncrementAttempts(ctx context.Context, id string, lastError string, nextRetryAt time.Time) error {
	if !s.failed {
		s.failed = true
		return errors.New("connection reset")
	}
	return s.resetterStore.IncrementAttempts(ctx, id, lastError, nextRetryAt)
}

// TestRelay_PublishKeyHoldsUntilStaleRecoveryAfterAFailedRetryWrite: when
// the failed entry's retry could not be recorded, it stays claimed until
// stale recovery returns it. The rest of its key is held until then, not
// only for the first backoff, so a-1 never overtakes a-0.
func TestRelay_PublishKeyHoldsUntilStaleRecoveryAfterAFailedRetryWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &resetterStore{}
		seedKeyed(t, inner, "a", "a")
		store := &incrementFailsOnce{resetterStore: inner}
		pub := &scriptedPublisher{fail: map[string]bool{"a-0": true}}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(100*time.Millisecond),
			outbox.WithStaleDuration(10*time.Second),
			outbox.WithoutPublishTimeout(),
			outbox.WithPublishKey(byRoutingKey),
		)
		stop := startRelay(t, relay)
		defer stop()

		synctest.Wait()
		pub.mu.Lock()
		pub.fail = nil
		pub.mu.Unlock()

		time.Sleep(5 * time.Second) // fake time: well past the first backoff
		published, _ := pub.snapshot()
		assert.Empty(t, published, "a-1 must wait for a-0, which waits for stale recovery")

		time.Sleep(20 * time.Second) // fake time: past stale recovery
		published, _ = pub.snapshot()
		assert.Equal(t, []string{"a-0", "a-1"}, published)
	})
}

package outbox_test

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/infra/v2/outbox"
)

// timedPublisher takes a fake-time duration per publish, blocks the message
// ids in block until gate closes or ctx ends (they then count as sent),
// fails each message id in failOnce on its first attempt, and records the
// most publishes it saw at once.
type timedPublisher struct {
	scriptedPublisher
	took     func(outbox.Entry) time.Duration
	block    map[string]bool
	gate     chan struct{}
	failOnce map[string]bool

	mu          sync.Mutex
	inFlight    int
	maxInFlight int
	failed      map[string]bool
}

func (p *timedPublisher) Publish(ctx context.Context, entry outbox.Entry) error {
	p.mu.Lock()
	p.inFlight++
	p.maxInFlight = max(p.maxInFlight, p.inFlight)
	fail := p.failOnce[entry.MessageID] && !p.failed[entry.MessageID]
	if fail {
		if p.failed == nil {
			p.failed = make(map[string]bool)
		}
		p.failed[entry.MessageID] = true
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.inFlight--
		p.mu.Unlock()
	}()

	if p.block[entry.MessageID] {
		select {
		case <-p.gate:
		case <-ctx.Done():
		}
	}
	if p.took != nil {
		time.Sleep(p.took(entry)) // fake time inside the synctest bubble
	}
	if fail {
		return errors.New("broker refused")
	}
	return p.scriptedPublisher.Publish(ctx, entry)
}

func (p *timedPublisher) most() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.maxInFlight
}

// othersThan returns the published message ids not of key.
func othersThan(published []string, key string) []string {
	var out []string
	for _, m := range published {
		if len(keyOrder([]string{m}, key)) == 0 {
			out = append(out, m)
		}
	}
	return out
}

// TestRelay_PublishKeySlowKeyDoesNotHoldBackOthers: one key's publish
// blocks. The relay goes on claiming and publishing the other keys, three
// of them at once beside the blocked one, and marks them, instead of
// waiting for the slow key to finish its batch.
func TestRelay_PublishKeySlowKeyDoesNotHoldBackOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := []string{"slow", "slow", "slow"}
		for i := range 60 {
			keys = append(keys, "k"+strconv.Itoa(i%12))
		}
		store := &resetterStore{}
		ids := seedKeyed(t, store, keys...)
		pub := &timedPublisher{
			took:  func(outbox.Entry) time.Duration { return 33 * time.Millisecond },
			block: map[string]bool{"slow-0": true},
			gate:  make(chan struct{}),
		}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithBatchSize(10),
			outbox.WithMaxConcurrentPublishes(4),
			outbox.WithPublishKey(byRoutingKey),
		)
		stop := startRelay(t, relay)
		defer stop()

		time.Sleep(10 * time.Second) // fake time; slow-0 blocks throughout
		published, _ := pub.snapshot()
		assert.Len(t, othersThan(published, "slow"), 60, "every other key went out")
		assert.Empty(t, keyOrder(published, "slow"))
		assert.Equal(t, 4, pub.most(), "the blocked key and three others at once")
		for m, entryID := range ids {
			if m[:4] == "slow" {
				continue
			}
			e, _ := store.findByID(uuid.MustParse(entryID))
			assert.Equal(t, outbox.StatusPublished, e.Status, m)
		}

		close(pub.gate)
		time.Sleep(time.Second)
		published, _ = pub.snapshot()
		assert.Equal(t, []string{"slow-0", "slow-1", "slow-2"}, keyOrder(published, "slow"))
	})
}

// TestRelay_PublishKeyKeepsOrderAcrossRollingClaims: keys of different
// speeds over many small claims, one entry failing once: each key goes out
// in its order, its later entries joining its run or waiting for its retry.
func TestRelay_PublishKeyKeepsOrderAcrossRollingClaims(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const keyCount, perKey = 6, 20
		var keys []string
		for i := range keyCount * perKey {
			keys = append(keys, "k"+strconv.Itoa((i*7)%keyCount))
		}
		store := &resetterStore{}
		seedKeyed(t, store, keys...)
		pub := &timedPublisher{
			took: func(e outbox.Entry) time.Duration {
				n, _ := strconv.Atoi(e.RoutingKey[1:])
				return time.Duration(1+n*n) * time.Millisecond
			},
			failOnce: map[string]bool{"k2-3": true},
		}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(100*time.Millisecond),
			outbox.WithBatchSize(8),
			outbox.WithMaxConcurrentPublishes(3),
			outbox.WithPublishKey(byRoutingKey),
		)
		stop := startRelay(t, relay)
		defer stop()

		time.Sleep(time.Minute) // fake time: past k2-3's retry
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
		for _, e := range store.fakeStore.snapshot() {
			assert.Equal(t, outbox.StatusPublished, e.Status, e.MessageID)
		}
	})
}

// TestRelay_PublishKeyShutdownWithRunsInFlight: shutdown while two runs
// are in flight, one of them extended by a later claim. What went out is
// marked, the entry still queued in a run and the unclaimed one are pending
// and due at once, and nothing is published twice.
func TestRelay_PublishKeyShutdownWithRunsInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &resetterStore{}
		ids := seedKeyed(t, store, "a", "b", "a", "b", "a", "b", "c")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pub := &timedPublisher{block: map[string]bool{"a-1": true, "b-2": true}, gate: make(chan struct{})}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithBatchSize(4),
			outbox.WithMaxConcurrentPublishes(2),
			outbox.WithPublishKey(byRoutingKey),
		)
		done := make(chan error, 1)
		go func() { done <- relay.Start(ctx) }()
		// Claim one: a-0 b-0 a-1 b-1. Key b ends, a blocks on a-1, so the
		// second claim takes a-2, queued behind a-1, and b-2, which blocks.
		synctest.Wait()
		cancel()
		require.NoError(t, <-done)

		published, _ := pub.snapshot()
		assert.ElementsMatch(t, []string{"a-0", "a-1", "b-0", "b-1", "b-2"}, published)
		_, reset, _, _ := store.snapshot()
		assert.Contains(t, reset, ids["a-2"], "a-2 was claimed into a's run")
		for m, entryID := range ids {
			e, _ := store.findByID(uuid.MustParse(entryID))
			if m == "a-2" || m == "c-0" {
				assert.Equal(t, outbox.StatusPending, e.Status, m)
				assert.Nil(t, e.NextRetryAt, m)
				continue
			}
			assert.Equal(t, outbox.StatusPublished, e.Status, m)
		}
	})
}

// TestRelay_PublishKeyFailedMarkStopsClaims: when marks fail, the rolling
// claim stops claiming until the next tick instead of publishing the whole
// backlog unmarked, which stale recovery would then publish again.
func TestRelay_PublishKeyFailedMarkStopsClaims(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &resetterStore{}
		store.markPublishedErr = errors.New("permission denied")
		var keys []string
		for i := range 40 {
			keys = append(keys, "k"+strconv.Itoa(i))
		}
		seedKeyed(t, store, keys...)
		pub := &timedPublisher{took: func(outbox.Entry) time.Duration { return 10 * time.Millisecond }}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithBatchSize(4),
			outbox.WithMaxConcurrentPublishes(4),
			outbox.WithPublishKey(byRoutingKey),
		)
		stop := startRelay(t, relay)
		defer stop()

		time.Sleep(time.Minute) // fake time, short of the tick
		published, _ := pub.snapshot()
		assert.NotEmpty(t, published)
		assert.LessOrEqual(t, len(published), 8, "at most the claims made before the first mark failed")
	})
}

package outbox_test

import (
	"context"
	"errors"
	"strconv"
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

// TestRelay_PublishKeyShutdownWithRunsInFlight: shutdown while runs are in
// flight, a's extended by a later claim. b-1 waits until a-1 has started,
// so a-0 has gone out by the time key b ends and the relay claims again.
// Whatever the claims took: what went out is marked, everything else is
// pending and due at once (a-2, if claimed, was reset: a claimed row left
// alone would still be processing), and nothing went out twice.
func TestRelay_PublishKeyShutdownWithRunsInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &resetterStore{}
		ids := seedKeyed(t, store, "a", "b", "a", "b", "a", "b", "c")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pub := &inFlightPublisher{aEntered: make(chan struct{})}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithBatchSize(4),
			outbox.WithMaxConcurrentPublishes(2),
			outbox.WithPublishKey(byRoutingKey),
		)
		done := make(chan error, 1)
		go func() { done <- relay.Start(ctx) }()
		synctest.Wait()
		cancel()
		require.NoError(t, <-done)

		published, _ := pub.snapshot()
		seen := make(map[string]bool)
		for _, m := range published {
			assert.False(t, seen[m], "%s went out twice", m)
			seen[m] = true
		}
		assert.Subset(t, published, []string{"a-0", "a-1", "b-0", "b-1"})
		for m, entryID := range ids {
			e, _ := store.findByID(uuid.MustParse(entryID))
			if seen[m] {
				assert.Equal(t, outbox.StatusPublished, e.Status, m)
				continue
			}
			assert.Equal(t, outbox.StatusPending, e.Status, m)
			assert.Nil(t, e.NextRetryAt, m)
		}
	})
}

// inFlightPublisher holds b-1 until a-1 has started; a-1 and b-2 block
// until shutdown and then count as sent.
type inFlightPublisher struct {
	scriptedPublisher
	aEntered chan struct{}
}

func (p *inFlightPublisher) Publish(ctx context.Context, entry outbox.Entry) error {
	switch entry.MessageID {
	case "a-1":
		close(p.aEntered)
		<-ctx.Done()
	case "b-1":
		<-p.aEntered
	case "b-2":
		<-ctx.Done()
	}
	return p.scriptedPublisher.Publish(ctx, entry)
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

// claimHookStore runs onClaim before its second claim, so a test can let a
// run end or fail while the relay is inside FetchPending, after it took the
// runs' reports for this step.
type claimHookStore struct {
	*resetterStore
	claims  int
	onClaim func()
}

func (s *claimHookStore) FetchPending(ctx context.Context, limit int) ([]outbox.Entry, error) {
	s.claims++
	if s.claims == 2 && s.onClaim != nil {
		s.onClaim()
	}
	return s.resetterStore.FetchPending(ctx, limit)
}

// releasePublisher holds a-0's first attempt until release closes and then
// fails it when fail is set; with holdB, b-0 blocks until the relay stops.
type releasePublisher struct {
	scriptedPublisher
	release chan struct{}
	fail    atomic.Bool
	holdB   bool
}

func (p *releasePublisher) Publish(ctx context.Context, entry outbox.Entry) error {
	switch entry.MessageID {
	case "a-0":
		<-p.release
		if p.fail.Load() {
			return errors.New("broker refused")
		}
	case "b-0":
		if p.holdB {
			<-ctx.Done()
			return ctx.Err()
		}
	}
	return p.scriptedPublisher.Publish(ctx, entry)
}

// insertKeyed adds one pending entry of key with message id msgID and
// returns its entry id.
func insertKeyed(t *testing.T, store *resetterStore, key, msgID string) string {
	t.Helper()
	e := outbox.Entry{
		ID: uuid.UUID(id.NewBytes()), Topic: "t", RoutingKey: key, MessageID: msgID,
		MessageType: "test.event", Payload: []byte(`{}`), Status: outbox.StatusPending,
		CreatedAt: time.Now().UTC(),
	}
	require.NoError(t, store.Insert(t.Context(), e))
	return e.ID.String()
}

// raceAtClaim starts a relay on a-0 and b-0 (b-0 blocks), adds a-1 and
// wakes the relay. Its claim of a-1 runs while a-0's run ends, by a failed
// a-0 when fail is set, without having reported yet.
func raceAtClaim(t *testing.T, fail bool) (*outbox.Relay, *resetterStore, *releasePublisher, map[string]string) {
	t.Helper()
	inner := &resetterStore{}
	ids := seedKeyed(t, inner, "a", "b")
	pub := &releasePublisher{release: make(chan struct{}), holdB: true}
	pub.fail.Store(fail)
	store := &claimHookStore{resetterStore: inner, onClaim: func() {
		close(pub.release)
		synctest.Wait() // a-0's run ends and reports; the relay is in this claim
	}}
	relay := outbox.NewRelay(store, pub, quietLogger(),
		outbox.WithPollInterval(time.Hour),
		outbox.WithBatchSize(4),
		outbox.WithMaxConcurrentPublishes(2),
		outbox.WithPublishKey(byRoutingKey),
	)
	stop := startRelay(t, relay)
	t.Cleanup(stop)
	time.Sleep(time.Millisecond) // fake time: a-0 and b-0 are in flight
	ids["a-1"] = insertKeyed(t, inner, "a", "a-1")
	relay.Wake()
	time.Sleep(time.Second) // fake time: the claim, its runs and marks
	return relay, inner, pub, ids
}

// TestRelay_PublishKeyEntryJoinsAnEndingRun: an entry claimed while its
// key's run has ended but not reported starts a run of its own instead of
// joining the ended one, where it would never go out.
func TestRelay_PublishKeyEntryJoinsAnEndingRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, store, pub, ids := raceAtClaim(t, false)
		published, _ := pub.snapshot()
		assert.Equal(t, []string{"a-0", "a-1"}, published)
		e, _ := store.findByID(uuid.MustParse(ids["a-1"]))
		assert.Equal(t, outbox.StatusPublished, e.Status)
	})
}

// TestRelay_PublishKeyEntryClaimedWhileItsRunFailed: an entry claimed while
// its key's run has failed but not reported is held back until the failed
// entry's retry, and goes out after it.
func TestRelay_PublishKeyEntryClaimedWhileItsRunFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		relay, store, pub, ids := raceAtClaim(t, true)
		published, _ := pub.snapshot()
		assert.Empty(t, published)
		failed, _ := store.findByID(uuid.MustParse(ids["a-0"]))
		held, _ := store.findByID(uuid.MustParse(ids["a-1"]))
		require.NotNil(t, failed.NextRetryAt)
		require.NotNil(t, held.NextRetryAt, "a-1 waits for a-0's retry")
		assert.True(t, held.NextRetryAt.Equal(*failed.NextRetryAt))

		pub.fail.Store(false)
		time.Sleep(time.Until(*failed.NextRetryAt) + time.Millisecond) // fake time
		relay.Wake()
		time.Sleep(time.Second) // fake time
		published, _ = pub.snapshot()
		assert.Equal(t, []string{"a-0", "a-1"}, published)
	})
}

// markHookStore runs onMark inside its first MarkPublished, so a run can
// end while the relay is in the tail of a step, after it took the runs'
// reports for that step.
type markHookStore struct {
	*resetterStore
	marks  int
	onMark func()
}

func (s *markHookStore) MarkPublished(ctx context.Context, ids []string, publishedAt time.Time) (map[string]error, error) {
	s.marks++
	if s.marks == 1 && s.onMark != nil {
		s.onMark()
	}
	return s.resetterStore.MarkPublished(ctx, ids, publishedAt)
}

// TestRelay_PublishKeyPermanentFailureKeepsTheRestFirst: a-0 fails for good
// with a-1 queued behind it and a-2 still pending, and its run reports while
// the relay marks b-0. The next step takes that report and claims again:
// a-1 must be pending again first, so it goes out before a-2.
func TestRelay_PublishKeyPermanentFailureKeepsTheRestFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &resetterStore{}
		seedKeyed(t, inner, "b", "a", "a", "a")
		pub := &releasePublisher{release: make(chan struct{})}
		pub.fail.Store(true)
		store := &markHookStore{resetterStore: inner, onMark: func() {
			close(pub.release)
			synctest.Wait() // a-0 fails for good and its run reports
		}}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(100*time.Millisecond),
			outbox.WithBatchSize(3),
			outbox.WithMaxConcurrentPublishes(2),
			outbox.WithMaxAttempts(1),
			outbox.WithPublishKey(byRoutingKey),
		)
		stop := startRelay(t, relay)
		defer stop()

		time.Sleep(time.Second) // fake time
		published, _ := pub.snapshot()
		assert.Equal(t, []string{"b-0", "a-1", "a-2"}, published)
	})
}

// resetFailsOnce fails the first ResetPending, as a database blip would,
// leaving the entries claimed for stale recovery.
type resetFailsOnce struct {
	*resetterStore
	failed bool
}

func (s *resetFailsOnce) ResetPending(ctx context.Context, ids []string, notBefore time.Time) error {
	if !s.failed {
		s.failed = true
		return errors.New("connection reset")
	}
	return s.resetterStore.ResetPending(ctx, ids, notBefore)
}

// TestRelay_PublishKeyPermanentFailureHoldsUntilTheRestIsBack: a-0 fails for
// good and returning a-1 to pending fails, so a-1 comes back only through
// stale recovery. The key's hold keeps the newer a-2 behind it meanwhile.
func TestRelay_PublishKeyPermanentFailureHoldsUntilTheRestIsBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &resetterStore{}
		seedKeyed(t, inner, "a", "a", "a")
		store := &resetFailsOnce{resetterStore: inner}
		pub := &scriptedPublisher{fail: map[string]bool{"a-0": true}}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(100*time.Millisecond),
			outbox.WithStaleDuration(time.Second),
			outbox.WithoutPublishTimeout(),
			outbox.WithBatchSize(2),
			outbox.WithMaxAttempts(1),
			outbox.WithPublishKey(byRoutingKey),
		)
		stop := startRelay(t, relay)
		defer stop()

		time.Sleep(10 * time.Second) // fake time: past stale recovery
		published, _ := pub.snapshot()
		assert.Equal(t, []string{"a-1", "a-2"}, published)
	})
}

// TestRelay_PublishKeyMarksWithinTheDelay: an entry that goes out while the
// relay waits a long poll interval is marked within keyedMarkDelay, not at
// the next poll. a-1 keeps the run going, so no run end wakes the relay.
func TestRelay_PublishKeyMarksWithinTheDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &resetterStore{}
		ids := seedKeyed(t, store, "a", "a")
		pub := &timedPublisher{
			took: func(e outbox.Entry) time.Duration {
				if e.MessageID == "a-0" {
					return time.Second
				}
				return 0
			},
			block: map[string]bool{"a-1": true},
			gate:  make(chan struct{}),
		}
		relay := outbox.NewRelay(store, pub, quietLogger(),
			outbox.WithPollInterval(time.Hour),
			outbox.WithPublishKey(byRoutingKey),
		)
		stop := startRelay(t, relay)
		defer stop()

		time.Sleep(time.Second + 150*time.Millisecond) // fake time: a-0 out at 1 s
		e, _ := store.findByID(uuid.MustParse(ids["a-0"]))
		assert.Equal(t, outbox.StatusPublished, e.Status, "marked within 100 ms of going out")
		close(pub.gate)
	})
}

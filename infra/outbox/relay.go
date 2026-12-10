package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/bds421/rho-kit/core/v2/redact"
	"github.com/bds421/rho-kit/runtime/v2/lifecycle"
)

const (
	defaultPollInterval     = 1 * time.Second
	defaultBatchSize        = 100
	defaultMaxAttempts      = 10
	defaultRetention        = 10 * time.Minute    // see WithRetention
	defaultFailedRetention  = 30 * 24 * time.Hour // 30 days for entries in StatusFailed
	defaultStaleDuration    = 5 * time.Minute
	defaultPublishTimeout   = 2 * time.Minute
	staleRecoveryMultiplier = 10 // recover stale entries every N polls

	// Exponential backoff bounds for IncrementAttempts: delay = baseDelay * 2^(attempt-1),
	// clamped at maxBackoff. With maxAttempts=10 (default), backoff is applied only for
	// the 9 retries before the final attempt (the 10th attempt goes straight to
	// MarkFailed without a delay), so the schedule is roughly
	// 2s, 4s, 8s, 16s, 32s, 64s, 128s, 256s, 300s — totaling ~13.5 minutes
	// of retries before the row is marked permanently failed.
	defaultBackoffBase = 2 * time.Second
	defaultBackoffMax  = 5 * time.Minute

	// minHeartbeatInterval guards against pathological staleDuration values
	// that would heartbeat tighter than the database round-trip, hammering
	// the row updated_at column for no benefit.
	minHeartbeatInterval = 100 * time.Millisecond
)

// Relay polls the outbox table and publishes pending entries via a Publisher.
// It implements lifecycle.Component for integration with the service runner.
//
// Concurrency: multiple Relay instances are safe to run against the same
// table — atomic SELECT FOR UPDATE on the FetchPending path prevents
// duplicate claims. A given Relay may not have Start called more than
// once; the started flag enforces this.
//
// What it guarantees about delivery and order is in the package doc
// (Delivery and ordering).
type Relay struct {
	store     RelayStore
	publisher Publisher
	logger    *slog.Logger
	metrics   *Metrics

	pollInterval         time.Duration
	batchSize            int
	maxAttempts          int
	maxConcurrentPublish int
	retention            time.Duration
	failedRetention      time.Duration
	staleDuration        time.Duration
	publishTimeout       time.Duration
	// publishKey, when set, publishes by key with a rolling claim
	// (WithPublishKey); keyed is that claim's state.
	publishKey func(Entry) string
	keyed      *keyed
	// again asks the loop for the rolling claim's next step; nil without a
	// key function.
	again chan struct{}
	// keyHolds are the keys held back after a failed entry (keyHold). Only
	// the poll goroutine touches it.
	keyHolds map[string]keyHold

	cancel    context.CancelFunc
	mu        sync.Mutex
	done      chan struct{}
	wake      chan struct{}
	started   bool
	stopped   bool
	pollCount int
	// gaugeAt is when the pending gauge was last refreshed; a drain refreshes
	// it at most once per poll interval rather than after every batch.
	gaugeAt time.Time
	// gaugeBacklog is whether the gauges last showed entries pending: an
	// empty claim then refreshes them, since another relay may have
	// published what this one counted. It starts true, so the first empty
	// claim fills the gauges once.
	gaugeBacklog bool

	// claimed tracks ids claimed by FetchPending that have not yet reached
	// a terminal outcome (published / failed / attempts-incremented). On
	// shutdown the relay resets whatever remains here via PendingResetter
	// so a deploy does not strand claimed rows in "processing" until the
	// slow stale sweep. Guarded by claimedMu (separate from mu so the hot
	// publish path never contends with lifecycle state).
	claimedMu sync.Mutex
	claimed   map[string]struct{}

	// shutdownCtx carries the one deadline of the store writes owed after
	// the run context was cancelled (see shutdownWriteCtx).
	shutdownOnce   sync.Once
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
}

// shutdownWriteTimeout bounds the store writes the relay still owes when
// its run context is cancelled: marking the entries a batch published
// before shutdown, and the best-effort ResetPending of the rest. Both share
// one fresh context with this deadline — long enough for a single UPDATE
// round-trip, short enough that a wedged database cannot block shutdown
// indefinitely.
const shutdownWriteTimeout = 5 * time.Second

// RelayOption configures a Relay.
type RelayOption func(*Relay)

// WithPollInterval sets the polling interval for the relay. Default: 1s.
func WithPollInterval(d time.Duration) RelayOption {
	if d <= 0 {
		panic("outbox: WithPollInterval requires a positive duration")
	}
	return func(r *Relay) {
		r.pollInterval = d
	}
}

// WithBatchSize sets the maximum number of entries fetched per poll.
// Default: 100. It also bounds what a crash re-publishes: the entries of
// one batch that went out but were not yet marked published.
func WithBatchSize(n int) RelayOption {
	if n <= 0 {
		panic("outbox: WithBatchSize requires n > 0")
	}
	return func(r *Relay) {
		r.batchSize = n
	}
}

// WithMaxAttempts sets the maximum publish attempts before marking as failed.
// Default: 10.
func WithMaxAttempts(n int) RelayOption {
	if n <= 0 {
		panic("outbox: WithMaxAttempts requires n > 0")
	}
	return func(r *Relay) {
		r.maxAttempts = n
	}
}

// WithRetention sets how long published entries are kept before cleanup.
// Default: 10 minutes. A published row has no part in delivery any more
// (consumers deduplicate on their side, see the inbox), so it is kept only
// long enough to look at what just went out; with the default the cleanup
// runs every minute and the table holds about the last ten minutes of
// traffic.
//
// A long retention is not free. Every entry leaves dead row versions and
// index entries behind as it is claimed, published and deleted, and
// vacuum removes them by scanning the whole table and every index. The
// more published rows the table keeps, the longer each vacuum takes, and
// until it ends FetchPending reads past the dead entries of the pending
// index on every claim, so claims slow down as traffic grows. Keep
// published entries elsewhere (a log or an archive table) when they are
// needed for longer.
func WithRetention(d time.Duration) RelayOption {
	if d <= 0 {
		panic("outbox: WithRetention requires a positive duration")
	}
	return func(r *Relay) {
		r.retention = d
	}
}

// WithFailedRetention sets how long failed entries are kept before cleanup.
// Default: 30 days. Failed rows are useful for investigation, so this should
// usually be longer than the published-entry retention.
func WithFailedRetention(d time.Duration) RelayOption {
	if d <= 0 {
		panic("outbox: WithFailedRetention requires a positive duration")
	}
	return func(r *Relay) {
		r.failedRetention = d
	}
}

// WithMetrics attaches Prometheus metrics to the relay.
func WithMetrics(m *Metrics) RelayOption {
	return func(r *Relay) {
		r.metrics = m
	}
}

// WithStaleDuration sets how long a row may remain in "processing" state
// before [Store.ResetStaleProcessing] resets it back to pending. Default:
// 5 minutes. The relay heartbeats processing rows roughly every
// staleDuration/3 while a publish is in flight, so legitimate long
// publishes do not get reset by another relay instance. Operators that
// know their publisher backend has a tighter or looser tail latency can
// tune this knob.
//
// The duration must be positive.
func WithStaleDuration(d time.Duration) RelayOption {
	if d <= 0 {
		panic("outbox: WithStaleDuration requires a positive duration")
	}
	return func(r *Relay) {
		r.staleDuration = d
	}
}

// WithPublishTimeout bounds each Publisher.Publish call with a derived
// context deadline. Default: 2 minutes.
//
// Keep publishTimeout below staleDuration when the publisher honors
// cancellation promptly; the relay logs a startup warning when the timeout
// is longer than the stale window because operators should then rely on
// heartbeat health rather than stale recovery for hung publishes.
//
// The duration must be positive. Use [WithoutPublishTimeout] to opt out.
func WithPublishTimeout(d time.Duration) RelayOption {
	if d <= 0 {
		panic("outbox: WithPublishTimeout requires a positive duration")
	}
	return func(r *Relay) {
		r.publishTimeout = d
	}
}

// WithoutPublishTimeout disables the relay's Publisher.Publish deadline.
// Use only for publishers that enforce their own per-call deadline.
func WithoutPublishTimeout() RelayOption {
	return func(r *Relay) {
		r.publishTimeout = 0
	}
}

// WithMaxConcurrentPublishes caps the number of in-flight Publisher calls
// per poll batch. Default: 1 (serial — preserves the historical
// FIFO-on-the-wire behaviour). Increase for high-throughput workloads
// where Publisher latency dominates poll cycle time.
//
// Setting this above 1 means entries go out of FIFO order; downstream
// consumers that rely on order per key combine it with [WithPublishKey],
// which keeps each key's order and runs n keys at once. The
// batch's published entries are still marked with one call after the
// batch. Most messaging backends (AMQP, Kafka with single
// partition, NATS) preserve order in flight only for serial publish from
// the same connection — concurrent publish doesn't, and the kit cannot
// fix that at the relay layer.
func WithMaxConcurrentPublishes(n int) RelayOption {
	if n <= 0 {
		panic("outbox: WithMaxConcurrentPublishes requires n > 0")
	}
	return func(r *Relay) {
		r.maxConcurrentPublish = n
	}
}

// NewRelay creates a Relay that polls the outbox store and publishes entries
// via the given Publisher. Configure with RelayOption functions.
//
// store is the narrow [RelayStore] interface (claim + outcome + janitor +
// observer). The full [Store] satisfies it, but callers can hand in a
// composed value that excludes [Inserter] so the relay cannot accidentally
// produce new entries.
//
// Panics if store or publisher is nil — both are programming errors that
// would otherwise crash the first poll cycle. Logger nil is accepted and
// defaults to slog.Default() since dropping logs is recoverable.
func NewRelay(store RelayStore, publisher Publisher, logger *slog.Logger, opts ...RelayOption) *Relay {
	if store == nil {
		panic("outbox: NewRelay requires a non-nil RelayStore")
	}
	if publisher == nil {
		panic("outbox: NewRelay requires a non-nil Publisher")
	}
	if logger == nil {
		logger = slog.Default()
	}
	r := &Relay{
		store:                store,
		publisher:            publisher,
		maxConcurrentPublish: 1,
		logger:               logger,
		pollInterval:         defaultPollInterval,
		batchSize:            defaultBatchSize,
		maxAttempts:          defaultMaxAttempts,
		retention:            defaultRetention,
		failedRetention:      defaultFailedRetention,
		staleDuration:        defaultStaleDuration,
		publishTimeout:       defaultPublishTimeout,
		claimed:              make(map[string]struct{}),
		wake:                 make(chan struct{}, 1),
		gaugeBacklog:         true,
	}
	for _, opt := range opts {
		if opt == nil {
			panic("outbox: Relay option must not be nil")
		}
		opt(r)
	}
	if r.publishKey != nil {
		if _, ok := store.(PendingResetter); !ok {
			panic("outbox: WithPublishKey requires a store that implements PendingResetter")
		}
		r.keyHolds = make(map[string]keyHold)
		r.keyed = newKeyed(r)
		r.again = make(chan struct{}, 1)
	}
	if r.publishTimeout > 0 && r.publishTimeout >= r.staleDuration {
		r.logger.Warn("outbox relay: publish_timeout >= stale_duration — long publishes may be reset before completing, causing duplicate sends",
			"publish_timeout", r.publishTimeout,
			"stale_duration", r.staleDuration)
	}
	return r
}

// Wake requests an additional bounded poll without waiting for the periodic
// timer. It is safe to call concurrently, before Start or after Stop, and never
// performs database or publisher I/O in the caller. Repeated notifications
// coalesce; a notification during a poll schedules one later poll.
//
// Call after the outbox transaction commits, or from a committed database
// notification listener. This is only a scheduling hint: periodic polling and
// durable claim/retry recovery remain authoritative when a notification is lost.
func (r *Relay) Wake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Start begins polling the outbox table. Blocks until ctx is cancelled.
// Implements lifecycle.Component.
func (r *Relay) Start(ctx context.Context) error {
	if ctx == nil {
		return errors.New("outbox: Relay.Start requires a non-nil context")
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	if err := r.markStarted(cancel, done); err != nil {
		cancel()
		return err
	}

	defer func() {
		// The poll loop has returned, so no publish goroutine is still
		// mutating the claimed set (poll() waits for its worker pool before
		// returning). Reset any rows this relay claimed but never finished
		// publishing so a restart does not strand them in "processing" until
		// the stale sweep. The run ctx is already cancelled, so this uses the
		// shutdown context, whose one shutdownWriteTimeout deadline the mark of
		// the last batch and this reset share. Runs before close(done) so Stop's
		// wait covers the reset: at most the publish in flight plus
		// shutdownWriteTimeout.
		r.stopKeyed(runCtx)
		r.resetClaimedOnShutdown()
		r.endShutdownWrites()
		close(done)
	}()

	r.logger.Info("outbox relay started",
		"poll_interval", r.pollInterval,
		"batch_size", r.batchSize,
		"max_attempts", r.maxAttempts,
		"retention", r.retention,
		"failed_retention", r.failedRetention,
		"stale_duration", r.staleDuration,
		"publish_timeout", r.publishTimeout,
	)

	// Initial poll immediately on start.
	r.pollAndDrain(runCtx)
	r.cleanup(runCtx)

	ticker := time.NewTicker(r.pollInterval)
	defer ticker.Stop()

	cleanupTicker := time.NewTicker(r.cleanupInterval())
	defer cleanupTicker.Stop()

	for {
		select {
		case <-runCtx.Done():
			r.logger.Info("outbox relay stopping")
			return nil
		case <-ticker.C:
			r.pollAndDrain(runCtx)
		case <-r.wake:
			r.pollAndDrain(runCtx)
		case <-r.again:
			r.keyedStep(runCtx, false)
		case <-cleanupTicker.C:
			r.cleanup(runCtx)
		}
	}
}

// markStarted records the run's cancel and done under the lock, or
// reports why the relay cannot start. Stopped is checked before started
// so a relay that already ran and was stopped reports the actual terminal
// state ("already stopped") on a restart attempt, rather than the
// misleading "already started"; a relay that is currently running
// (started && !stopped) still reports "already started".
func (r *Relay) markStarted(cancel context.CancelFunc, done chan struct{}) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		if !r.started {
			return fmt.Errorf("outbox: Relay already stopped: %w", lifecycle.ErrStoppedBeforeStart)
		}
		return errors.New("outbox: Relay already stopped")
	}
	if r.started {
		return errors.New("outbox: Relay already started")
	}
	r.started = true
	r.cancel = cancel
	r.done = done
	return nil
}

// cleanupInterval is a tenth of the shorter retention, at least a minute,
// so cleanup runs less often than polling.
func (r *Relay) cleanupInterval() time.Duration {
	return max(min(r.retention, r.failedRetention)/10, time.Minute)
}

// Stop cancels the relay context and waits for the poll loop to finish.
// Implements lifecycle.Component.
func (r *Relay) Stop(ctx context.Context) error {
	if ctx == nil {
		return errors.New("outbox: Relay.Stop requires a non-nil context")
	}
	r.mu.Lock()
	r.stopped = true
	cancel := r.cancel
	done := r.done
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// trackClaimed records ids the relay has claimed but not yet driven to a
// terminal outcome, so shutdown can reset whatever is still in flight.
func (r *Relay) trackClaimed(entries []Entry) {
	r.claimedMu.Lock()
	defer r.claimedMu.Unlock()
	for i := range entries {
		r.claimed[entries[i].ID.String()] = struct{}{}
	}
}

// untrackClaimed drops an id once it has reached a terminal outcome
// (published / failed / attempts-incremented) or is otherwise no longer
// owned by this relay, so shutdown does not try to reset a row that is
// already done.
func (r *Relay) untrackClaimed(id string) {
	r.claimedMu.Lock()
	defer r.claimedMu.Unlock()
	delete(r.claimed, id)
}

// claimedIDs snapshots the ids still claimed by this relay.
func (r *Relay) claimedIDs() []string {
	r.claimedMu.Lock()
	defer r.claimedMu.Unlock()
	if len(r.claimed) == 0 {
		return nil
	}
	ids := make([]string, 0, len(r.claimed))
	for id := range r.claimed {
		ids = append(ids, id)
	}
	return ids
}

// resetClaimedOnShutdown returns rows this relay claimed but never drove
// to a terminal outcome back to "pending" so a freshly started replica
// can re-claim them immediately instead of waiting out the stale window.
//
// It is a no-op unless the store implements [PendingResetter]. The run
// context is already cancelled by the time this runs, so the reset uses the
// shutdown context (shutdownWriteCtx), shared with the last mark; the
// store's claim fence (where present) ensures only rows still owned by
// this relay are reset. Best-effort: failures are logged, never fatal.
func (r *Relay) resetClaimedOnShutdown() {
	resetter, ok := r.store.(PendingResetter)
	if !ok {
		return
	}
	ids := r.claimedIDs()
	if len(ids) == 0 {
		return
	}
	if err := resetter.ResetPending(r.shutdownWriteCtx(), ids, time.Time{}); err != nil {
		r.logger.Warn("outbox relay: reset claimed-on-shutdown failed — rows wait for stale recovery",
			"count", len(ids),
			redact.Error(err))
		return
	}
	for _, id := range ids {
		r.untrackClaimed(id)
	}
	r.logger.Info("outbox relay: reset claimed entries on shutdown",
		"count", len(ids))
}

// pollAndDrain polls once and, when that poll claimed a full batch and
// published from it, schedules the next poll at once through the wake
// channel: a backlog drains as fast as the publisher and the store allow
// instead of one batch per poll interval. Going through the loop's select
// rather than looping here lets shutdown and cleanup take their turn
// between batches. A partial batch, or a full one of which nothing was
// published (the publisher is down), waits for the tick or a wake.
//
// With a key function the rolling claim takes the place of the batch
// (keyedStep).
func (r *Relay) pollAndDrain(ctx context.Context) {
	if r.keyed != nil {
		r.keyedStep(ctx, true)
		return
	}
	if r.poll(ctx) {
		r.Wake()
	}
}

// poll claims one batch, publishes it and marks what was published. It
// reports whether the batch was full and at least one entry of it was
// published, so the caller polls again without waiting.
func (r *Relay) poll(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}

	// Periodically recover entries stuck in "processing" from crashed relays.
	r.pollCount++
	if r.pollCount%staleRecoveryMultiplier == 0 {
		r.recoverStale(ctx)
	}

	entries, err := r.store.FetchPending(ctx, r.batchSize)
	if err != nil {
		r.logger.Error("outbox relay: fetch pending failed", redact.Error(err))
		return false
	}

	if len(entries) == 0 {
		if r.gaugeBacklog && time.Since(r.gaugeAt) >= r.pollInterval {
			r.updatePendingGauge(ctx)
		}
		return false
	}

	// Remember the claimed batch so a mid-batch shutdown can reset whatever
	// never reaches a terminal outcome (see resetClaimedOnShutdown). Each id
	// is dropped from this set as it is published / failed / re-queued.
	r.trackClaimed(entries)

	// FetchPending claims the whole batch to "processing" at T0. Every claimed
	// row — including those still queued behind a slow publish, and those
	// published but not yet marked — must be heartbeated for the lifetime of
	// the batch, or another replica's ResetStaleProcessing can reclaim it
	// mid-batch and both relays publish it. A failed entry leaves the set at
	// its outcome; the published ones are covered until the mark.
	heartbeat := r.startBatchHeartbeat(ctx, entries, nil)
	defer heartbeat.stop()

	var published []string
	if r.maxConcurrentPublish <= 1 {
		published = r.publishInOrder(ctx, entries, heartbeat)
	} else {
		published = r.publishConcurrently(ctx, entries, heartbeat)
	}
	// Stop the heartbeat before the mark. Both are multi-row UPDATEs over the
	// same rows that take their locks in different orders, so running them at
	// once could deadlock. stop waits for a beat in flight; the published rows
	// stay covered until the mark starts, which is one round trip.
	heartbeat.stop()
	marked := r.markPublished(ctx, published)
	if ctx.Err() != nil {
		return false
	}

	// While a backlog drains, refresh the pending gauge once per poll
	// interval rather than after every batch: its count(*) would otherwise
	// cost a scan of the backlog per batch.
	//
	// Drain on only when the mark went through: with marks failing, a drain
	// would publish the whole backlog unmarked, and stale recovery would then
	// publish all of it again.
	full := len(entries) == r.batchSize && len(published) > 0 && marked
	if !full || time.Since(r.gaugeAt) >= r.pollInterval {
		r.updatePendingGauge(ctx)
	}
	return full
}

// publishInOrder is the serial path: it publishes the batch in FIFO order
// and returns the ids it published, in that order. It stops early when ctx
// ends; the ids published until then are still returned so they are marked.
func (r *Relay) publishInOrder(ctx context.Context, entries []Entry, heartbeat *batchHeartbeat) []string {
	published := make([]string, 0, len(entries))
	for i := range entries {
		if ctx.Err() != nil {
			break
		}
		if ok, _ := r.publishEntry(ctx, entries[i], heartbeat); ok {
			published = append(published, entries[i].ID.String())
		}
	}
	return published
}

// publishConcurrently publishes the batch through a worker pool bounded by
// maxConcurrentPublish and returns the ids it published. Order across
// in-flight publishes is no longer preserved; callers that need strict
// ordering must keep the default concurrency=1.
func (r *Relay) publishConcurrently(ctx context.Context, entries []Entry, heartbeat *batchHeartbeat) []string {
	sem := make(chan struct{}, r.maxConcurrentPublish)
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		published = make([]string, 0, len(entries))
	)
	for i := range entries {
		if ctx.Err() != nil {
			break
		}
		entry := entries[i]
		// Wait for a free slot OR ctx cancellation. An unguarded
		// `sem <- struct{}{}` would stall poll() (and Stop) until an
		// in-flight Publish finished — small but observable
		// shutdown-latency hit on a slow Publisher.
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			if ok, _ := r.publishEntry(ctx, entry, heartbeat); ok {
				mu.Lock()
				published = append(published, entry.ID.String())
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return published
}

// publishEntry publishes a single entry via the Publisher and reports
// whether it went out. A failure is recorded at once (a retry or failed),
// which ends the entry's part in the batch; a success is left for
// markPublished, which marks the batch's published entries together; the
// entry stays heartbeated until the batch's heartbeat stops right before
// that mark. On a failure it also returns when the entry is due again (zero
// when it failed for good).
func (r *Relay) publishEntry(ctx context.Context, entry Entry, heartbeat *batchHeartbeat) (bool, time.Time) {
	publishCtx := ctx
	if r.publishTimeout > 0 {
		var cancel context.CancelFunc
		publishCtx, cancel = context.WithTimeout(ctx, r.publishTimeout)
		defer cancel()
	}

	start := time.Now()
	err := r.callPublisher(publishCtx, entry)
	elapsed := time.Since(start)

	if err != nil {
		retryAt := r.handlePublishError(ctx, entry, err)
		heartbeat.done(entry.ID.String())
		return false, retryAt
	}
	r.recordLatency(elapsed)
	return true, time.Time{}
}

// markPublished marks the batch's published entries in one store call, so
// a batch costs one round trip rather than one per entry. It also runs when
// shutdown ended the batch early: those entries went out, and marking them
// keeps the shutdown reset from returning them to pending to be published a
// second time. On a cancelled ctx it uses the shutdown context, whose one
// deadline it shares with the shutdown reset. It reports whether the store
// call went through; rows it reports lost count as gone through.
func (r *Relay) markPublished(ctx context.Context, ids []string) bool {
	if len(ids) == 0 {
		return true
	}
	if ctx.Err() != nil {
		ctx = r.shutdownWriteCtx()
	}

	lost, err := r.store.MarkPublished(ctx, ids, time.Now().UTC())
	if err != nil {
		// Transient store error: the rows likely stay in "processing" still
		// owned by us, so keep them tracked for the shutdown reset. They are
		// published again after the reset or the stale recovery: at least
		// once.
		r.logger.Error("outbox relay: mark published failed",
			"count", len(ids),
			redact.Error(err))
		return false
	}

	for _, id := range ids {
		// Published or lost, the row is no longer this relay's to reset.
		r.untrackClaimed(id)
		if markErr := lost[id]; markErr != nil {
			// ErrStaleState means a concurrent stale-recovery reset the row
			// to pending while the publish was in flight. The message has
			// been sent downstream once already; the next poll will pick the
			// same row up and publish it again. Log loudly so operators can
			// tune stale_duration / publish_timeout.
			r.logger.Error("outbox relay: mark published lost row — likely concurrent stale recovery, possible duplicate publish",
				redact.Error(markErr))
			continue
		}
		r.recordPublished()
	}
	r.logger.Debug("outbox relay: published batch",
		"count", len(ids)-len(lost))
	return true
}

func (r *Relay) callPublisher(ctx context.Context, entry Entry) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("outbox relay: publisher panic: %s", redact.PanicValue(rec))
		}
	}()
	return r.publisher.Publish(ctx, entry)
}

// batchHeartbeat refreshes the updated_at timestamp of every
// claimed-but-unfinished row in a poll batch on a fixed cadence, so neither
// the in-flight publish nor the rows queued behind it get reset to pending by
// another relay's stale-recovery sweep. Callers mark each id done() as it
// reaches a terminal outcome and MUST defer stop().
type batchHeartbeat struct {
	mu      sync.Mutex
	pending map[string]struct{}
	// writes, when set, is held around each beat (the rolling claim's
	// writeMu).
	writes sync.Locker

	stopCh chan struct{}
	doneCh chan struct{}
	once   sync.Once
}

// done removes id from the heartbeat set so a row that has already been marked
// published/failed (or had its attempts incremented) is not touched by a later
// heartbeat tick, which could otherwise resurrect a terminal row.
func (h *batchHeartbeat) done(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.pending, id)
}

// add puts newly claimed entries under the heartbeat (the rolling claim).
func (h *batchHeartbeat) add(entries []Entry) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range entries {
		h.pending[entries[i].ID.String()] = struct{}{}
	}
}

// ids returns the currently-unfinished ids in the batch.
func (h *batchHeartbeat) ids() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.pending) == 0 {
		return nil
	}
	out := make([]string, 0, len(h.pending))
	for id := range h.pending {
		out = append(out, id)
	}
	return out
}

// stop halts the heartbeat goroutine and waits for it to exit. Idempotent.
func (h *batchHeartbeat) stop() {
	h.once.Do(func() {
		close(h.stopCh)
		<-h.doneCh
	})
}

// startBatchHeartbeat launches a goroutine that heartbeats every entry in the
// claimed batch on a fixed cadence until each id is marked done() or stop() is
// called.
//
// The heartbeat fires every staleDuration/3 (clamped at minHeartbeatInterval)
// — three heartbeats per stale window keeps the claim alive even if one
// heartbeat round-trip transiently fails. writes, when set, is held around
// each beat.
func (r *Relay) startBatchHeartbeat(ctx context.Context, entries []Entry, writes sync.Locker) *batchHeartbeat {
	pending := make(map[string]struct{}, len(entries))
	for i := range entries {
		pending[entries[i].ID.String()] = struct{}{}
	}
	h := &batchHeartbeat{
		pending: pending,
		writes:  writes,
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
	}

	interval := max(r.staleDuration/3, minHeartbeatInterval)

	go func() {
		defer close(h.doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-h.stopCh:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				ids := h.ids()
				if len(ids) == 0 {
					continue
				}
				r.beat(ctx, h, ids)
			}
		}
	}()
	return h
}

// beat heartbeats ids, holding h.writes when set.
func (r *Relay) beat(ctx context.Context, h *batchHeartbeat, ids []string) {
	if h.writes != nil {
		h.writes.Lock()
		defer h.writes.Unlock()
	}
	if _, err := r.store.Heartbeat(ctx, ids); err != nil {
		r.logger.Warn("outbox relay: heartbeat failed",
			redact.Error(err))
	}
}

// handlePublishError increments attempts or marks the entry as failed. It
// returns when the entry's key may go on (WithPublishKey): when the entry is
// due again, or zero when it failed for good. When the outcome write failed
// for a transient reason, the row stays claimed with no retry time and
// comes back only through stale recovery, so it returns when that recovery
// can have run instead (staleReturn). On shutdown the shutdown reset
// returns the row at once, and the usual time stands.
func (r *Relay) handlePublishError(ctx context.Context, entry Entry, publishErr error) time.Time {
	nextAttempt := entry.Attempts + 1
	errMsg := safePublishError(publishErr)

	if nextAttempt >= r.maxAttempts {
		var due time.Time
		if markErr := r.store.MarkFailed(ctx, entry.ID.String(), errMsg); markErr != nil {
			if errors.Is(markErr, ErrStaleState) || errors.Is(markErr, ErrNotFound) {
				// No longer owned by this claim — drop from shutdown reset set.
				r.untrackClaimed(entry.ID.String())
				r.logger.Error("outbox relay: mark failed lost row — likely concurrent stale recovery",
					redact.Error(markErr))
			} else {
				// Transient store error: row likely still "processing" and ours.
				r.logger.Error("outbox relay: mark failed error",
					redact.Error(markErr))
				due = r.staleReturn(ctx, due)
			}
		} else {
			// Terminal "failed": no longer claimed.
			r.untrackClaimed(entry.ID.String())
		}
		r.recordError()
		r.logger.Error("outbox relay: entry failed permanently",
			"attempts", nextAttempt,
			"error", errMsg,
			redact.ErrorChain(publishErr),
		)
		return due
	}

	nextRetryAt := time.Now().UTC().Add(retryBackoff(nextAttempt))
	due := nextRetryAt
	if incErr := r.store.IncrementAttempts(ctx, entry.ID.String(), errMsg, nextRetryAt); incErr != nil {
		if errors.Is(incErr, ErrStaleState) || errors.Is(incErr, ErrNotFound) {
			// No longer owned by this claim — drop from shutdown reset set.
			r.untrackClaimed(entry.ID.String())
			r.logger.Error("outbox relay: increment attempts lost row — likely concurrent stale recovery",
				redact.Error(incErr))
		} else {
			// Transient store error: row likely still "processing" and ours.
			r.logger.Error("outbox relay: increment attempts error",
				redact.Error(incErr))
			due = r.staleReturn(ctx, due)
		}
	} else {
		// Row returned to "pending" for a future retry; no longer claimed.
		r.untrackClaimed(entry.ID.String())
	}
	r.recordError()

	r.logger.Warn("outbox relay: publish failed, will retry",
		"attempt", nextAttempt,
		"max_attempts", r.maxAttempts,
		"error", errMsg,
		redact.ErrorChain(publishErr),
	)
	return due
}

// staleReturn is when a failed entry whose outcome write did not go through
// is pending again: stale recovery returns it staleDuration after its last
// heartbeat and runs every staleRecoveryMultiplier polls. It is due when
// that is later; on shutdown due stands, as the shutdown reset returns the
// row at once.
func (r *Relay) staleReturn(ctx context.Context, due time.Time) time.Time {
	if ctx.Err() != nil {
		return due
	}
	back := time.Now().UTC().Add(r.staleDuration + staleRecoveryMultiplier*r.pollInterval)
	if back.After(due) {
		return back
	}
	return due
}

// safePublishError renders a publish error into a form safe to persist as
// last_error and surface to operators. It keeps the concrete error type (so a
// timeout is distinguishable from an auth or routing failure for triage) while
// never including the raw Error() text, which from a broker/SDK/user callback
// may carry tenant-controlled keys, hostnames, or request fragments.
func safePublishError(err error) string {
	if err == nil {
		return ""
	}
	return redact.ErrorValue(err)
}

// recoverStale resets entries stuck in "processing" status from crashed relays.
func (r *Relay) recoverStale(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	reset, err := r.store.ResetStaleProcessing(ctx, r.staleDuration)
	if err != nil {
		r.logger.Error("outbox relay: recover stale failed", redact.Error(err))
		return
	}

	if reset > 0 {
		r.logger.Warn("outbox relay: recovered stale processing entries",
			"count", reset, "stale_duration", r.staleDuration)
	}
}

// cleanup removes published entries older than the retention period and
// failed entries older than the failed-retention period. Without the second
// step, rows in StatusFailed (those that exhausted max attempts) accumulate
// forever and pollute the pending-status index.
func (r *Relay) cleanup(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	now := time.Now().UTC()
	publishedCutoff := now.Add(-r.retention)
	deletedPublished, err := r.store.DeletePublishedBefore(ctx, publishedCutoff)
	if err != nil {
		r.logger.Error("outbox relay: cleanup published failed", redact.Error(err))
	} else if deletedPublished > 0 {
		r.logger.Info("outbox relay: cleaned up published entries",
			"deleted", deletedPublished, "retention", r.retention)
	}

	failedCutoff := now.Add(-r.failedRetention)
	deletedFailed, err := r.store.DeleteFailedBefore(ctx, failedCutoff)
	if err != nil {
		r.logger.Error("outbox relay: cleanup failed entries failed", redact.Error(err))
	} else if deletedFailed > 0 {
		r.logger.Info("outbox relay: cleaned up failed entries",
			"deleted", deletedFailed, "retention", r.failedRetention)
	}
}

// retryBackoff returns the delay before the next attempt, applying exponential
// backoff capped at defaultBackoffMax. attempt is 1-indexed (first retry is
// attempt=1 → defaultBackoffBase; second retry is attempt=2 → 2× base; etc.).
func retryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	// shift may overflow with very large attempt counts; clamp first.
	if attempt > 30 {
		return defaultBackoffMax
	}
	d := defaultBackoffBase << (attempt - 1)
	if d <= 0 || d > defaultBackoffMax {
		return defaultBackoffMax
	}
	return d
}

// updatePendingGauge refreshes the pending count metric.
func (r *Relay) updatePendingGauge(ctx context.Context) {
	if r.metrics == nil {
		return
	}
	r.gaugeAt = time.Now()

	count, err := r.store.CountPending(ctx)
	if err != nil {
		r.logger.Error("outbox relay: count pending for metrics failed",
			redact.Error(err))
		return
	}
	r.metrics.pendingCount.Set(float64(count))
	r.gaugeBacklog = count > 0

	observer, ok := r.store.(OldestPendingObserver)
	if !ok {
		return
	}
	oldest, err := observer.OldestPending(ctx)
	if err != nil {
		r.logger.Error("outbox relay: oldest pending for metrics failed",
			redact.Error(err))
		return
	}
	r.metrics.oldestPending.set(oldest)
}

// recordLatency records relay publish latency if metrics are configured.
func (r *Relay) recordLatency(d time.Duration) {
	if r.metrics == nil {
		return
	}
	r.metrics.relayLatency.Observe(d.Seconds())
}

// recordPublished increments the published counter if metrics are configured.
func (r *Relay) recordPublished() {
	if r.metrics == nil {
		return
	}
	r.metrics.publishedTotal.Inc()
}

// recordError increments the error counter if metrics are configured.
func (r *Relay) recordError() {
	if r.metrics == nil {
		return
	}
	r.metrics.errorsTotal.Inc()
}

// shutdownWriteCtx returns the context for the store writes owed after the
// run context was cancelled. It is made on first use with a deadline of
// shutdownWriteTimeout, so the mark of the last batch and the shutdown reset
// share one budget rather than taking one each.
func (r *Relay) shutdownWriteCtx() context.Context {
	r.shutdownOnce.Do(func() {
		r.shutdownCtx, r.shutdownCancel = context.WithTimeout(context.Background(), shutdownWriteTimeout)
	})
	return r.shutdownCtx
}

// endShutdownWrites releases the shutdown context's timer, if one was made.
func (r *Relay) endShutdownWrites() {
	r.shutdownOnce.Do(func() {})
	if r.shutdownCancel != nil {
		r.shutdownCancel()
	}
}

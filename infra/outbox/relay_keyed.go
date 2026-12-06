package outbox

import (
	"context"
	"sync"
	"time"

	"github.com/bds421/rho-kit/core/v2/redact"
)

// keyedMarkDelay is the longest an entry the keyed relay published waits
// for its mark; the entries published meanwhile are marked together, so
// marks cost one UPDATE per delay (or half batch) rather than one per key.
const keyedMarkDelay = 100 * time.Millisecond

// WithPublishKey publishes by key with a rolling claim: each key's entries
// go out one after another in claim order, and different keys go out at
// once on up to [WithMaxConcurrentPublishes] slots. With n above 1 a slow
// key takes one of the n slots and the other keys go on; with the default
// of 1 the keys go one at a time, and a slow key still delays the rest. A
// key's run keeps its slot while new entries of the key join it, at most
// the window's worth. The relay keeps up to
// the batch size of entries claimed and not yet marked, and claims more
// once at most half of them are left. An entry of a key that is still being
// published joins that key's queue, so a key has one run at a time. Entries
// that went out are marked published together every 100 ms, every half
// batch size, when nothing is left running and when a claim needs their
// room. A failed mark stops claims until the next tick.
//
// The relay chooses no keys in the claim itself: the key is a Go function
// the store cannot evaluate, and FetchPending stays the one claim in
// creation order. An entry of a running key waits in that key's queue
// instead; claims come in creation order, so it follows the key's earlier
// entries.
//
// A failed entry holds back the rest of its key: those entries return to
// pending, due no earlier than the failed entry's retry, and entries of the
// key claimed before that retry are held back the same way. The other keys
// are not affected. An entry that fails for good (after maxAttempts) holds
// back the entries of its key claimed while it ran; they are due at once,
// and newer entries of the key wait until the first of them is claimed
// again (or stale recovery has had time to return it). When the store could not record the failure (a transient database
// error), the failed entry stays claimed until stale recovery returns it,
// and its key is held until then: [WithStaleDuration] plus ten poll
// intervals.
//
// The order per key holds within one running relay, across its claims and
// retries. The hold on entries not yet claimed lives in that relay's memory
// only: after a restart, entries of a key claimed then can overtake an
// earlier entry still waiting for its retry, and relay replicas neither
// share holds nor order their claims among each other. A consumer that
// needs a strict order across restarts and replicas orders by its own
// sequence.
//
// key runs on the poll goroutine and must be cheap; entries with the same
// key share an order. The store must implement [PendingResetter]; NewRelay
// panics otherwise. Panics if key is nil.
func WithPublishKey(key func(Entry) string) RelayOption {
	if key == nil {
		panic("outbox: WithPublishKey requires a non-nil key function")
	}
	return func(r *Relay) {
		r.publishKey = key
	}
}

// keyHold is a key held back after one of its entries failed: until the
// entry failedID is claimed again, or until the hold ends at until, the
// relay returns the key's entries to pending, due no earlier than due. After
// a retry failedID is the failed entry and due and until are its retry;
// after a failure for good it is the first entry held back, due is zero
// (at once) and until is when stale recovery has it back at the latest.
type keyHold struct {
	failedID string
	due      time.Time
	until    time.Time
}

// failureHold is the hold of a key whose entry failed (failedID, due again
// at retryAt, zero when for good); first is the oldest entry of the key
// held back after it, empty when none. It reports false when nothing is to
// be held.
func (r *Relay) failureHold(failedID string, retryAt time.Time, first string) (keyHold, bool) {
	if !retryAt.IsZero() {
		return keyHold{failedID: failedID, due: retryAt, until: retryAt}, true
	}
	if first == "" {
		return keyHold{}, false
	}
	// Newer entries of the key must not overtake the held one while it is
	// on its way back to pending.
	back := time.Now().UTC().Add(r.staleDuration + staleRecoveryMultiplier*r.pollInterval)
	return keyHold{failedID: first, until: back}, true
}

// keyRun publishes one key's claimed entries one after another. Entries of
// the key claimed while it runs join its queue, so a key has one run at a
// time and its entries go out in claim order. mu guards every field but key.
type keyRun struct {
	key   string
	mu    sync.Mutex
	queue []Entry
	// taken counts the entries the run was given, for the in-flight count.
	taken int
	ended bool
	// failed is set when an entry failed: the rest of the key returns to
	// pending, due no earlier than holdUntil (zero: at once).
	failed    bool
	failedID  string
	holdUntil time.Time
	// restID is the first entry the failure left in the queue, empty when
	// none.
	restID string
}

// next returns the run's next entry, or ends the run when its queue is
// empty or shutdown began; entries left then stay claimed for the shutdown
// reset.
func (k *keyRun) next(ctx context.Context) (Entry, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if ctx.Err() != nil || len(k.queue) == 0 {
		k.ended = true
		return Entry{}, false
	}
	e := k.queue[0]
	k.queue = k.queue[1:]
	return e, true
}

// fail ends the run after the entry id failed and returns the entries it
// still held.
func (k *keyRun) fail(id string, holdUntil time.Time) []Entry {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.failed, k.failedID, k.holdUntil, k.ended = true, id, holdUntil, true
	rest := k.queue
	if len(rest) > 0 {
		k.restID = rest[0].ID.String()
	}
	k.queue = nil
	return rest
}

// runSlots hands out the n publishing slots to runs in the order they
// were started, which is the claim order of their keys' first entries, so
// older entries are not left behind by a race for a slot.
type runSlots struct {
	mu      sync.Mutex
	free    int
	waiting []chan struct{}
}

// take returns a ticket that is closed once the run holds a slot. It is
// called on the poll goroutine, in start order.
func (s *runSlots) take() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ticket := make(chan struct{})
	if s.free > 0 {
		s.free--
		close(ticket)
		return ticket
	}
	s.waiting = append(s.waiting, ticket)
	return ticket
}

// release passes a slot on to the oldest waiting run.
func (s *runSlots) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.waiting) == 0 {
		s.free++
		return
	}
	close(s.waiting[0])
	s.waiting = s.waiting[1:]
}

// drop gives up a ticket on shutdown, passing on its slot if it had one.
func (s *runSlots) drop(ticket chan struct{}) {
	s.mu.Lock()
	for i, w := range s.waiting {
		if w == ticket {
			s.waiting = append(s.waiting[:i], s.waiting[i+1:]...)
			s.mu.Unlock()
			return
		}
	}
	s.mu.Unlock()
	s.release()
}

// runReport is what a run hands back to the poll goroutine when it ends.
type runReport struct {
	run  *keyRun
	held []Entry
}

// keyed is the rolling claim's state (WithPublishKey). The poll goroutine
// owns it; the runs touch only the fields that say so.
type keyed struct {
	heartbeat *batchHeartbeat
	// writeMu keeps the heartbeat's multi-row UPDATE apart from the mark,
	// the reset and stale recovery: they take the same rows' locks in
	// another order and could deadlock with it.
	writeMu sync.Mutex
	// slots bounds the runs publishing at once (WithMaxConcurrentPublishes).
	slots *runSlots
	// finished takes the runs' reports; it holds a batch size of them, more
	// than there can be runs, so a run never waits to report.
	finished chan runReport
	runs     map[string]*keyRun
	active   int // runs started and not yet reported
	inFlight int // entries given to runs not yet reported
	// held maps when held-back entries are due again (zero: at once) to the
	// entries; they are returned to pending at the end of the step.
	held map[time.Time][]string
	// short is set when the last claim got fewer entries than it asked for,
	// or failed, or a mark failed: the next claim waits for a tick or wake.
	short       bool
	recoveredAt time.Time

	// markDue wakes a step waiting a poll interval when the first entry is
	// published, so its mark is due within keyedMarkDelay.
	markDue chan struct{}

	// pubMu guards published and publishedAt, which the runs append to.
	pubMu       sync.Mutex
	published   []string
	publishedAt time.Time
}

func newKeyed(r *Relay) *keyed {
	return &keyed{
		slots:    &runSlots{free: r.maxConcurrentPublish},
		finished: make(chan runReport, r.batchSize),
		markDue:  make(chan struct{}, 1),
		runs:     make(map[string]*keyRun),
		held:     make(map[time.Time][]string),
	}
}

// addPublished records an entry that went out; called by the runs. The
// first entry of a group wakes the step (markDue), which then waits for
// the group's mark at most keyedMarkDelay.
func (k *keyed) addPublished(id string) {
	k.pubMu.Lock()
	defer k.pubMu.Unlock()
	if len(k.published) == 0 {
		k.publishedAt = time.Now()
		select {
		case k.markDue <- struct{}{}:
		default:
		}
	}
	k.published = append(k.published, id)
}

// unmarked counts the entries published and not yet taken for a mark.
func (k *keyed) unmarked() int {
	k.pubMu.Lock()
	defer k.pubMu.Unlock()
	return len(k.published)
}

// takePublished returns the entries to mark: all of them when now is set,
// when the oldest waited keyedMarkDelay or when there are group or more,
// none otherwise. It also returns how long until the oldest left is due
// (zero when none is left).
func (k *keyed) takePublished(now bool, group int) (ids []string, dueIn time.Duration) {
	k.pubMu.Lock()
	defer k.pubMu.Unlock()
	if len(k.published) == 0 {
		return nil, 0
	}
	age := time.Since(k.publishedAt)
	if !now && age < keyedMarkDelay && len(k.published) < group {
		return nil, keyedMarkDelay - age
	}
	ids = k.published
	k.published = nil
	return ids, 0
}

func (k *keyed) hold(until time.Time, entries ...Entry) {
	for i := range entries {
		k.held[until] = append(k.held[until], entries[i].ID.String())
	}
}

// keyedStep is one turn of the rolling claim: it takes the runs' reports,
// claims more when half the window is free, starts or extends the keys'
// runs, marks and resets what is due, then waits for one run to end, the
// next mark, a wake or a poll interval. While work is in flight it asks the
// loop for another turn (r.again), which lets cleanup take its turn between
// steps. fresh is set for a tick or a wake: they allow a claim after a
// short one.
func (r *Relay) keyedStep(ctx context.Context, fresh bool) {
	if ctx.Err() != nil {
		return
	}
	k := r.keyed
	if k.heartbeat == nil {
		k.heartbeat = r.startBatchHeartbeat(ctx, nil, &k.writeMu)
	}
	if time.Since(k.recoveredAt) >= staleRecoveryMultiplier*r.pollInterval {
		k.writeMu.Lock()
		r.recoverStale(ctx)
		k.writeMu.Unlock()
		k.recoveredAt = time.Now()
	}
	if fresh {
		k.short = false
	}
	r.collectRuns()
	r.claimMore(ctx)
	dueIn := r.flushKeyed(ctx, false)
	if k.active == 0 && dueIn == 0 {
		r.updatePendingGauge(ctx)
		return
	}

	wait := r.pollInterval
	if dueIn > 0 {
		wait = min(wait, dueIn)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case rep := <-k.finished:
		r.endRun(rep)
	case <-timer.C:
	case <-k.markDue:
	case <-r.wake:
		k.short = false
	case <-ctx.Done():
		return
	}
	r.collectRuns()
	r.flushKeyed(ctx, false)
	if time.Since(r.gaugeAt) >= r.pollInterval {
		r.updatePendingGauge(ctx)
	}
	select {
	case r.again <- struct{}{}:
	default:
	}
}

// claimMore claims up to the free part of the window once at most half of
// it is taken, and hands each entry to its key. The window counts the
// entries in runs and the published ones not yet marked, so at most a
// batch size of entries is claimed and unmarked at any time, as on the
// batch path.
func (r *Relay) claimMore(ctx context.Context) {
	k := r.keyed
	half := r.batchSize / 2
	if k.short || k.inFlight > half {
		return
	}
	if k.inFlight+k.unmarked() > half {
		// Mark now rather than wait for the delay: the window needs room.
		r.flushKeyed(ctx, true)
		if k.short {
			return
		}
	}
	r.resetKeyedHeld(ctx)
	limit := r.batchSize - k.inFlight - k.unmarked()
	entries, err := r.store.FetchPending(ctx, limit)
	if err != nil {
		r.logger.Error("outbox relay: fetch pending failed", redact.Error(err))
		k.short = true
		return
	}
	if len(entries) < limit {
		k.short = true
	}
	if len(entries) == 0 {
		return
	}
	r.trackClaimed(entries)
	k.heartbeat.add(entries)
	r.dropDueHolds(time.Now())
	for i := range entries {
		r.dispatch(ctx, entries[i])
	}
}

// dispatch hands a claimed entry to its key: held back while the key is
// held, queued behind the key's run while it has one, or a new run.
func (r *Relay) dispatch(ctx context.Context, e Entry) {
	k := r.keyed
	key := r.publishKey(e)
	if h, ok := r.keyHolds[key]; ok {
		// The failed entry claimed again ends the hold: it is the key's
		// first, the others being due no earlier.
		if h.failedID != e.ID.String() {
			k.hold(h.due, e)
			return
		}
		delete(r.keyHolds, key)
	}
	if run := k.runs[key]; run != nil {
		run.mu.Lock()
		switch {
		case run.failed:
			// The run failed but has not reported yet: hold as it will. The
			// entry is the key's oldest held back unless the failure left
			// some in the queue.
			first := run.restID
			if first == "" {
				first = e.ID.String()
			}
			h, ok := r.failureHold(run.failedID, run.holdUntil, first)
			due := run.holdUntil
			run.mu.Unlock()
			if ok {
				r.keyHolds[key] = h
			}
			k.hold(due, e)
			return
		case !run.ended:
			run.queue = append(run.queue, e)
			run.taken++
			run.mu.Unlock()
			k.inFlight++
			return
		}
		run.mu.Unlock()
	}
	run := &keyRun{key: key, queue: []Entry{e}, taken: 1}
	k.runs[key] = run
	k.active++
	k.inFlight++
	go r.runKey(ctx, run, k.slots.take())
}

// runKey publishes a key's run once a worker slot is free. A failed entry
// ends the run and hands back the rest of the queue to be held.
func (r *Relay) runKey(ctx context.Context, run *keyRun, slot chan struct{}) {
	k := r.keyed
	rep := runReport{run: run}
	defer func() { k.finished <- rep }()
	select {
	case <-slot:
		defer k.slots.release()
	case <-ctx.Done():
		k.slots.drop(slot)
		run.next(ctx) // ends the run; its entries go through the shutdown reset
		return
	}
	for {
		e, ok := run.next(ctx)
		if !ok {
			return
		}
		published, retryAt := r.publishEntry(ctx, e, k.heartbeat)
		if published {
			k.addPublished(e.ID.String())
			continue
		}
		// Also when shutdown ended the publish: the rest of the key must not
		// be due before the failed entry on the next start.
		rep.held = run.fail(e.ID.String(), retryAt)
		return
	}
}

// collectRuns takes the reports of the runs that ended, without waiting.
func (r *Relay) collectRuns() {
	for {
		select {
		case rep := <-r.keyed.finished:
			r.endRun(rep)
		default:
			return
		}
	}
}

// endRun books a run's end: its entries leave the in-flight count, and a
// failure holds its key and the entries it still had.
func (r *Relay) endRun(rep runReport) {
	k := r.keyed
	run := rep.run
	run.mu.Lock()
	taken, failed, failedID, due := run.taken, run.failed, run.failedID, run.holdUntil
	run.mu.Unlock()

	k.active--
	k.inFlight -= taken
	if k.runs[run.key] == run {
		delete(k.runs, run.key)
	}
	if failed {
		var first string
		if len(rep.held) > 0 {
			first = rep.held[0].ID.String()
		}
		if h, ok := r.failureHold(failedID, due, first); ok {
			r.keyHolds[run.key] = h
		}
	}
	k.hold(due, rep.held...)
}

// flushKeyed returns the held-back entries to pending and marks the
// published ones when they are due, at once when no run is left or force
// is set. It
// returns how long until the next mark is due (zero: none waits). A failed
// mark stops claims until the next tick, as the batch path stops draining.
func (r *Relay) flushKeyed(ctx context.Context, force bool) time.Duration {
	k := r.keyed
	r.resetKeyedHeld(ctx)
	ids, dueIn := k.takePublished(force || k.active == 0 || ctx.Err() != nil, max(r.batchSize/2, 1))
	if len(ids) == 0 {
		return dueIn
	}
	k.writeMu.Lock()
	marked := r.markPublished(ctx, ids)
	k.writeMu.Unlock()
	// Marked, lost or left to stale recovery: the heartbeat lets go of them.
	for _, id := range ids {
		k.heartbeat.done(id)
	}
	if !marked {
		k.short = true
	}
	return 0
}

// resetKeyedHeld returns the held-back entries to pending. It runs before
// every claim, so a held entry is pending again before a newer entry of
// its key can be claimed.
func (r *Relay) resetKeyedHeld(ctx context.Context) {
	k := r.keyed
	if len(k.held) == 0 {
		return
	}
	held := k.held
	k.held = make(map[time.Time][]string)
	k.writeMu.Lock()
	r.resetHeld(ctx, held, k.heartbeat)
	k.writeMu.Unlock()
}

// stopKeyed ends the rolling claim on shutdown: it waits for the runs (they
// stop before their next entry), then marks what went out and returns what
// was held back, on the shutdown context. Entries left in a run stay
// claimed for the shutdown reset.
func (r *Relay) stopKeyed(ctx context.Context) {
	k := r.keyed
	if k == nil {
		return
	}
	for k.active > 0 {
		r.endRun(<-k.finished)
	}
	if k.heartbeat == nil {
		return
	}
	k.heartbeat.stop()
	r.flushKeyed(ctx, false)
}

// dropDueHolds forgets the holds whose failed entry is due, so a key that
// is never claimed again does not stay in keyHolds.
func (r *Relay) dropDueHolds(now time.Time) {
	for k, h := range r.keyHolds {
		if !now.Before(h.until) {
			delete(r.keyHolds, k)
		}
	}
}

// resetHeld returns held-back entries to pending, due no earlier than
// their key's failed entry, and lets the heartbeat go of them. A failed
// reset leaves them claimed: the shutdown reset or stale recovery takes
// them back later.
func (r *Relay) resetHeld(ctx context.Context, held map[time.Time][]string, heartbeat *batchHeartbeat) {
	if ctx.Err() != nil {
		ctx = r.shutdownWriteCtx()
	}
	// NewRelay refuses a key function without a PendingResetter.
	resetter := r.store.(PendingResetter)
	for notBefore, ids := range held {
		err := resetter.ResetPending(ctx, ids, notBefore)
		for _, id := range ids {
			heartbeat.done(id)
		}
		if err != nil {
			r.logger.Warn("outbox relay: returning held-back entries to pending failed — they wait for stale recovery",
				"count", len(ids),
				redact.Error(err))
			continue
		}
		for _, id := range ids {
			r.untrackClaimed(id)
		}
	}
}

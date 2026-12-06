package outbox

import (
	"context"
	"sync"
	"time"

	"github.com/bds421/rho-kit/core/v2/redact"
)

// WithPublishKey publishes a claimed batch by key: each key's entries go out
// one after another in claim order, and different keys go out at once on up
// to [WithMaxConcurrentPublishes] workers (one key at a time without it). The
// next batch is claimed only after every key of this one has finished, so
// one relay keeps a key's order across batches as well.
//
// A failed entry holds back the rest of its key: those entries return to
// pending, due no earlier than the failed entry's retry, and entries of the
// key claimed before that retry are held back the same way. The other keys
// are not affected. An entry that fails for good (after maxAttempts) holds
// back the rest of its key only for this batch.
//
// The order holds for one relay. Relay replicas claim from the same table
// independently, so a key's entries can go out of order across replicas.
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
// failed entry is claimed again, or until it is due, the relay returns the
// key's entries to pending, due no earlier than that.
type keyHold struct {
	failedID string
	until    time.Time
}

// keyedBatch is the outcome of publishing one batch by key.
type keyedBatch struct {
	mu        sync.Mutex
	published []string
	// held maps the time held-back entries are due again (zero: as before)
	// to their ids.
	held map[time.Time][]string
	// failed is the hold of each key one of whose entries failed in this
	// batch and is due again.
	failed map[string]keyHold
}

func (b *keyedBatch) publish(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.published = append(b.published, id)
}

func (b *keyedBatch) hold(notBefore time.Time, entries []Entry) {
	if len(entries) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range entries {
		b.held[notBefore] = append(b.held[notBefore], entries[i].ID.String())
	}
}

func (b *keyedBatch) fail(key string, h keyHold) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failed[key] = h
}

// groupByKey splits entries by publish key, keeping claim order within a
// key and the order of each key's first entry across keys.
func (r *Relay) groupByKey(entries []Entry) (keys []string, groups map[string][]Entry) {
	groups = make(map[string][]Entry)
	for i := range entries {
		k := r.publishKey(entries[i])
		if _, seen := groups[k]; !seen {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], entries[i])
	}
	return keys, groups
}

// publishByKey publishes the batch key by key on up to maxConcurrentPublish
// workers and returns what went out and what it held back. Entries of a key
// still held from an earlier batch are held back without a publish. When
// ctx ends, a key stops before its next entry; entries left that way stay
// claimed for the shutdown reset.
func (r *Relay) publishByKey(ctx context.Context, entries []Entry, heartbeat *batchHeartbeat) *keyedBatch {
	batch := &keyedBatch{
		published: make([]string, 0, len(entries)),
		held:      make(map[time.Time][]string),
		failed:    make(map[string]keyHold),
	}
	keys, groups := r.groupByKey(entries)
	now := time.Now()

	work := make(chan []Entry)
	var wg sync.WaitGroup
	for range min(r.maxConcurrentPublish, len(keys)) {
		wg.Go(func() {
			for group := range work {
				r.publishKeyInOrder(ctx, group, heartbeat, batch)
			}
		})
	}
	for _, k := range keys {
		group := groups[k]
		if h, ok := r.keyHolds[k]; ok {
			if r.holdLifted(h, group, now) {
				delete(r.keyHolds, k)
			} else {
				batch.hold(h.until, group)
				continue
			}
		}
		select {
		case work <- group:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(work)
	wg.Wait()

	for k, h := range batch.failed {
		r.keyHolds[k] = h
	}
	return batch
}

// holdLifted reports whether a key's hold has ended: its failed entry is
// claimed again (and is the key's first, the others being due no earlier),
// or it is due, so another relay may have taken it.
func (r *Relay) holdLifted(h keyHold, group []Entry, now time.Time) bool {
	if !now.Before(h.until) {
		return true
	}
	for i := range group {
		if group[i].ID.String() == h.failedID {
			return true
		}
	}
	return false
}

// publishKeyInOrder publishes one key's entries in order. A failed entry
// holds back the rest, due no earlier than its retry.
func (r *Relay) publishKeyInOrder(ctx context.Context, group []Entry, heartbeat *batchHeartbeat, batch *keyedBatch) {
	for i := range group {
		if ctx.Err() != nil {
			return
		}
		ok, retryAt := r.publishEntry(ctx, group[i], heartbeat)
		if ok {
			batch.publish(group[i].ID.String())
			continue
		}
		if ctx.Err() != nil {
			// Shutdown cut the publish short: the rest stays claimed for
			// the shutdown reset, due at once on the next start.
			return
		}
		batch.hold(retryAt, group[i+1:])
		if !retryAt.IsZero() {
			batch.fail(r.publishKey(group[i]), keyHold{failedID: group[i].ID.String(), until: retryAt})
		}
		return
	}
}

// resetHeld returns the entries a batch held back to pending, due no earlier
// than their key's failed entry. A failed reset leaves them claimed: the
// shutdown reset or stale recovery takes them back later.
func (r *Relay) resetHeld(ctx context.Context, held map[time.Time][]string) {
	if len(held) == 0 {
		return
	}
	if ctx.Err() != nil {
		ctx = r.shutdownWriteCtx()
	}
	// NewRelay refuses a key function without a PendingResetter.
	resetter := r.store.(PendingResetter)
	for notBefore, ids := range held {
		if err := resetter.ResetPending(ctx, ids, notBefore); err != nil {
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

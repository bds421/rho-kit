// Package outbox implements the transactional outbox pattern for reliable
// event publishing. It solves the dual-write problem by writing entries
// to a database table within the same transaction as domain state changes,
// then asynchronously relaying them to an external system via a pluggable
// [Publisher] interface.
//
// The package is transport-agnostic and storage-agnostic: it does not
// depend on any specific broker or database driver. Adapters for AMQP,
// Redis Streams, Kafka, or any other transport implement the
// [Publisher] interface. Storage backends (pgx, sqlc-generated, raw
// database/sql) implement the [Store] interface. v2 dropped the
// shipped GORM store; new consumers ship pgx-backed Store
// implementations alongside their other repositories.
//
// # Architecture
//
// The package has two main components:
//
//   - [Writer] writes outbox entries via a [Store] implementation.
//   - [Relay] polls the outbox store and publishes pending entries via a [Publisher].
//     It implements [lifecycle.Component] for integration with the service runner.
//
// # Concurrency
//
// Multiple relay instances can run safely against the same store.
// Storage implementations should use appropriate locking (e.g. SELECT FOR
// UPDATE SKIP LOCKED for PostgreSQL) with an atomic claim pattern: entries
// are set to "processing" status within the same transaction as the lock,
// preventing other relays from claiming them. If a relay crashes, stale
// "processing" entries are automatically recovered back to "pending" after
// a configurable timeout (default 5 minutes).
//
// # Delivery and ordering
//
// A [Relay] polls once per poll interval or [Relay.Wake]. A poll claims one
// batch, publishes it, then marks the entries that went out published with
// one [Outcomer.MarkPublished] call. When the batch was full and at least
// one of its entries went out, the relay polls again at once, so a backlog
// drains as fast as the publisher and the store allow; a partial batch, or
// a full one of which nothing went out, waits for the next tick or wake.
// Shutdown and cleanup take their turn between batches.
//
// The guarantees, with the default serial publish:
//
//   - At least once. An entry is marked published only after its publish
//     returned nil. Published but not yet marked entries stay claimed and
//     heartbeated until the batch's mark; if the process dies before it,
//     stale recovery returns them to pending and they are published again.
//     That window holds at most one batch (WithBatchSize, default 100) and
//     lasts as long as the batch takes to publish. A failed mark statement
//     leaves the same entries to the same recovery. On shutdown the relay
//     stops before the next entry, marks what went out with a fresh
//     context, and returns the rest of the batch to pending
//     ([PendingResetter]), so a deploy publishes nothing twice.
//   - First attempts in FIFO order. One relay publishes the entries in
//     creation order, one at a time, batch after batch.
//   - A failed publish does not hold back its successors. The failed entry
//     is recorded at once (retry with backoff, or failed after maxAttempts),
//     is never marked published, and the relay goes on with the next entry;
//     a retry is published when it is due, after the entries that followed
//     it. Consumers that need order across a retry must order by their own
//     key (for example a sequence in the payload) or treat a message as a
//     hint to re-read.
//   - Per-row fencing. MarkPublished guards every row on its claim; a row
//     a stale recovery took back is reported per row ([ErrStaleState]),
//     left as it is, and published again by its new owner.
//
// There is no order across relay replicas or with WithMaxConcurrentPublishes
// above 1: each publishes its own claims in parallel with the others.
//
// # Dead-letter
//
// After maxAttempts (default 10), an entry's status is set to "failed".
// Failed entries remain in the store for manual inspection or retry until
// the failed-retention window expires (default 30 days). Published entries
// are retained for the configured retention period (default 7 days). The
// relay cleans both states on startup and then periodically while running.
//
// # Usage
//
//	store := mypg.NewOutboxStore(pool)   // pgx-backed Store implementation
//	// NewWriter REQUIRES a txCheck predicate — atomicity is the whole point.
//	writer := outbox.NewWriter(store, func(ctx context.Context) error {
//	    if _, ok := ctx.Value(pgxTxKey).(pgx.Tx); !ok {
//	        return errors.New("outbox: write outside transaction not allowed")
//	    }
//	    return nil
//	})
//
//	// Inside a pgx transaction:
//	err := pool.BeginTxFunc(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
//	    txCtx := withTx(ctx, tx) // package-local helper that puts tx in ctx
//	    // ... domain writes using tx ...
//	    return writer.Write(txCtx, outbox.WriteParams{
//	        Topic:       "orders",
//	        RoutingKey:  "order.created",
//	        MessageID:   msg.ID,
//	        MessageType: "order.created",
//	        Payload:     payload,
//	    })
//	})
//
//	// Relay as a lifecycle component:
//	relay := outbox.NewRelay(store, publisher, logger)
//	runner.Add(relay)
package outbox

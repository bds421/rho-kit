# AGENTS.md — `infra/outbox`

## When to use this package

- The service writes to a database AND publishes a message, and BOTH must be visible together (or not at all). Classic outbox pattern.
- Implementation that wraps the existing DB transaction; the outbox publisher reads from the outbox table asynchronously.
- Use with `outbox.MessagingPublisher` (wave 156) to route outbox entries to any kit messaging backend.

## When to use something else

- **Just need a queue, not transactional with DB:** `data/queue/redisqueue` or `data/queue/riverqueue` directly.
- **Two-phase commit semantics:** the kit doesn't ship 2PC; for distributed transactional state machines, look at workflow engines.

## Key APIs

- `outbox.Entry` — the persisted record. Includes `Topic`, `RoutingKey`, `Payload`, `Headers` (JSON-encoded).
- `outbox.Publisher` interface — implementations consume entries and publish them.
- `outbox.MessagingPublisher` (wave 156) — bridge that adapts any `messaging.Publisher` to `outbox.Publisher`. Drop-in for AMQP / Kafka / NATS / Redis backends.
- `outbox.Multiplex` (wave 149) — dispatcher with prefix-based routing to multiple publishers.
- `Relay.Wake()` — nonblocking coalescing scheduling hint after transaction commit or committed database notification; durable periodic polls remain the fallback. It does not publish or acknowledge work in the caller.
- `Outcomer.MarkPublished(ctx, ids, at)` — marks a batch published in one call and returns the rows it could not mark (`ErrStaleState` / `ErrNotFound`) per id. The relay calls it once per batch; a full batch polls again at once.
- `outbox.WithPublishKey(key)` — publishes by key with a rolling claim: a key's entries in order, up to `WithMaxConcurrentPublishes` keys at once, more claimed as soon as half the batch window is done, so with n above 1 a slow key takes one slot and the others go on; a failed entry holds back the rest of its key until its retry. Needs a store with `PendingResetter` (the Postgres store has it). Order holds within one running relay; after a restart, or across replicas, a later entry can overtake one waiting for its retry.

## Common mistakes

- **Writing to the outbox table OUTSIDE the business transaction** — defeats the pattern. The kit's `infra/outbox/postgres` accepts a `pgx.Tx` so the outbox insert participates in your existing transaction.
- **Hot-loop reads on the outbox table without indexes** — the kit ships the right migration; don't roll your own table schema.
- **`outbox.Multiplex` with overlapping prefixes** — the dispatcher picks the first match. Order your prefix routes from most-specific to least-specific.
- **A long `WithRetention`** — published rows serve no delivery purpose. Every vacuum of the table takes longer with them, and the claim reads past dead index entries until it ends. The default is 10 minutes; archive elsewhere if rows are needed longer.

## Observability

- `infra/outbox` (`metrics.go`) exposes the relay-side Prometheus metrics: `outbox_pending_count`, `outbox_oldest_pending_age_seconds`, `outbox_relay_latency_seconds`, `outbox_published_total`, `outbox_errors_total`. The age needs a store that implements `outbox.OldestPendingObserver` (`infra/outbox/postgres` does) and has no series until that store reported once; it is computed at scrape from the oldest entry the relay last read, so a wedged relay shows it growing. `infra/outbox/postgres` itself registers no Prometheus metrics.
- Publish-side metrics come from the wrapped backend (AMQP / Kafka / NATS / Redis).

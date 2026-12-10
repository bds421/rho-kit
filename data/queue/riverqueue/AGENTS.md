# AGENTS.md — `data/queue/riverqueue`

## When to use this package

- Postgres is the primary datastore and you want background jobs in the same database (single source of truth for state).
- Need transactional enqueue: `Insert` participates in the calling DB transaction so "write order + enqueue notify" is atomic.
- River-flavored ergonomics (typed args, workers with `Work(ctx, job)` signature).

## When to use something else

- **Redis is the path of least resistance:** `data/queue/redisqueue` (asynq).
- **Distributed workflow (cross-process compensation, long-running):** Temporal.

## Key APIs

- `NewPublisher(client, opts...)` — wraps `*river.Client[pgx.Tx]`.
- `DriverFromPoolWithListenerSchema(pool, schema)` — keeps executor and
  leadership schema selection unchanged while binding LISTEN/NOTIFY to one
  reviewed shared namespace for role-isolated workers.
- `Enqueue(ctx, queue, msg kitqueue.Message)` — adapts to river's `Insert`. The `Message.ID`, if non-empty, drives river's `UniqueOpts{ByArgs, ByQueue}` for deduplication.
- `WithoutUniqueByID()` — opt out of FR-059 dedup if you genuinely want every Enqueue to deliver.
- `EnqueueAt(ctx, queue, msg, at)` / `EnqueueTxAt(ctx, tx, queue, msg, at)` — a job that runs no earlier than `at` (River `ScheduledAt`); dedupe by `Message.ID` covers scheduled jobs.
- `Pending(ctx, queue, id)` / `PendingTx` — whether a job with that `Message.ID` still waits, is scheduled, runs or retries; finds work River gave up on.
- `periodic.New(Options)` — a service's recurring tasks: `Every`, `EveryPerOrg` (one job per organization under `Options.OrgContext`), `Task`/`RunTask`/`RunOrgTask` on demand, `AddWorker` for a service's own kinds (their `Timeout` counts for the stuck-job rescue), `Timeout` for a task's, `Client` (the default queue and `Queue`s, takes part in leader election, whose leader runs the periodic tasks)/`QueueClient` (a second role on the same schema: only the `Queue`s, never leader, `FetchOnlyKnownKinds`, `ErrNoQueue` without a queue)/`InsertOnly` (all three with River's nightly reindexer off: REINDEX needs the tables' owner, which a least-privilege job login is not)/`Run` (`WithSoftStop(soft, hard)` lets running jobs finish before it cancels them; give its background `lifecycle.StopBudget(soft+hard)`)/`Migrate`; `UniqueWhileWaiting` for a service's own kinds.

## Common mistakes

- **Re-using `Message.ID` across semantically-different jobs** — same ID + same args + same queue dedupes. If two jobs are functionally different but happen to share an ID, one is silently dropped.
- **Enqueuing outside a transaction when atomicity matters** — the river Insert is transactional iff you pass the transaction. Make sure your wiring threads the transaction.
- **Asserting on inner validation text in tests** — error text is redacted via `redact.WrapError`. Use `errors.Is(err, kitqueue.ErrInvalidName)` etc.

## Observability

- `NewBacklogCollector(pool, opts...)` reports per queue `riverqueue_oldest_due_job_age_seconds` (how long the oldest due job, available, retryable or scheduled with `scheduled_at` passed, has waited to start; a missing leader that leaves retryable and scheduled jobs unpromoted shows here) and `riverqueue_discarded_jobs` (jobs River gave up on within `WithDiscardWindow`, default 1h), queried from `river_job` at scrape. `WithSchema` names River's schema, `WithScrapeTimeout` bounds the query (default 5s), a failed query is logged and leaves the gauges out of that scrape. The login needs SELECT on `river_job`.
- Everything else (throughput, latencies) comes from River's own instrumentation.

# Messaging — Cross-Service Durable Messaging

Packages: `infra/messaging` (interfaces), `infra/inbox/postgres` (transactional inbound deduplication), `infra/outbox` (transactional outbox), `infra/messaging/amqpbackend` (RabbitMQ), `infra/messaging/natsbackend` (NATS JetStream), `infra/messaging/kafkabackend` (Apache Kafka), `infra/messaging/redisbackend` (Redis Streams), `infra/messaging/membroker` (unit tests)

Snippet status: Go blocks in this recipe are illustrative fragments unless
explicitly introduced as generated or executable code. Buildable golden-path
evidence lives in `cmd/kit-new` scaffold tests and `examples/agentic-service`.

## When to Use

Use `infra/messaging` for **cross-service durable messaging**. The root package defines transport-agnostic interfaces (`Publisher`, `Consumer`, `Handler`, `Connector`). Backend implementations live in sub-packages.

| Backend | Use when |
|---|---|
| `amqpbackend` | Complex routing (topic/fanout/headers), DLX retry, publisher confirms, buffered publishing |
| `natsbackend` | NATS JetStream persistence, pull consumers, high-throughput event streams |
| `kafkabackend` | Apache Kafka (partitioned log, consumer-group fan-out, retention-driven replay, ordered per-key delivery). Retry / dead-letter topology from `Binding.Retry` is NOT honoured; wrap handlers in `resilience/retry`. |
| `redisbackend` | Redis Streams pub/sub (lighter weight, no extra broker) |
| `membroker` | Unit tests (in-memory, synchronous drain) |

If you only need in-process event dispatch, use `runtime/eventbus` instead.
If the message must be committed atomically with a database write, use
`infra/outbox` instead of direct publish or `BufferedPublisher`.

## Quick Start (AMQP)

```go
app.New(...).
    With(amqp.Module(cfg.AMQPURL)).
    Router(func(infra app.Infrastructure) http.Handler {
        // Declare topology (AMQP-specific)
        bindings, err := amqpbackend.DeclareAll(amqp.Connection(infra),
            messaging.BindingSpec{
                Exchange: "orders", ExchangeType: messaging.ExchangeDirect,
                Queue: "orders.created", RoutingKey: "order.created",
                Retry: &messaging.RetryPolicy{MaxRetries: 3, Delay: 30 * time.Second},
            },
        )

        // Start consumers in background — amqp.Consumer(infra) is pre-wired.
        // wg/shutdown are illustrative: wg coordinates the consumer goroutines
        // and shutdown signals the runner ctx to cancel.
        var wg sync.WaitGroup
        shutdown := func() { /* cancel runner ctx */ }
        messaging.StartConsumers(ctx, amqp.Consumer(infra), bindings,
            map[string]messaging.Handler{
                "order.created": handleOrderCreated,
            },
            wg, infra.Logger, shutdown,
        )

        // Publish from HTTP handlers
        mux.HandleFunc("POST /orders", func(w http.ResponseWriter, r *http.Request) {
            msg, _ := messaging.NewMessage("order.created", order)
            amqp.Publisher(infra).Publish(r.Context(), "orders", "order.created", msg)
        })
    })
```

**Key point:** `amqp.Publisher(infra)` and `amqp.Consumer(infra)` are pre-wired by the Builder as `messaging.Publisher` and `messaging.Consumer` — no need to call `amqpbackend.NewPublisher` or `amqpbackend.NewConsumer` manually.

## Connection (AMQP)

```go
conn, err := amqpbackend.Connect(url, logger,
    amqpbackend.WithLazyConnect(),           // non-blocking startup (default in Builder)
    amqpbackend.WithMaxReconnectAttempts(0), // 0 = unlimited
    amqpbackend.WithTLS(tlsConfig),          // mTLS; amqp:// is upgraded to amqps://
    amqpbackend.WithURLProvider(vaultAMQPURL), // optional: called on every dial/reconnect
    amqpbackend.WithURLProviderTimeout(5*time.Second),
    amqpbackend.OnReconnect(func(c amqpbackend.Connector) error {
        return amqpbackend.DeclareAll(c, specs...) // re-declare after reconnect
    }),
)
```

`Connect` rejects plaintext `amqp://` unless `WithTLS` is supplied or
`WithoutTLS()` is set explicitly for local tests. Prefer
`amqps://` URLs in deployed configuration. Custom TLS configs are
cloned and raised to a TLS 1.2 minimum; stricter caller settings are
preserved.
For credential rotation, use `WithURLProvider` (or
`app/amqp.WithURLProvider`) so a fresh AMQP URL is fetched before the
initial dial and every reconnect. URL providers receive a bounded context; tune
that bound with `WithURLProviderTimeout` when the secret manager has a known
tail-latency SLO.

Reconnect backoff: 3s base, 2x multiplier, 60s max, ±25% jitter.

## Connection (NATS)

```go
conn, err := natsbackend.Connect(ctx, natsbackend.Config{
    URL: "tls://nats.internal:4222",
    Name: "orders",
    TLS: tlsConfig, // optional custom trust/client certs; cloned with TLS 1.2+ floor
    TokenProvider: tokenSource.Current, // optional rotating token callback
})
```

`Connect` rejects plaintext unauthenticated NATS unless TLS, auth
credentials, or `AllowInsecure` is configured. Use `AllowInsecure` only
for trusted single-host development setups. NATS URLs must use
`nats://`, `tls://`, `ws://`, or `wss://`, include a host, and must not
embed credentials, query parameters, or fragments; use `Username`,
`Token`, `CredentialsFile`, `NKeyFile`, `UsernamePasswordProvider`, or
`TokenProvider` for authentication.
`natsbackend.Config.Clone`, `Connect`, and `app/nats.Module`
snapshot caller-owned config; custom TLS configs are cloned with the TLS
1.2+ floor, and `ExtraOptions` slices are copied before storage/dial.
`UsernamePasswordProvider` and `TokenProvider` are delegated to nats.go auth
callbacks, so reconnects and server-triggered reauth use the latest value.

## Messages

```go
msg, _ := messaging.NewMessage("order.created", orderPayload) // UUID v7 ID, JSON payload
msg = msg.WithHeader(messaging.HeaderCorrelationID, corrID)    // immutable copy

var order Order
msg.DecodePayload(&order) // JSON decode
msg.CorrelationID()        // shorthand
```

Message metadata is validated before it reaches a broker or local
buffer. IDs and types are required UTF-8 tokens with no whitespace or
control bytes (`ID` <= 255 bytes, `Type` <= 256 bytes), payloads must
be valid JSON when set, and headers must be portable HTTP-style field
names with values capped at 8 KiB and no NUL/CR/LF bytes. Prefer
`messaging.NewMessage`; call `messaging.ValidateMessage` when you must
construct a `Message` manually.

Publish routes use the same shared boundary across AMQP, NATS, Redis,
`membroker`, and `BufferedPublisher`: exchange names are required,
routing keys may be empty only for fanout/exchange-only publishes, each
part is capped at 255 bytes, and whitespace, control bytes, and invalid
UTF-8 are rejected before a backend sees the message. Use
`messaging.ValidatePublishRoute(exchange, routingKey)` when accepting
operator-supplied route configuration outside the Builder.

## Message Size Limits

All messaging publishers enforce `messaging.DefaultMaxMessageBytes`
(1 MiB) before a message reaches the broker or the buffered-publisher
state file. The shared `messaging.MessageSizeLimiter` includes the JSON
message body plus transport headers in the estimate, so oversized
headers cannot bypass the body cap.

Use the adapter Modules' `WithMessageSizeLimiter` option for the golden path:

```go
sizeLimiter := messaging.NewMessageSizeLimiter(
    512<<10, // default
    messaging.MessageSizeRouteLimit{Exchange: "orders", RoutingKey: "order.bulk", MaxBytes: 8 << 20}, // exact override
)
app.New("orders", version, cfg.BaseConfig).
    With(amqp.Module(cfg.AMQPURL, amqp.WithMessageSizeLimiter(sizeLimiter))).
    With(nats.Module(natsCfg, nats.WithMessageSizeLimiter(sizeLimiter)))
```

Manual publishers expose the same pattern:

```go
pub := amqpbackend.NewPublisher(conn, logger,
    amqpbackend.WithMaxMessageBytes(512<<10),
    amqpbackend.WithRouteMaxMessageBytes("orders", "order.bulk", 8<<20),
)

natsPub := natsbackend.NewPublisher(conn,
    natsbackend.WithMaxMessageBytes(512<<10),
)

redisPub := redisbackend.NewPublisher(streamProducer,
    redisbackend.WithMaxMessageBytes(512<<10),
)

tests := membroker.New(membroker.WithMaxMessageBytes(512 << 10))
```

`messaging.NewBufferedPublisher` checks the same policy before direct
publish or buffering, preventing an over-large poison message from being
persisted and retried forever:

```go
buffered := messaging.NewBufferedPublisher(pub, conn, logger,
    messaging.WithStateFile("/var/data/buffered.json"),
    messaging.WithMaxMessageBytes(512<<10),
)
```

Use `WithoutMaxMessageBytes` only when another protocol or product
contract already enforces a smaller cap.

## Topology Declaration (AMQP)

```go
// Exchange + queue + binding + optional DLX retry infrastructure:
binding, _ := amqpbackend.DeclareTopology(conn, messaging.BindingSpec{
    Exchange:     "orders",
    ExchangeType: messaging.ExchangeDirect, // direct, fanout, topic, headers
    Queue:        "orders.created",
    RoutingKey:   "order.created",
    Retry: &messaging.RetryPolicy{MaxRetries: 3, Delay: 30 * time.Second},
})

// Multiple bindings at once:
bindings, _ := amqpbackend.DeclareAll(conn, spec1, spec2, spec3)

// Publisher-side only (no queues):
amqpbackend.DeclareExchanges(conn, messaging.ExchangeSpec{
    Exchange: "events", ExchangeType: messaging.ExchangeFanout,
})

// Pure computation (no broker connection needed):
bindings, _ := messaging.ComputeBindings(spec1, spec2) // for consumer-only services
```

`DeclareAll`, `ComputeBindings`, and `FindBinding` return detached binding
snapshots. Mutating the original `BindingSpec` slice or `RetryPolicy` pointer
after setup does not change the returned consumer bindings.

When `RetryPolicy` is set, DeclareAll creates:
- `{exchange}.retry` exchange + `{queue}.retry` queue (TTL → re-routes to main exchange)
- `{exchange}.dead` exchange + `{queue}.dead` queue (final destination for exhausted retries)

## Publishing (AMQP)

```go
// Manual wiring (not needed when using Builder):
pub := amqpbackend.NewPublisher(conn, logger)

err := pub.Publish(ctx, "orders", "order.created", msg) // confirms mode, waits for ACK
```

Messages are persistent (survive broker restart). Channel is lazily opened and recreated after reconnects.

## Consuming (AMQP)

```go
// Manual wiring (not needed when using Builder):
consumer := amqpbackend.NewConsumer(conn, publisher, logger,
    amqpbackend.WithPrefetch(10),
    amqpbackend.WithHooks(amqpbackend.ConsumerHooks{
        OnRetry:      func(msgID, msgType, queue string, retryCount int) {},
        OnDeadLetter: func(msgID, msgType, queue string, retryCount int) {},
    }),
)

// Resilient loop (reconnects on channel drop):
consumer.Consume(ctx, binding, func(ctx context.Context, d messaging.Delivery) error {
    var order Order
    if err := d.Message.DecodePayload(&order); err != nil {
        return apperror.NewPermanent("invalid payload") // ACK immediately, no retry
    }
    return processOrder(ctx, order) // error → retry via DLX
})
```

**Failure resolution:**
1. `apperror.PermanentError` → ACK immediately (no retry)
2. No RetryPolicy → ACK (discard)
3. Under MaxRetries → nack → DLX retry queue
4. MaxRetries exceeded → publish to dead exchange → ACK
5. Safety limit (MaxRetries × 3) → force ACK

## AMQP Prometheus Metrics

Builder-created RabbitMQ publishers and consumers are wired with these metrics
automatically. Manual AMQP publishers and consumers expose the same stable
Prometheus collectors:

```go
metrics := amqpbackend.NewMetrics(amqpbackend.WithRegisterer(prometheus.DefaultRegisterer))

pub := amqpbackend.NewPublisher(conn, logger,
    amqpbackend.WithPublisherMetrics(metrics),
)
consumer := amqpbackend.NewConsumer(conn, pub, logger,
    amqpbackend.WithConsumerMetrics(metrics),
)
```

Metric contract:

- `amqp_published_total{exchange,routing_key,outcome}`
- `amqp_publish_duration_seconds{exchange,routing_key,outcome}`
- `amqp_consumed_total{queue,outcome}`
- `amqp_handler_duration_seconds{queue,outcome}`

Publish outcomes are `success`, `failed`, `invalid_message`, `too_large`, and
`unroutable`. Consume outcomes are `acked`, `ack_failed`, `decode_error`,
`retry`, `dead_lettered`, `discarded`, `force_discarded`, and
`dlq_publish_failed`. Keep AMQP topology names static and low-cardinality;
never encode tenants, users, request IDs, or payload values into exchange,
routing-key, or queue names.

## NATS Prometheus Metrics

Builder-created NATS publishers are wired with these metrics automatically.
Manual publishers and consumers expose the same stable Prometheus collectors:

```go
metrics := natsbackend.NewMetrics(natsbackend.WithRegisterer(prometheus.DefaultRegisterer))

pub := natsbackend.NewPublisher(conn,
    natsbackend.WithPublisherMetrics(metrics),
)
consumer := natsbackend.NewConsumer(conn, natsbackend.ConsumerConfig{
    Stream:  "EVENTS",
    Durable: "orders",
}, logger,
    natsbackend.WithConsumerMetrics(metrics),
)
```

Metric contract:

- `nats_published_total{exchange,routing_key,outcome}`
- `nats_publish_duration_seconds{exchange,routing_key,outcome}`
- `nats_consumed_total{stream,durable,outcome}`
- `nats_handler_duration_seconds{stream,durable,outcome}`

Publish outcomes are `success`, `failed`, `invalid_message`, and `too_large`.
Consume outcomes are `acked`, `ack_failed`, `retry`, `nak_failed`,
`permanent`, `decode_error`, `handler_panic`, and `term_failed`. Handler
duration outcomes are `success`, `error`, and `panic`. Keep NATS stream,
durable, exchange, and routing-key names static and low-cardinality; never
encode tenants, users, request IDs, or payload values into NATS topology names.

## Redis Stream Prometheus Metrics

`infra/messaging/redisbackend` delegates to `data/stream/redisstream`, so direct
Redis Stream messaging emits the stream package metrics. Use custom registerers
for test isolation or multi-registry setups:

```go
producer := redisstream.NewProducer(redisClient,
    redisstream.WithProducerRegisterer(prometheus.DefaultRegisterer),
)
consumer, err := redisstream.NewConsumer(redisClient, "orders",
    redisstream.WithConsumerRegisterer(prometheus.DefaultRegisterer),
)
```

Metric contract:

- `redis_stream_messages_produced_total{stream}`
- `redis_stream_messages_consumed_total{stream,group}`
- `redis_stream_messages_failed_total{stream,group}`
- `redis_stream_messages_dead_lettered_total{stream,group}`
- `redis_stream_processing_duration_seconds{stream,group}`
- `redis_stream_pending_messages{stream,group}`

`stream` and `group` label values are opaque stable labels generated with
`promutil.OpaqueLabelValue`, so dashboards can group by stream/group without
exposing raw Redis topology names.

## StartConsumers (Convenience)

```go
messaging.StartConsumers(ctx, consumer, bindings,
    map[string]messaging.Handler{
        "order.created":  handleOrderCreated,
        "order.canceled": handleOrderCanceled,
    },
    wg, logger, shutdownFn,
)
// Returns error if any binding lacks a handler — catches config drift at startup.
```

## BufferedPublisher (At-Least-Once)

```go
pub := messaging.NewBufferedPublisher(publisher, conn, logger,
    messaging.WithMaxSize(10_000),
    messaging.WithStateFile("/var/data/buffered.json"), // crash-safe persistence
)
go func() {
    if err := pub.Run(ctx); err != nil {
        logger.Error("buffered publisher stopped", "err", err)
    }
}() // background drain loop

pub.Publish(ctx, "orders", "order.created", msg)
```

- Direct path: publishes immediately if buffer empty + broker healthy.
- Buffer path: appends to buffer on any failure condition.
- Drain loop: every 5s, processes up to 100 messages per cycle.
- State file: atomic write (temp + rename), survives crashes.
- Run loop: start exactly one per publisher; `Run` rejects nil contexts,
  uninitialized publishers, duplicate starts, and restarts after stop.
- Shutdown final drain uses a timeout-bounded detached run context, so broker
  wrappers still receive tenant, trace, logger, and other context values after
  cancellation.

## Transactional Outbox

Use `infra/outbox` when a domain write and downstream publish must succeed
or fail as one logical operation.

```go
store := mypg.NewOutboxStore(pool)
// NewWriter REQUIRES a tx-check predicate — atomicity is the whole point.
writer := outbox.NewWriter(store, requireTx)

err := pool.BeginTxFunc(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
    txCtx := withTx(ctx, tx)
    if err := createOrder(txCtx, tx, order); err != nil {
        return err
    }
    return writer.Write(txCtx, outbox.WriteParams{
        Topic:       "orders",
        RoutingKey:  "order.created",
        MessageID:   order.ID,
        MessageType: "order.created",
        Payload:     payload,
    })
})
```

Run one or more relays as lifecycle components:

```go
relay := outbox.NewRelay(store, publisher, logger,
    outbox.WithFailedRetention(30*24*time.Hour),
    // Order per key, eight keys at once.
    outbox.WithMaxConcurrentPublishes(8),
    outbox.WithPublishKey(func(e outbox.Entry) string { return e.RoutingKey }),
)
runner.Add(relay)
```

The relay polls pending rows in batches and polls again at once after a full
batch, so a backlog drains without waiting for the poll interval. It marks a
batch's published rows with one statement, retries transient failures with
exponential backoff, marks exhausted rows as failed, recovers stale processing rows, and
cleans old published/failed rows on startup plus periodic cleanup ticks. Keep
`WithFailedRetention` long enough for incident review. Delivery is at least once:
a crash re-publishes at most one batch that went out but was not yet marked.
First attempts go out in claim order per relay; a retry goes out when it is due,
after the rows that followed it. `WithPublishKey` publishes by key with a
rolling claim: a key's rows go out one after another, up to
`WithMaxConcurrentPublishes` keys at once, and the relay claims more rows as
soon as half its window (`WithBatchSize`) is done. With n above 1 a slow key
takes one of the n slots and the other keys go on; with the default of 1 keys
go one at a time and a slow key still delays the rest. Rows of a key that is
still being published join its run, which keeps its slot meanwhile;
a failed row holds back the rest of its key until its retry. That order holds
within one running relay, across its claims and retries. The hold lives in the
relay's memory: rows of a key claimed after a restart can overtake an earlier
row still waiting for its retry, and replicas share no holds. A consumer that
needs a strict order across restarts and replicas orders by its own sequence
(package doc, "Delivery and ordering").

Published rows are kept for 10 minutes by default (`WithRetention`). The kit's
migration vacuums `outbox_entries` after a fixed count of dead rows; a long
retention makes every vacuum longer, and the claim reads past dead index
entries until it ends.

With `outbox.WithMetrics(outbox.NewMetrics())` the relay reports how many rows
wait (`outbox_pending_count`) and, over a store that implements
`outbox.OldestPendingObserver` such as `infra/outbox/postgres`, how long the
oldest has waited (`outbox_oldest_pending_age_seconds`; absent over another
store, and until the store first reported). The age is computed at scrape
from the oldest row the relay last read, so it keeps growing while a relay
is wedged; alert on it to catch a few rows that wait long, which the
count misses.

For prompt delivery, call `relay.Wake()` after the transaction has successfully
committed, or when a dedicated PostgreSQL listener receives a committed outbox
notification. Wake is a nonblocking, coalescing scheduling hint; it performs no
database or publisher I/O in the caller. A hint received during a poll retains one
additional poll. Keep periodic polling enabled: disconnected listeners and lost
notifications must recover from durable rows, not from the hint stream.

In a multi-process deployment, a direct call wakes only that process's relay.
Give the writing stores `outboxpostgres.WithNotify(channel)`: `Insert` sends a
notification on the channel in the entry's transaction, delivered at commit.
Run `outboxpostgres.Listen(ctx, pool, channel, relay.Wake)` as a background task
of the relay's process: it holds a LISTEN connection of its own, wakes the relay
per notification and after every (re)connect, connects again after
`WithListenRetry` (1 s) when the connection fails, and returns nil when ctx
ends. Never treat a hint as an acknowledgement or an authorization decision.

For a Postgres relay that currently serves only selected destinations, configure
the maintained store before creating the relay:

```go
store := outboxpostgres.NewWithOptions(pool, outboxpostgres.WithClaimRoutes(
    outboxpostgres.ClaimRoute{Topic: "events", RoutingKey: "active-consumer", MessageType: "record.changed", SchemaVersion: 1},
    outboxpostgres.ClaimRoute{Topic: "organization-events", RoutingKey: "active-consumer", MessageType: "organization.changed", SchemaVersion: 1},
))
```

These are exact four-field tuples, not independent allowlists or wildcard routes.
Schema version zero selects only legacy unversioned entries. Selection
runs before `LIMIT` and `FOR UPDATE SKIP LOCKED`, so older deferred destinations
cannot fill a batch or consume attempts. Omitting the option claims all routes;
an explicitly empty, invalid or over-256-tuple selection panics at construction.
The same selection scopes pending counts, stale recovery, and published/failed
retention, so this relay cannot reset or prune another route. Inserts remain
unfiltered; outcomes still require the original owned claim token. This is not an
authorization boundary. Keep a separate writer store or explicit unfiltered
operator store when table-wide maintenance is intended. Do not return a
successful publish merely to defer a row.
`New(pool)` is `NewWithOptions(pool)` without options: it claims every route.

### Tables in a chosen schema

By default the store, the inbox and `Migrations` name `outbox_entries` and
`inbox_entries` without a schema, so they land in and resolve against
whatever `search_path` gives. To keep them in a schema of their own, migrate
with `MigrationsInSchema` and give the store and the inbox the same schema:

```go
dir, err := outboxpostgres.MigrationsInSchema("outbox") // the schema must exist
if err != nil {
    return err
}
sub, _ := fs.Sub(dir, "migrations")
if _, err := migrate.Up(ctx, sqlDB, migrate.Config{Dir: sub, TableName: "outbox.goose_db_version"}); err != nil {
    return err
}
store := outboxpostgres.NewWithOptions(pool, outboxpostgres.WithSchema("outbox"))
inbox := inboxpostgres.New(pool, inboxpostgres.WithSchema("outbox"))
// or outboxpostgres.NewInbox(pool, outboxpostgres.WithInboxSchema("outbox"))
```

`MigrationsInSchema` puts the schema first on each migration's `search_path`
for that migration's transaction only and fails the migration when the schema
does not exist (PostgreSQL would skip it and create the tables in `public`);
migrations marked `NO TRANSACTION` are refused. Give `migrate.Config` a
schema-qualified `TableName`, so the version table does not depend on the
session's `search_path` either. The options name the table as `"schema".outbox_entries` in every
statement, so the sessions need no `search_path` setting. Grant the service
login `USAGE` on the schema and the table privileges it uses.

## Transactional Inbox

Use `infra/inbox/postgres` at an at-least-once consumer boundary when the
delivery receipt, local writes, and optional outbox records must commit
together. `Process` starts the transaction; it returns `Duplicate: true` for
an already committed `(consumer, messageID)` and does not invoke the handler.

```go
inbox := inboxpostgres.New(pool)
store := outboxpostgres.New(pool)
writer := outbox.NewWriter(store, outboxpostgres.RequireTx)

result, err := inbox.Process(ctx, "orders.billing", delivery.ID, func(txCtx context.Context) error {
    tx, _ := outboxpostgres.TxFromContext(txCtx)
    if _, err := tx.Exec(txCtx, `INSERT INTO billing_projection ...`); err != nil {
        return err
    }
    return writer.Write(txCtx, outbox.WriteParams{
        Topic: "orders", RoutingKey: "billing.completed",
        MessageID: delivery.ID, MessageType: "BillingCompleted", Payload: payload,
    })
})
if err != nil {
    return err // do not ACK: the broker may redeliver
}
if result.Duplicate {
    return nil // ACK: this consumer already committed the delivery
}
return nil // ACK only after this successful return
```

Inside a caller's wider transaction (ctx from `infra/sqldb/pgx`
`Pool.InTx`, or a `pgx.Tx` put in with `outboxpostgres.WithTx`), `Process`
and `ProcessInTx` run the claim and the handler in a savepoint of it, like
any nested `InTx`: a handler error rolls back both, so a caller that goes on
keeps no claim for work that did not happen, and the caller commits or rolls
back the rest. `ProcessInTx` refuses a ctx without a transaction. Run `PruneBefore` as a scheduled retention task and monitor the
retained receipt count. `Inbox.HealthCheck()` is critical readiness because a
consumer must not ACK without durable receipts; the default Prometheus metrics
are `inbox_processed_total`, `inbox_duplicates_total`, and
`inbox_failures_total` (none use untrusted delivery labels). This provides effectively-once local effects, not
exactly-once effects against external systems.

## Debug HTTP Handlers (AMQP)

For development environments, `amqpbackend/debughttp` provides HTTP handlers to test messaging flows without a RabbitMQ client. Always mount them through `debughttp.Guard`; the guard only opens in the literal `development` environment and requires an authenticator.

```go
import "github.com/bds421/rho-kit/infra/messaging/amqpbackend/debughttp/v2"

debugAuth := debughttp.BasicAuth(map[string]string{
    cfg.DebugUser: cfg.DebugPassword,
})

// Dispatch a message directly to a consumer handler (bypasses RabbitMQ):
mux.Handle("POST /debug/consume", debughttp.Guard(
    cfg.Environment,
    debugAuth,
    debughttp.ConsumeHandler(cfg.Environment, debughttp.BasicAuth(map[string]string{"op": secret}), handlers, logger),
))

// List registered consumer message types:
mux.Handle("GET /debug/consume/types", debughttp.Guard(
    cfg.Environment,
    debugAuth,
    debughttp.ConsumeTypesHandler(handlers),
))

// Publish a message to a RabbitMQ exchange via REST:
mux.Handle("POST /debug/publish", debughttp.Guard(
    cfg.Environment,
    debugAuth,
    debughttp.PublishHandler(cfg.Environment, debughttp.BasicAuth(map[string]string{"op": secret}), amqp.Publisher(infra), []string{"orders"}, logger),
))
```

## Environment Variables

Configure via URL (takes precedence) or individual fields:

| Variable | Required | Default | Notes |
|---|---|---|---|
| `RABBITMQ_URL` | No* | — | Full AMQP URL, takes precedence over individual fields; prefer `amqps://` |
| `RABBITMQ_HOST` | No* | — | Hostname (used when RABBITMQ_URL is not set) |
| `RABBITMQ_PORT` | No | `5672` | Port |
| `RABBITMQ_USER` | No | `guest` | Username |
| `RABBITMQ_PASSWORD` | No | `guest` | Password (supports `_FILE` suffix for Docker secrets) |
| `RABBITMQ_VHOST` | No | `/` | Virtual host |

*Either `RABBITMQ_URL` or `RABBITMQ_HOST` must be set.

Loaded via `amqpbackend.LoadFields()`. Use `cfg.RabbitMQ.AMQPURL()` to get the resolved URL. Credentials are redacted in logs.

## Anti-Patterns

- **Never** ACK messages on transient errors — return the error so retry/DLX handles it.
- **Never** use plaintext AMQP in production — use `amqps://` or Builder TLS; `WithoutTLS()` is only for explicit local/test opt-in.
- **Never** lower broker TLS below TLS 1.2 — AMQP and NATS custom TLS configs are cloned and validated.
- **Never** put NATS credentials in the URL — use typed auth fields so logs stay redacted.
- **Never** use `apperror.Permanent` for transient failures — it skips all retries.
- **Never** create Publisher/Consumer outside the Router closure — the connection may not be ready.
- **Never** share AMQP channels across goroutines — Publisher serializes internally.
- **Never** forget to `Stop(ctx)` the broker `Connector` on shutdown — leaks channels and connections.
- **Never** call `amqpbackend.NewPublisher`/`NewConsumer` when using the Builder — use `amqp.Publisher(infra)`/`amqp.Consumer(infra)` instead.

## Testing

```go
//go:build integration

import kittestamqp "github.com/bds421/rho-kit/testing/kittest/v2/amqp"

func TestMessaging(t *testing.T) {
    url := kittestamqp.Start(t) // shared container per process
    exchange := "test-" + strings.ReplaceAll(t.Name(), "/", "-")
    // Use unique exchange/queue names per test — broker state leaks between tests.
}
```

Import path: `testing/kittest/v2/amqp` (package `amqp`, func `Start(t)`).

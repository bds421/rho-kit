# Observability - Health, Metrics, Tracing, Profiling

Packages: `observability/health`, `observability/redmetrics`, `observability/runtimemetrics`, `observability/slo`, `observability/pprof`, `observability/tracing`, `observability/logattr`, `observability/promutil`, `observability/auditlog`, `observability/auditlog/postgres`

Snippet status: Go blocks in this recipe are illustrative fragments unless
explicitly introduced as generated or executable code. Buildable golden-path
evidence lives in `cmd/kit-new` scaffold tests and `examples/agentic-service`.

## When to Use

| I need to... | Use |
|---|---|
| Expose readiness and dependency status | `observability/health`, `httpx/healthhttp` |
| Collect HTTP/gRPC request RED metrics | `observability/redmetrics` |
| Export Go runtime metrics | `observability/runtimemetrics` |
| Check latency/error-rate SLOs | `observability/slo` |
| Add internal-only profiling endpoints | `observability/pprof` |
| Initialize OpenTelemetry tracing | `observability/tracing` |
| Add consistent log attributes | `observability/logattr` |
| Register Prometheus collectors safely | `observability/promutil` |
| Persist structured audit events | `observability/auditlog` |
| Start from production dashboard/runbook templates | `observability/dashboards`, `docs/ai/runbooks` |

## Tracing

Use `app/tracing.Module` for Builder services:

```go
app.New("orders", version, cfg.BaseConfig).
    With(tracing.Module(tracing.Config{
        ServiceName:    "orders",
        ServiceVersion: version,
        Environment:    cfg.Environment,
        Endpoint:       "otel-collector:4317",
        SampleRate:     0.05,
        Compression:    "gzip",
    }))
```

`tracing.Config.Validate` runs in `tracing.Init` and `Builder.Validate`.
When `Endpoint` is set, `ServiceName` is required. `Endpoint` must be
`host[:port]`, not a URL, and it must not contain credentials, path, query,
or fragment components. OTLP exporter headers are treated as secret-bearing:
logs expose only whether headers are configured, and `Init` snapshots the
header map before exporter setup. Set `Insecure: true` only for local collectors
or trusted sidecar hops where plaintext is intentionally accepted. For a
collector behind mutual TLS, set `TLS` to a client config:
`netutil.ReloadingClientTLS(src)` verifies the collector against the
source's CAs and presents its client certificate, read again on every
handshake, so a renewed certificate is used from the next connection. `Init`
clones `TLS` with a TLS 1.3 floor and refuses `InsecureSkipVerify` unless a
peer verifier replaces the verification; `Insecure` and `TLS` together fail
validation.

Keep `EnableBaggage` off unless every downstream service treats baggage as
untrusted input. Baggage propagates arbitrary key/value pairs and is easy to
leak into logs.

## Health

Builder services expose internal readiness through `/ready` on the internal
listener. Add dependency checks through Builder methods or `AddHealthCheck`:

```go
b.AddHealthCheck(health.DependencyCheck{
    Name: "search",
    Check: func(ctx context.Context) string {
        if err := searchClient.Ping(ctx); err != nil {
            return health.StatusUnhealthy
        }
        return health.StatusHealthy
    },
})
```

Check names must be stable, low-cardinality identifiers. Do not include
tenant IDs, request IDs, hostnames that change per deploy, or user input.
Use `health.OpaqueCheckName("search", rawEndpoint)` when a check needs a
stable disambiguator for a topology-bearing value without exposing the value.

## Metrics

Metrics constructors accept a `prometheus.Registerer` option where practical.
Use a custom registry in tests to avoid duplicate collector registration:

```go
reg := prometheus.NewRegistry()
metrics := redmetrics.NewHTTP(redmetrics.WithHTTPRegisterer(reg))
mw := metrics.Middleware(func(r *http.Request) string { return r.URL.Path })
```

Use `promutil` helpers when registering collectors from shared libraries so
duplicate registrations degrade predictably instead of panicking in process
startup.
Use `promutil.OpaqueLabelValue("queue", rawQueueName)` for metric labels
derived from Redis keys, storage resources, hosts, or other topology-bearing
identifiers. The resulting label is stable but not cleartext; keep the source
dimension low-cardinality anyway.
`redmetrics.HTTPLatencyBuckets()` and `redmetrics.BatchDurationBuckets()`
return detached default bucket slices; custom bucket options clone their input
so caller-side slice mutation cannot alter registered histograms.

## Dashboards And Runbooks

The v2 dashboard bundle lives under `observability/dashboards/` and is
validated by `.github/workflows/dashboards.yml`. Grafana JSON dashboards cover
HTTP RED, gRPC RED, DB pool, Redis, Outbox, direct AMQP, HTTP rate limits,
direct NATS JetStream, direct Redis Streams, Storage overview,
provider-specific S3/GCS/Azure/SFTP storage panels, Go runtime, and service
overview. Prometheus rules cover latency, availability, saturation, messaging,
rate limiting, recording rules, and SLO templates. Alert `runbook_url`
annotations point to the matching pages under
`docs/ai/runbooks/`.

Keep dashboard changes paired with the metric contract they depend on. A new
collector or label dimension should update the dashboard, runbook, and alert
rules in the same change so operators do not receive panels or alerts that
cannot be explained from the docs.

## Audit Events

`observability/auditlog` owns the `Store` and `Logger` contracts for structured
audit events. `NewMemoryStore` is for tests and local demos only. Production
services use `observability/auditlog/postgres`, which implements the full Store
contract (advisory-lock-serialised `AppendChained`, append-order `RangeChain`
for `Logger.VerifyChain`, signed-cursor `Query` pagination, `LastHMAC` for
operator tooling). Apply its schema with `kit-migrate publish --to=./migrations
auditlog`. `Filter.Search` matches actor, action, resource and metadata values
as a case-insensitive substring (`auditlog.SearchText`); the Postgres store
keeps that text in `search_text` with a pg_trgm GIN index, so its migrations
need a role that may create the trusted `pg_trgm` extension (or the extension
already installed on the search_path). The index migration runs outside a
transaction (`CREATE INDEX CONCURRENTLY`) and the backfill commits in batches,
so appends keep running. `search_text` is not in the HMAC input; `RangeChain`
compares it with the event's content, so an edited row fails `VerifyChain`.
Use `LogE` when the originating action must fail if the audit append fails.
Inside `Pool.InTx` only a success appended before the commit can fail the
change; refusals, failures and successes deferred past the commit surface
only as drops (log, counter, `WithOnDrop`). A service that must fail on
those logs them outside `InTx` or acts in `WithOnDrop`. Inside `infra/sqldb/pgx` `Pool.InTx` (the Postgres store is an
`auditlog.TxHooks`), `LogE` queues the event and returns nil:

- A success event is appended in the transaction right before it commits
  (`pgxbackend.BeforeCommitLast`, after all other work queued with
  `BeforeCommit`), as its last statement, so the chain lock is held only
  from that append to COMMIT and no row lock is taken after it; the entry
  commits or rolls back with the change, and a failed or timed-out append
  rolls the change back and is returned by `InTx`. No `postgres.WithTx` is
  needed. If the chain head is sealed by a key this replica lacks
  (`ErrChainHeadUnknown`), or the transaction is not READ COMMITTED
  (`postgres.ErrNotReadCommitted`, an `auditlog.ErrCannotJoin`), the append
  does not wait or fail inside the transaction: the entry is appended right
  after the change commits (not after a rollback), with
  `auditlog.WithUnknownHeadRetry`, so in that case it is written after the
  change, not with it.
- A denied or failed event is appended right after the outermost
  transaction ends (`pgxbackend.AfterEnd`), on commit and on rollback alike,
  on the connection it released, so it stays when the change rolls back and
  no second connection is taken while the transaction holds one.

A failed before-commit append rolls the change back and is returned by
`InTx`. A failed after-end append (a refusal or failure, or a success
deferred by `ErrChainHeadUnknown` or `ErrCannotJoin` whose retry fails too)
is logged and counted as a drop (`WithDroppedCounter`, `WithOnDrop`) but not
returned: `InTx` answers with the transaction's own outcome, so a request
does not report a committed change as failed and a job does not retry it.
Watch the drop counter for these. A crash between the end of
the transaction and an after-end append loses that entry, and a COMMIT that
fails, also one whose outcome is unknown because the connection was lost,
drops an entry queued for after the commit, though the change may have
committed. Every event keeps the time it was logged; the chain holds the
order of the appends. `WithUnknownHeadRetry(d)` waits `d` and tries once
more for appends outside a transaction; set
`pgxbackend.Config.AfterEndTimeout` above `d`. An outermost `InTx` whose
queued append waits returns up to `min(d, AfterEndTimeout)` later.

For a transaction begun elsewhere, pass `postgres.WithTx(ctx, tx)`: a success
event is appended at once inside that READ COMMITTED transaction (another
isolation is refused), and the chain lock is held until it ends, so log it
as the last statement before COMMIT. A denied or failed event then appends
at once on its own; log it before the success entry or outside the change,
because after a joined append it fails at once with `ErrChainHeld`. An
append waits for the chain lock at most `postgres.WithLockTimeout` (5 s), and
a unique index on `prev_hmac` refuses a fork; its migration stops on a chain
that already forked. `Log` is best-effort and reports drops through logs,
`WithDroppedCounter`, and `WithOnDrop`.

To write something with each entry, such as an outbox row that tells the
readers of the log, pass `postgres.WithAppendHook(func(ctx, tx, event)
error)`: it runs after the insert in the append's transaction, the Store's
own or the joined one, so its write commits with the entry; its error fails
the append.

To keep `audit_log_events` and `audit_log_retention` in a schema of their
own instead of whatever `search_path` resolves, migrate with
`postgres.MigrationsInSchema("audit")` (the schema must exist; give
`migrate.Config` a schema-qualified `TableName`) and build the store with
`postgres.New(pool, postgres.WithSchema("audit"))`, which names the tables
as `"audit".audit_log_events` in every statement, so the sessions need no
`search_path`. Each migration puts the schema first on its `search_path`:
for its transaction, or, for one marked `NO TRANSACTION`, for the session
until it ends with `RESET search_path`. pg_trgm, when the migration creates
it, lands in that schema too.

Use `httpx/middleware/auditlog` for request-level HTTP audit capture. Configure
the same trusted proxy CIDRs as access logging so `IPAddress` is derived from
the same trust boundary. The middleware keeps the request trace context while
detaching from client cancellation, so audit entries retain trace correlation
without being dropped on disconnect.

`Event.Metadata` is copied on logger and memory-store boundaries. Still keep it
small and do not place raw credentials, bearer tokens, cookies, or payment data
in audit metadata.

## Profiling

`observability/pprof` is for internal listeners only. Do not mount pprof on
public routers. In Builder services, keep profiling behind the internal
operations address and network policy. `pprof.Handler()` and `pprof.Mount()`
default to loopback-only access; use `MountWith(..., pprof.WithAuth(...))` for
authenticated non-loopback internal listeners, or `WithUnsafePublicMount()` only
when an external control plane already enforces access.

## Anti-Patterns

- **Never** put user IDs, tenant IDs, request IDs, or raw route parameters in metric names or high-cardinality labels.
- **Never** expose `/metrics`, `/ready`, or pprof handlers on a public listener without explicit network isolation.
- **Never** configure tracing with a URL endpoint; use `host[:port]`.
- **Never** enable Baggage propagation as a default.
- **Never** ignore tracing fallback in production; wire `OnInitFallback` to an alert or audit signal when collector reachability is required.
- **Never** use `auditlog.NewMemoryStore()` as a production audit store.
- **Never** write secrets, cookies, bearer tokens, or payment data to audit metadata.

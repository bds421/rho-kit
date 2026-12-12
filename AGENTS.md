# Kit — Go Service Toolkit

**Repo:** `github.com/bds421/rho-kit` (multi-module monorepo, 120 Go modules: 115 at the `/v2` path suffix plus the 5 internal `tools/*` helper modules)
**Go:** 1.27+ | **License:** Apache 2.0

Shared infrastructure library for rho platform microservices. Provides secure-by-default, composable packages so services focus on domain logic.

Snippet status: command blocks are executable from the repository root unless
noted otherwise. The Go block below is an illustrative golden-path shape; the
buildable paths are `cmd/kit-new` scaffolds and `examples/agentic-service`.

## Public and generic

rho-kit is a public, generic toolkit. Code, tests, docs, examples, commit
messages and tags name no company, product, host, customer or person, and
carry no internal endpoints, IP addresses, keys or host names and no
operating procedures of one organisation. Examples use `example.com`,
`example.invalid` and `urn:example:*`. Behaviour one product needs belongs
in that product; the kit offers an option for it, not a hard-wired default.

## Commands

```bash
make test          # unit tests
make test-race     # race detector
make test-integration # Docker-backed integration tests
make test-cover    # coverage report
make lint          # golangci-lint v2, .golangci.yml, over every workspace module
make vulncheck     # govulncheck
make check-dependency-allowlist # direct external Go dependency policy
make check-dependency-boundaries # keep heavy SDKs behind adapters/test helpers
make check-publishable # pre-tag Go module release invariants
make check-dashboards # Grafana JSON + Prometheus rule validation
make release-candidate # full local pre-release quality gate
make fmt           # gofmt -s
make tidy          # go mod tidy
```

Integration tests require Docker and the `integration` build tag:
```bash
go test -tags integration ./...
```

A branch and its review run `make lint test` only. The integration suite
runs once on merged `main`, before a release.

## Golden Path

Every service is wired through `app.Builder`; the pattern, its notes and
the adapter rules are in [README.md → Golden path](README.md#golden-path-app).
The buildable, copy-paste-ready references are the `cmd/kit-new` scaffolds
and `examples/agentic-service`.

For services that outgrow the Builder (custom transports, non-standard shutdown ordering), use `lifecycle.Runner` + `config.Load` directly. See the "Manual Wiring" section in [docs/ai/bootstrap.md](docs/ai/bootstrap.md). New downstream services should also read [docs/ai/adoption.md](docs/ai/adoption.md) for the `go.mod` and common-mistakes checklist.

## Service Pattern Decision Tree

The "Package Decision Tree" below maps a SINGLE requirement
("I need to validate a JWT") to one package. This section
maps an entire SERVICE SHAPE to the canonical kit composition,
so a coding agent starting from "build me a webhook
receiver" lands on the right 5–10 packages without reading the
whole catalog.

| Building this kind of service... | Start from | Compose these packages |
|---|---|---|
| **Public-facing HTTP/JSON API** (orders, accounts, products) | [examples/api-gateway](examples/api-gateway) | `app.Builder` + `apphttp.Module` + `jwt.Module` + `ratelimit.IP` + `httpx/middleware/idempotency` + `data/idempotency/pgstore` (or `redisstore`) + `resilience/circuitbreaker` + `resilience/retry` for downstreams |
| **B2B webhook receiver** (Stripe, GitHub, etc. push to us) | [examples/webhook-receiver](examples/webhook-receiver) | `signedrequest.Middleware` + `signedrequest.NewMemoryNonceStore` (or Redis) + `httpx/middleware/idempotency` + `data/idempotency/pgstore` + typed JSON handler + optionally `infra/outbox` for crash-safe downstream dispatch |
| **Async background worker** (consumes a queue, processes, retries) | [examples/background-worker](examples/background-worker) | `messaging.TypedSubscription[T]` + a backend Consumer (`amqpbackend` / `kafkabackend` / `natsbackend` / `redisbackend`) + `resilience/circuitbreaker` + `resilience/retry` + `runtime/lifecycle.Runner` (or `app.Builder.WithoutPublicServer()` for an internal-health-only worker) |
| **Browser real-time** (live updates, presence, chat) | [examples/realtime-broadcast](examples/realtime-broadcast) | `realtime/centrifuge.NewNode` + `security/jwtutil.Provider` + `centrifuge.WithChannelClassifier` + `lifecycle.Component` wiring + `centrifuge.WithBackend(centrifuge.RedisBackend(...))` for multiple replicas + `centrifuge.WithAllowedOrigins(...)` behind a reverse proxy |
| **Browser/BFF OIDC application** (server-side login session) | manual wiring on `app.Builder` | `app/oidc.Module` + `auth/oauth2/redis.New` for durable session/state + `security/identity.Principal`; use `app/jwt.Module` instead for a resource API |
| **Multi-step transactional workflow** (saga: reserve → charge → ship → compensate on fail) | [examples/saga-coordinator](examples/saga-coordinator) | In-memory: `runtime/saga.Run` + `data/idempotency.Store` (pgstore in prod) + `data/lock/pgadvisory.AcquireTx` + optionally `infra/outbox` for crash-safe step-event dispatch. Durable (crash-recovery, multi-replica): `runtime/saga.DurableExecutor` + `data/saga/pgstore.New` |
| **gRPC service** (internal RPC, server-streaming) | manual wiring on `app.Builder` | `app/grpc.Module` + `grpcx/interceptor.MaxConcurrentStreamsServer` + `grpcx/interceptor.StreamIdleTimeout` + `resilience/retry` for downstream clients |
| **Leader-elected periodic job** (cron-on-one-replica only) | manual wiring | `runtime/cron.Scheduler` + `cron.WithLeaderGate(elector.IsLeader)` + `infra/leaderelection/{pgadvisory \| k8slease \| etcd \| redislock}` |
| **High-fanout HTTP gateway** (one request fans to N downstreams under a shared SLO) | extend `examples/api-gateway` | Add `resilience/timeoutbudget.New(ctx, totalSLO)` at request entry + `resilience/bulkhead.New(downstream, max)` per downstream + the api-gateway core composition |
| **Background AI-tooling service** (MCP server, tool dispatch with budget + approval) | [examples/agentic-service](examples/agentic-service) | `httpx/mcp.NewServer` + `data/budget` + `data/approval` + `data/actionlog` + `httpx/middleware/tenant` |
| **Postgres-backed CRUD with row-level multi-tenancy** | manual wiring | `app/postgres.Module` + `infra/sqldb/pgx` pool + `core/tenant.Scope` + `data/tenant.WhereClause` + `core/validate` |

For every row, the linked example is the canonical starting
point — it compiles, has a smoke test, and is checked by
`kit-doctor`. Production wiring substitutes the example's
in-memory stores for the persistent equivalents documented in
the example's README.

### Wiring discipline that applies to every shape

These ALWAYS belong in the composition, regardless of which
row you start from:

- **`app.Builder`** is the canonical bootstrap — every example
  uses it (the smoke tests bypass it for testability, NOT
  because Builder is optional). The Builder's startup
  validator (TLS / JWT issuer-audience / internal-host
  loopback / sslmode) is the fail-loud guardrail you want.
- **`observability/logattr`** is the canonical log-field
  vocabulary — see [docs/LOGGING_CONVENTIONS.md](docs/LOGGING_CONVENTIONS.md)
  for the field contract and incident-query examples.
- **`core/redact.WrapError`** wraps every cross-boundary
  error — never `fmt.Errorf` raw inner errors across an HTTP
  / gRPC / messaging boundary.
- **Run `kit-doctor` before merging** — catches the dozen
  most-common misuses (missing JWT claims, idempotency
  in-memory in production, missing rate-limit, etc.). Its `-format=json`
  output is the versioned `rho-kit-doctor/v1` CI report. The
  report inventories inline suppressions, including owner/reason/review and
  security-posture metadata when supplied; see [the incremental CI
  baseline](docs/ai/ci.md).
- **Run `kit-catalog -report -required-version vX.Y.Z`** at the fleet level when a kit version
  changes — answers "which services pin which kit modules
  where" without grep.

## Package Decision Tree

> **Import paths.** All packages are at `github.com/bds421/rho-kit/<table-path>/v2` (the `/v2` suffix is mandatory per Go module versioning).

| I need to... | Use | Recipe |
|---|---|---|
| Bootstrap a service | `app` (Main, Builder, Infrastructure) | [bootstrap](docs/ai/bootstrap.md) |
| Serve HTTP with middleware | `httpx`, `httpx/middleware/stack` | [http](docs/ai/http.md) |
| Authenticate requests (JWT) | `httpx/middleware/auth`, `security/jwtutil` | [http](docs/ai/http.md) |
| Rate-limit requests (one instance, or all through `WithShared` / `app/ratelimit.WithRedis`) | `httpx/middleware/ratelimit` | [http](docs/ai/http.md) |
| Typed HTTP handlers (reduce boilerplate) | `httpx.JSON[Req,Resp](logger, func(ctx, *http.Request, Req) (Resp, error))`; siblings `JSONNoBody[Resp](logger, func(ctx, *http.Request) (Resp, error))`, `JSONStatus[Req,Resp](logger, func(ctx, *http.Request, Req) (int, Resp, error))`, `JSONNoBodyStatus[Resp](logger, func(ctx, *http.Request) (int, Resp, error))`, `NoContent(logger, func(ctx, *http.Request) error)`. Mux-bound wrappers: `httpx.Handle/HandleNoBody/HandleStatus/HandleNoBodyStatus`. | [http](docs/ai/http.md) |
| Serve part of an OpenAPI contract per run (an extension marks the operations, e.g. `x-profile`) | `httpx/openapifilter` (`Filter{Extension, Keep}.Spec/Apply` drops the operations, empty paths, unused tags and components only they reached; `NewRoutes(spec, base)` as the oapi-codegen `BaseRouter` registers only kept operations, `Missing()` lists those no handler registered; `Unknown` holds a contract's marks to known values) | [httpx/openapifilter](httpx/openapifilter/doc.go) |
| Idempotent HTTP requests | `httpx/middleware/idempotency` (`WithRefusal` writes its refusals in the service's format, by `Reason`) | [http](docs/ai/http.md) |
| Compress HTTP responses (gzip) | `httpx/middleware/compress` (opt-in via `stack.WithCompress()`; pluggable `Encoder` admits brotli/zstd) | [http](docs/ai/http.md) |
| Decode zstd from untrusted senders | `codec/zstd` (`NewDecoder(Limits{MaxSize, MaxRatio, Concurrency})`; a bomb fails with `ErrTooLarge` before allocating) | [codec/zstd](codec/zstd/doc.go) |
| Serve a built web app (SPA) | `httpx/webapp` (precompressed files, immutable hashed assets) with `stack.WithStaticPaths` | [http](docs/ai/http.md) |
| Stream large uploads and downloads past the buffering request timeout, with idle, minimum-rate and total deadlines per route | `stack.WithStreamingRoutes(stack.StreamingRoute{Pattern, Timeout, Idle, MinRate})` | [http](docs/ai/http.md) |
| Bound the requests a server works on at once; past the limit wait briefly, then 503 with Retry-After (WebSocket, streaming and static routes excluded) | `app/http.WithInFlightLimit(bulkhead.New("api", n, bulkhead.WithMaxQueueWait(d), bulkhead.WithMaxQueue(m)))` after the rate limit, with `stack.WithBodyDeadline(idle, minRate)`; `httpx/middleware/inflight` | [http](docs/ai/http.md) |
| Distributed locking | `data/lock/redislock` | [redis](docs/ai/redis.md) |
| Fan-out N tasks concurrently | `runtime/concurrency` (FanOut, FanOutSettled) | [utilities](docs/ai/utilities.md) |
| Bound work at once in all and per key, waiting or refusing at once | `runtime/concurrency.KeyedSlots` (`Acquire(ctx, key)` waits, `TryAcquire(key)` returns `release, ok` without waiting) | [utilities](docs/ai/utilities.md) |
| Bound work at once per key across instances (leases in Redis) | `data/lock/redislock.Slots` (`TryAcquire(ctx, key)` returns `release, ok, err`) | [redis](docs/ai/redis.md) |
| Composable lifecycle | `runtime/lifecycle` (Runner, Component) | [utilities](docs/ai/utilities.md) |
| Typed context keys | `core/contextutil` | [utilities](docs/ai/utilities.md) |
| Struct-tag config loading; settings read one by one with every error reported at once | `core/config` (`Load`; `Parser` with `Int`, `Bool`, `Float64`, `PositiveInt` and `Fail(err)` for the caller's own checks, then `Err`) | [bootstrap](docs/ai/bootstrap.md) |
| Explicit middleware chains | `httpx/middleware/stack` (Chain) | [http](docs/ai/http.md) |
| Store/retrieve files; read part of one at any offset (a zip as one object) | `infra/storage` + backend (s3/azure/gcs/sftp/local); `AsRangeReader` (`GetRange` on s3/local/mem, the hooks decorator and the encryption wrapper), `OpenReaderAt` for an `io.ReaderAt` pinned to the version it opened | [storage](docs/ai/storage.md) |
| Multi-disk file storage | `infra/storage` (Manager) | [storage](docs/ai/storage.md) |
| Encrypt files at rest (streaming, any size; truncation, reordering and tampering fail with `ErrInvalidCiphertext`); read a range of one, decrypting only its segments (`GetRange`); delete and list them without the key (`WithoutKey`) | `infra/storage/encryption` | [storage](docs/ai/storage.md) |
| Scan uploaded files for malware | `infra/storage/storagehttp/uploadsec` + `infra/storage/storagehttp/uploadsec/clamav` | [storage](docs/ai/storage.md) |
| Publish/consume AMQP messages | `infra/messaging/amqpbackend` (Publisher, Consumer) | [messaging](docs/ai/messaging.md) |
| Publish/consume Kafka messages | `infra/messaging/kafkabackend` (Publisher, Subscriber) | [messaging](docs/ai/messaging.md) |
| Publish/consume Redis Streams | `infra/messaging/redisbackend` (Publisher, Consumer) | [messaging](docs/ai/messaging.md) |
| Buffered message delivery | `messaging.BufferedPublisher` | [messaging](docs/ai/messaging.md) |
| Bound message size per route | `messaging.MessageSizeLimiter`, `amqp.WithMessageSizeLimiter` / `nats.WithMessageSizeLimiter` | [messaging](docs/ai/messaging.md) |
| Cache data (single instance) | `data/cache` (MemoryCache) | [utilities](docs/ai/utilities.md) |
| Cache data (shared/distributed) | `data/cache/rediscache` | [redis](docs/ai/redis.md) |
| Event streaming (fan-out) | `data/stream/redisstream` | [redis](docs/ai/redis.md) |
| Task queue (single consumer) | `data/queue/redisqueue` | [redis](docs/ai/redis.md) |
| Cross-service messaging | `infra/messaging` interfaces + backend | [messaging](docs/ai/messaging.md) |
| Connect to PostgreSQL | `infra/sqldb`, `infra/sqldb/pgx` (`Config.Tracer` traces every statement of the pool) | [database](docs/ai/sqldb.md) |
| Call another module's service inside a transaction on the same connection; fail a test that takes a second connection inside one | `infra/sqldb/pgx` (`Pool.InTx` nests as a savepoint, `Pool.Querier(ctx)` as sqlc's DBTX, `TxFromContext` for River's `InsertTx`, `BeforeCommit` and `BeforeCommitLast` for work right before COMMIT, `AfterEnd` for work after it, `Config.RefuseNestedAcquire`) | [database](docs/ai/sqldb.md) |
| Retry only the database errors that pass, set aside work that fails on its own data | `infra/sqldb/pgx.IsTransient` (context ended, connection, timeout, never sent, SQLSTATE classes 08, 40, 53, 57, 58) | [database](docs/ai/sqldb.md) |
| Route reads to Postgres replicas (primary + N replicas, round-robin, auto failover) | `infra/sqldb/readreplica` (RoutingPool, `Acquire(..., WithReadOnly())`) | [database](docs/ai/sqldb.md) |
| Retry transient failures, with full jitter and an HTTP answer's Retry-After | `resilience/retry` (`Policy.FullJitter`, `StatusError{Status, RetryAfter}`) | [resilience](docs/ai/resilience.md) |
| Protect against cascading failure; a breaker per host or key, bounded | `resilience/circuitbreaker` (`NewKeyed`) | [resilience](docs/ai/resilience.md) |
| Seal a credential or token at rest, bound to its record | `crypto/envelope.NewBox` over `crypto/envelope/kekstatic` or a KMS adapter |
| Seal in one process what only another opens (the sealer holds a public key) | `crypto/envelope/kekhpke` (`NewSealer(id, pub)`, `NewKEK(id, priv)` over `crypto/hpke` keys, X-Wing or X25519; `ParsePrivateKeyPEM`/`ParsePublicKeyPEM` for openssl keys); `envelope.WithOlder(current, older...)` opens what another kind of KEK sealed | [security](docs/ai/security.md) |
| Rotate a sealing key without losing what it sealed; re-wrap a stored column under the new key (batched, idempotent, resumable, a concurrent write wins) | `kekstatic.KEK.AddKey`/`Rotate`, `envelope.KeyID`, `Encryptor.Rewrap`; `envelope.RewrapColumn(ctx, column, kek)` over `crypto/envelope/pgcolumn/v2` (`New(querier, Spec{Schema, Table, Key, Value, Where})`, `Where` for a column whose rows are under different KEKs) | [security](docs/ai/security.md) |
| Sign/verify webhooks (HMAC) | `crypto/signing` | [security](docs/ai/security.md) |
| Verify JWTs (JWKS) | `security/jwtutil` | [security](docs/ai/security.md) |
| Revoke JWTs after logout | `security/jwtutil/revocation` | [security](docs/ai/security.md) |
| OAuth2 / OIDC relying-party client (login via Auth0 / Keycloak / Cognito / Google / Okta) | `app/oidc` + `auth/oauth2/redis` for multi-replica browser sessions (PKCE, state/nonce CSRF guards, `/oauth/*` routes); use raw `auth/oauth2` for custom mounts; `auth/oauth2.Flow` when the application keeps its own sessions or configures providers at runtime; `auth/oauth2/oauth2test` as a local provider in tests | [security](docs/ai/security.md) |
| Be the OAuth 2.1 authorization server of an MCP server: metadata (RFC 8414, RFC 9728), Client ID Metadata Documents and Dynamic Client Registration, PKCE S256 code flow with `iss`, opaque hashed tokens, refresh rotation with a retry grace and reuse detection, revocation | `auth/oauth2/server` (`New(Config, Store, Grants)`; the application keeps consent, grants and audit) | [security](docs/ai/security.md) |
| SAML 2.0 sign-in as the service provider (identity providers configured at runtime, the application keeps its own sessions) | `auth/saml.Flow` (`Start`, `Finish`) + `auth/saml/cache.New` over `data/cache/rediscache` for several replicas; `Metadata` (the service provider's side alone, published before the identity provider is set up) / `ParseIdPMetadata`; `auth/saml/samltest` as a local identity provider in tests | [security](docs/ai/security.md) |
| Call a third party's API as its OAuth client (MCP servers, meeting tools): code flow with PKCE, resource indicator, further authorization parameters (`Provider.AuthParams`), RFC 9207 issuer check, refresh under the caller's lock | `auth/oauth2.Connector` (`Start(ctx, ConnectStart{Provider, Binding, Data})`, `Finish(ctx, binding, AnswerFrom(query), resolver)`, `Fresh(ctx, provider, current, TokenStore)`) | [security](docs/ai/security.md) |
| Obtain outbound OAuth client-credentials token | `auth/oauth2.NewClientCredentials` (lifecycle component; deadline-safe serialized refresh + health/metrics) | [security](docs/ai/security.md) |
| Read the canonical authenticated principal | `security/identity` (`FromContext`; mapped verified claims only) | [security](docs/ai/security.md) |
| mTLS between services | `security/netutil` | [security](docs/ai/security.md) |
| Alert on a TLS certificate or its CA about to end | `security/netutil.NewCertificateMetricsCollector` (`tls_certificate_expiry_timestamp_seconds`) | [security](docs/ai/security.md) |
| Prevent SSRF; pause a called host that keeps failing | `security/netutil` (`NewEgressClient` for URLs callers name: connect-time guard, host-and-port allowlist into internal ranges, safe redirects; `WithEgressBreaker` a circuit breaker per host) | [security](docs/ai/security.md) |
| Validate structs | `core/validate` | [utilities](docs/ai/utilities.md) |
| Cursor pagination | `httpx/pagination` | [utilities](docs/ai/utilities.md) |
| Typed application errors | `core/apperror` | [utilities](docs/ai/utilities.md) |
| Authorize requests (RBAC/ABAC) | `authz` | [http](docs/ai/http.md) |
| Consistent structured logging (slog field names) — NOT an audit log | `observability/logattr` (the constructors `Error/Component/RequestID/...`; use audit-log packages above when you need a tamper-evident chain) | [utilities](docs/ai/utilities.md) |
| Outbound HTTP client (mTLS-aware, no resilience) | `httpx.NewHTTPClient` / `httpx.NewTracingHTTPClient` | [http](docs/ai/http.md) |
| Resilient outbound HTTP calls | `httpx.NewResilientHTTPClient` | [http](docs/ai/http.md) |
| Request-scoped logging | `httpx/middleware/logging.WithRequestLogger`, `httpx.Logger` | [http](docs/ai/http.md) |
| Test HTTP handlers | `httpx/httpxtest` | [testing](docs/ai/testing.md) |
| Redis-backed idempotency | `data/idempotency/redisstore` | [redis](docs/ai/redis.md) |
| Queue depth health check | `data/queue/redisqueue.Queue.DepthCheck` | [redis](docs/ai/redis.md) |
| Write integration tests (DB) | `infra/sqldb/dbtest/v2` (`StartPostgres(t, name)` a container per test; `NewCluster(prefix)` one per package, `Database(t)` a database per test, `Run(m)` from TestMain) | [testing](docs/ai/testing.md) |
| Copy each test database from a template migrated once per state of the migrations | `infra/sqldb/dbtest/pgtemplate/v2` (`Template{Prefix, Hash, Owner, Build}.Clone(ctx, admin, name)` builds the template under an exclusive advisory lock, drops other hashes' templates, copies under a shared lock with the database's privileges; `Hash(sets, modules, extra...)` names the state) | [testing](docs/ai/testing.md) |
| Write integration tests (Redis) | `infra/redis/redistest/v2` | [testing](docs/ai/testing.md) |
| Write integration tests (RabbitMQ) | `infra/messaging/amqpbackend/integrationtest/v2/rabbitmqtest` | [testing](docs/ai/testing.md) |
| Test storage backends | `infra/storage/storagetest/v2` | [testing](docs/ai/testing.md) |
| One-stop test-helper umbrella (db/redis/storage/amqp aliases) | `testing/kittest/v2` (subpackages `/db`, `/redis`, `/storage`, `/amqp`) | [testing](docs/ai/testing.md) |
| In-memory broker for unit tests | `infra/messaging/membroker` | [testing](docs/ai/testing.md) |
| Safe integer cast (no silent overflow) | `core/safecast` | [utilities](docs/ai/utilities.md) |
| Cryptographically random strings (OTPs, tokens) | `core/randstr` | [utilities](docs/ai/utilities.md) |
| Zeroizable secret type | `core/secret` | [utilities](docs/ai/utilities.md) |
| Tenant-aware identity and scoped keys | `core/tenant` | [utilities](docs/ai/utilities.md) |
| Per-tenant cost / spend ledger | `data/budget` (+ `memory`/`redis` backends) | [redis](docs/ai/redis.md) |
| Async approval workflows | `data/approval` (+ `memory`/`postgres`) | [utilities](docs/ai/utilities.md) |
| Append-only chained action log | `data/actionlog` (+ `memory`/`postgres`) | [utilities](docs/ai/utilities.md) |
| In-memory rate limiter (token bucket) | `data/ratelimit/tokenbucket` | [http](docs/ai/http.md) |
| In-memory rate limiter (smooth, GCRA) | `data/ratelimit/gcra` | [http](docs/ai/http.md) |
| Distributed rate limiter (Redis GCRA) | `data/ratelimit/redis` | [redis](docs/ai/redis.md) |
| Per-tenant cache scoping | `data/cache/tenant` | [redis](docs/ai/redis.md) |
| Per-tenant idempotency scoping | `data/idempotency/tenant` | [redis](docs/ai/redis.md) |
| Postgres advisory lock | `data/lock/pgadvisory` | [database](docs/ai/sqldb.md) |
| MCP-compatible HTTP handlers | `httpx/mcp` (NewServer, Register[In,Out]; `ToolError` for a caller-read error text, `Contents` for image, resource and link results, `WithAnnotations`, `WithToolFilter` for a listing per caller, `WithMaxRequestBytes`; `WithCallLimits` + `Charge` count the operations inside a tool call against `LimitByIP`/`LimitByKey`) | [http](docs/ai/http.md) |
| HMAC request signing | `httpx/sign`, `httpx/middleware/signedrequest` | [security](docs/ai/security.md) |
| Send outbound HMAC-signed webhooks (with retry on 5xx, no-retry on 4xx, auto delivery-id) | `httpx/webhook` (Dispatcher.Send; pairs with `httpx/middleware/signedrequest` on the receiver side) | [security](docs/ai/security.md) |
| Send user-facing notifications (email / SMS / push / chat) — NOT a kit package | Use the audited ecosystem libraries directly: [github.com/nikoksr/notify](https://github.com/nikoksr/notify) for the multi-channel umbrella (email, SMS, push, Discord, Slack, Telegram, MS Teams, Pushbullet, ~25 channels); [github.com/wneessen/go-mail](https://github.com/wneessen/go-mail) for email-only use cases (modern API over net/smtp). The kit deliberately does NOT ship its own notify umbrella — same rationale as OAuth2: a custom protocol/IO layer would trade dep weight for a security-bug surface that no single project can match against established libraries. | — |
| Safe URL helpers and redirects | `httpx/urlutil`, `httpx.SafeRedirect` (allowed hosts), `core/redirect.Relative` (origin-relative only) | [http](docs/ai/http.md) |
| HTTP request budget enforcement | `httpx/budget`, `httpx/middleware/budget` | [http](docs/ai/http.md) |
| Postgres-backed idempotency | `data/idempotency/pgstore` | [database](docs/ai/sqldb.md) |
| PASETO v4 token issuance / verification | `crypto/paseto` | [security](docs/ai/security.md) |
| Argon2id password hashing | `crypto/passhash` | [security](docs/ai/security.md) |
| Envelope encryption (DEK + KEK) | `crypto/envelope`, `crypto/envelope/kekstatic`, `crypto/envelope/kekhpke` | [security](docs/ai/security.md) |
| Wrap envelope DEKs with managed KMS / Vault | `crypto/envelope/awskms`, `crypto/envelope/azurekeyvault`, `crypto/envelope/gcpkms`, `crypto/envelope/vaulttransit` | [security](docs/ai/security.md) |
| RED metrics for HTTP/gRPC handlers | `observability/redmetrics` | [observability](docs/ai/observability.md) |
| Go runtime metrics | `observability/runtimemetrics` | [observability](docs/ai/observability.md) |
| SLO checker (latency, error/success rate) | `observability/slo` | [observability](docs/ai/observability.md) |
| pprof profiling endpoint (internal port only) | `observability/pprof` | [observability](docs/ai/observability.md) |
| Continuous profiling (Pyroscope / Phlare) | `observability/pyroscope` (Component wraps pyroscope-go as lifecycle.Component; ~1% CPU overhead, opt-in) | [observability](docs/ai/observability.md) |
| Service health check binary | `app.Main` `--health` flag (invokes `observability/health.RunHealthCheck`) | [observability](docs/ai/observability.md) |
| Per-request health endpoints | `httpx/healthhttp` | [observability](docs/ai/observability.md) |
| Tamper-evident audit log (implementation: HMAC chain, Store, VerifyChain) | `observability/auditlog` (in-process `MemoryStore`) → `observability/auditlog/postgres` (durable, schema via `cmd/kit-migrate auditlog`; `MigrationsInSchema` + `WithSchema` for tables in a chosen schema; `WithAppendHook` writes in each append's transaction; inside `infra/sqldb/pgx` `Pool.InTx` a success appends right before COMMIT, a refusal right after the end) | [observability](docs/ai/observability.md) |
| Tamper-evident audit log (Builder wiring as an app.Module) | `app/auditlog` (thin bridge; pass to `app.Builder.With(...)`) | [observability](docs/ai/observability.md) |
| Transactional outbox (at-least-once messaging, DB + broker) | `infra/outbox` (Relay) + `infra/outbox/postgres` (durable Store; schema via `cmd/kit-migrate outbox`; `WithTx`/`RequireTx` for caller-tx atomicity; `MigrationsInSchema` + `WithSchema`/`WithInboxSchema` for tables in a chosen schema; `WithNotify` + `Listen` wake a relay in another process) | [messaging](docs/ai/messaging.md) |
| Alert on an outbox that falls behind | `outbox.NewMetrics` + a store that implements `outbox.OldestPendingObserver` (`outbox_oldest_pending_age_seconds`) | [messaging](docs/ai/messaging.md) |
| Transactional inbox (dedupe inbound delivery + local work in one DB transaction) | `infra/inbox/postgres` (`Process` / `ProcessInTx`; schema is co-published by `cmd/kit-migrate outbox`) | [messaging](docs/ai/messaging.md) |
| Distributed tracing helpers | `observability/tracing` | [observability](docs/ai/observability.md) |
| RFC 7807 problem-details responses | `httpx/problemdetails` | [http](docs/ai/http.md) |
| OpenAPI helpers | `httpx/openapi` | [http](docs/ai/http.md) |
| Publish/verify HTTP and event contracts in CI | `cmd/kit-contract` | [contracts](docs/ai/contracts.md) |
| Run a gRPC service | `grpcx` (Server, RegisterServices) | [http](docs/ai/http.md) |
| Dial a gRPC service (kit-hardened client) | `grpcx/client` (NewClient with TLS or loopback-insecure, chained recovery/logging/metrics/retry/deadline, mirrors server option vocabulary) | [http](docs/ai/http.md) |
| Scaffold a new service | `cmd/kit-new` (`-tenant` for tenant-aware Redis/cache/idempotency; `-production` for resource JWT + OpenFGA + Postgres/RabbitMQ inbox/outbox baseline) | — |
| Audit a service for security regressions | `cmd/kit-doctor` (`-interactive` prompts to apply safe, idempotent fixes per finding; default `[y/N/skip-all]` is "no") | [observability](docs/ai/observability.md) |
| Verify a running service's ASVS controls | `cmd/kit-verify` | [security](docs/ai/security.md) |
| Hold a release to patch deadlines from grype reports | `cmd/kit-vulngate` (KEV 72 h, critical 7 d, high 30 d, medium, low and none 90 d, set in `-policy`, which also names third-party components; a third-party finding the previous release's `-baseline` marks inherited is tracked, not failed, a new one keeps its due date until gone, an inherited KEV fails after `inheritedKev`; `-report` lists what is deployed for a monitor; `-accepted` for dated exceptions, each limited to one image by digest if it names one; `-upstream pinned=report` names a scan of the pinned image's tag as it is now (by tag only), and a late finding that newest image still carries waits on upstream: listed, recorded with that image's amd64 manifest digest, passed) | [security](docs/ai/security.md) |
| Fail a release whose pinned images are behind their tags, or move them | `cmd/kit-basepin` (Dockerfile `FROM` pins, `-compose` service images and every `name:tag@sha256:` of a `-text` file against the registry; a tag digest past the 7-day wait fails, within it passes unless `-advisories` or the generated `-fixes` names the pinned digest; `-write` moves every pin past its wait or named by an advisory, wherever the files read write its digest, after `-verify` checked each new digest, leaves one of unknown age for a person (exit 1) and drops the advisories of moved digests) | [security](docs/ai/security.md) |
| Keep a repository's docs true to its tree in a test | `testing/doctruth` (Run: the package section names only folders that exist and every package; every path the docs cite resolves; other repositories' citations skipped by name. RunHosts: every host the shipped code names is declared, and the docs list each declared host) | — |
| Keep schema migrations expand-only in a test, with a rollback floor | `testing/expandonly` (PostgreSQL's parser, pg_query, cgo: a goose Up section that drops, renames, retypes or tightens what the previous release uses fails unless the file declares `-- contract: vX.Y.Z <why>`; a `DROP INDEX IF EXISTS` of an index only that file creates passes, so a failed concurrent build is retried; DO blocks through their PL/pgSQL; the floor file holds the newest declared release) | [database](docs/ai/sqldb.md) |
| NATS JetStream messaging | `infra/messaging/natsbackend` | [messaging](docs/ai/messaging.md) |
| Postgres-backed durable job queue; recurring tasks, a second role that works only its own queues without leading, and a stop that lets running jobs finish | `data/queue/riverqueue` (`periodic.Registry`: `Client`, `QueueClient`, `InsertOnly`; `periodic.Run(client, periodic.WithSoftStop(soft, hard))` under `infra.BackgroundWith(name, fn, lifecycle.StopBudget(soft+hard))`) | [database](docs/ai/sqldb.md) |
| Alert on River jobs that wait or were discarded | `data/queue/riverqueue.NewBacklogCollector` (`riverqueue_oldest_due_job_age_seconds`, `riverqueue_discarded_jobs` per queue) | [database](docs/ai/sqldb.md) |
| Leader election | `infra/leaderelection` (`pgadvisory`/`redislock`) | [redis](docs/ai/redis.md) |
| Run scheduled tasks (cron) | `runtime/cron` (Scheduler) | [utilities](docs/ai/utilities.md) |
| Persist cron schedules across restarts (operator-editable) | `data/cron/pgstore` (Add/Upsert/Remove/Enable/List + ApplyTo wires enabled records to a runtime/cron.Scheduler given a jobs map) | [database](docs/ai/sqldb.md) |
| Batched background workers, every interval or at once when woken | `runtime/batchworker` (Worker, `Wake()`) | [utilities](docs/ai/utilities.md) |
| Work through due rows claimed with a lease (deliveries, imports, fetches), one at a time | `runtime/batchworker.DrainLeased(ctx, Lease{Duration, Batch}, claim, attempt, finish)` + `ErrLeaseLost`; schedule the retry with `retry.Policy.AfterHTTP(attempt, status, err)` (2xx done, 408/429/5xx backoff, other final) | [utilities](docs/ai/utilities.md) |
| In-process event bus (domain events) | `runtime/eventbus` (Bus, Publish, Subscribe) | [utilities](docs/ai/utilities.md) |
| Feature flags / runtime toggles | `flags` (register via `app/flags`) | [utilities](docs/ai/utilities.md) |
| Atomic file writes | `io/atomicfile` | [utilities](docs/ai/utilities.md) |
| Progress-reporting readers | `io/progress` | [utilities](docs/ai/utilities.md) |
| Mask PII for logs/exports (field/value masking) | `crypto/masking` | [security](docs/ai/security.md) |
| ASVS control catalog | `security/asvs` | [security](docs/ai/security.md) |
| mTLS identity (peer cert claims) | `security/mtlsidentity` | [security](docs/ai/security.md) |
| CSRF helpers (token mint/verify) | `security/csrf` | [security](docs/ai/security.md) |
| Rotate infrastructure credentials | `pgxbackend.PasswordProvider`, Redis credential providers, AMQP/NATS auth providers, storage provider credentials, CSRF/signed-request key rings | [credential rotation](docs/ai/credential-rotation.md) |
| Load secrets-as-values from a secret manager (DB passwords, API tokens, signing keys) | `infra/secrets` (Loader + CachedLoader with stale-while-revalidate) + backend: `infra/secrets/awssm` / `infra/secrets/gcpsm` / `infra/secrets/vaultkv` | [security](docs/ai/security.md) |

## Key Conventions

- **Env vars**: `UPPER_SNAKE_CASE`. Secrets use `{PREFIX}_` prefix and support `_FILE` suffix for mounted secrets.
- **Error handling**: Return typed `core/apperror` errors using `apperror.Code` enum (`CodeNotFound`, `CodeValidation`, `CodeConflict`, `CodeAuthRequired`, `CodeForbidden`, `CodeRateLimit`, `CodeOperationFailed`, `CodePermanent`, `CodeUnavailable`). `httpx.WriteServiceError` maps them to HTTP status codes automatically via `httpx.HTTPStatus()`. Every error type implements `Retryable() bool` — use `apperror.ShouldRetry` as a predicate for retry middleware (e.g. `retry.WithRetryIf(apperror.ShouldRetry)`). Error codes are transport-agnostic; HTTP mapping lives in `httpx`, not in `core/apperror`.
- **Metrics**: All Prometheus metric constructors expose `NewMetrics(opts ...MetricsOption)` (positional `NewMetrics(reg)` is gone) and default to `prometheus.DefaultRegisterer` for zero-config usage. Naming follows two stable v2 conventions:
  - `WithRegisterer(MetricsOption)` is the canonical inner option, used by every single-purpose metrics constructor (e.g. `infra/outbox`, `infra/redis`, `infra/storage/{azure,gcs,s3,sftp}backend`, `infra/leaderelection/{pgadvisory,redislock}`, `httpx/middleware/signedrequest`, `data/queue/redisqueue`, `data/cache/rediscache`).
  - `WithMetricsRegisterer(Option)` is the canonical outer option, used only when a top-level constructor (`ConnOption` / `CacheOption` / backend `Option` / `ServerOption`) threads a registerer through to its inner metrics builder — see `infra/redis.WithMetricsRegisterer` (ConnOption), `data/cache/rediscache.WithMetricsRegisterer` (CacheOption), `infra/storage/{azure,gcs,s3,sftp}backend.WithMetricsRegisterer` (backend Option), `data/queue/redisqueue.WithMetricsRegisterer` (queue Option), `grpcx.WithMetricsRegisterer` (ServerOption).
  - `WithHTTPRegisterer` / `WithBatchRegisterer` (in `observability/redmetrics`) and `WithProducerMetricsRegisterer` / `WithConsumerMetricsRegisterer` (in `data/stream/redisstream`) are the prefix-by-constructor variant: each package exposes multiple distinct metric sets in one package, so the registerer option carries the discriminator prefix.
  Wave 64 finished the canonicalisation: every inner `MetricsOption` is now `WithRegisterer`, every outer-Option spelling is `WithMetricsRegisterer`. The pre-wave `MetricsWithRegisterer` outlier is gone. Use custom registerers for test isolation.
- **Permanent errors**: Wrap with `apperror.NewPermanent()` to skip retries in consumers.
- **Operation errors**: Use `apperror.NewOperationFailed()` for non-retryable operation failures that should be logged and typed; HTTP adapters return a generic `internal error` body for both operation failures and untyped errors.
- **Unavailable errors**: Use `apperror.NewUnavailable()` when the service itself is not ready, or `apperror.NewDependencyUnavailable("redis", msg, cause)` when an upstream dependency is down. Both are retryable. HTTP status mapping (502 vs 503) is handled by `httpx.HTTPStatus()`.
- **Fail fast**: Configuration errors panic at startup (nil backends, empty names). Runtime errors return `error`.
- **Health checks**: Internal port `:9090` serves `/ready` (dependency health), `/metrics` (Prometheus), and gRPC health over h2c. Public gRPC health requires `WithPublicGRPCHealth()`.
- **TLS**: Set `TLS_CA_CERT`, `TLS_CERT`, `TLS_KEY` together to enable mTLS globally.
- **Middleware order**: Always use `stack.Default()` — it enforces: outer → metrics → requestID → tracing → logging → inner → handler.
- **Scaffolds**: Use `kit-new -tenant` for new multi-tenant services so Redis cache and idempotency start behind the tenant wrappers.
- **Dependencies**: New direct external Go modules must be added to `docs/audit/dependency-allowlist.txt` in the same change; `make check-dependency-allowlist` rejects unreviewed or stale direct dependencies.
- **Messaging size**: `infra/messaging` publishers default to `messaging.DefaultMaxMessageBytes` (1 MiB); `infra/outbox.WithRouteMaxMessageBytes` overrides for one route, `infra/messaging/buffered_publisher.WithMaxMessageBytes` overrides the buffered-publisher default. Adapter modules (`app/amqp`, `app/nats`) wire these limits through to the underlying backend.
- **Credential rotation**: Prefer provider-backed credentials over static secrets when the upstream SDK supports it. Use DB `PasswordProvider`, go-redis credential providers, AMQP URL providers, NATS auth providers, cloud SDK default credentials, CSRF `WithSecrets`, and signed-request key stores for zero-downtime rotation.
- **Module signature shape**: Every `app/<adapter>.Module(...)` follows one of two canonical shapes so codegen and AI agents can rely on it: `Module(cfg <Config>, opts ...Option)` when the adapter needs a structured config (postgres, nats, redis), or `Module(<resource> string, opts ...Option)` when a single URL/JWKS endpoint is enough (amqp, jwt). The first parameter is always the required input (named `cfg` for structs or named for the resource for strings); the variadic tail is always `opts ...Option`. Adapters that take no required input (tracing) drop the variadic. Never name the option tail anything other than `opts`.
- **Constructor return-type rule**: Constructors follow one of two patterns. `func New...(...) (*T, error)` is used by anything that allocates I/O resources, validates external input, or can fail at construction time (cache backends, stores hitting a network, anything that opens a pool). `func New...(...) *T` (no error) is used by in-memory primitives and metrics collectors that cannot fail — these instead `panic` on programmer errors (nil registerer, empty namespace) per the fail-fast convention above. The two patterns together mean: if you see an `error` return, you must check it; if you don't, programmer error is the only failure mode and it panics at construction.
- **`redact.WrapError` vs `fmt.Errorf("%w: ...", sentinel)`**: Use `redact.WrapError(prefix, err)` when wrapping an *opaque backend cause* whose `Error()` string might leak internals (driver errors, syscall errors, third-party SDK errors). Use plain `fmt.Errorf("%w: context", sentinel)` when annotating a *kit-owned sentinel* with descriptive context — the `%w` preserves `errors.Is` matching against the sentinel and there is nothing to redact. The two are not interchangeable: `redact.WrapError` strips the inner `Error()` text for log/response safety; sentinel wrapping keeps the chain navigable.

## Anti-Patterns

- **Never** create or serve with `net/http` server entrypoints (`http.Server`, `http.ListenAndServe`, `http.Serve`) directly — use `httpx.NewServer` (safe timeouts, header limits).
- **Never** use `http.DefaultClient` — use `httpx.NewHTTPClient` or `app.HTTPClient(infra)`.
- **Never** embed user IDs or request IDs in Redis/Prometheus metric names — causes cardinality explosion.
- **Never** use raw client filenames as storage keys — use `storagehttp.UUIDKeyFunc`.
- **Never** store user uploads when malware scanning fails or returns inconclusive — treat `uploadsec.ErrScannerUnavailable` as fail-closed.
- **Never** skip `validate.Struct()` on user input — it returns `apperror.ValidationError` with field details.
- **Never** import Docker-backed test helpers from base packages — keep Testcontainers helpers in split modules such as `infra/sqldb/dbtest/v2`.
- **Never** ACK messages on transient errors — return the error so retry/DLX handles it.
- **Never** disable message-size limits globally just to support one large event type — add a route-specific override with `WithRouteMaxMessageBytes`.
- **Never** use `idempotency.NewMemoryStore()` in production — it only works on a single instance. Use `data/idempotency/redisstore.New()` or `data/idempotency/pgstore.New()` for multi-instance deployments.
- **Never** hand-roll tenant-scoped Redis/cache/idempotency keys with a literal `tenant:` prefix — use `core/tenant.Key` or the tenant wrappers.
- **Never** introduce a direct external Go dependency without updating `docs/audit/dependency-allowlist.txt` and passing `make check-dependency-allowlist`.
- **Never** store `SSRFSafeTransport` long-term — the resolved addresses may go stale. Create a new transport per request.
- Always pair `Locker.Acquire` with `handle.Release` (or use `Locker.WithLock` to defer release). Re-Acquiring the same key returns a fresh handle; failing to release leaks the lock until TTL.
- **Never** pass zero/negative values to `NewLimiter`, `NewKeyedLimiter`, `Timeout`, or `MaxBodySize` — they panic on misconfiguration.

## Keeping Docs in Sync

When adding new `With*()` methods to the Builder, new middleware, or new storage backends, update the corresponding `docs/ai/*.md` recipe file and the decision tree above.

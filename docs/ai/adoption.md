# Adoption — Consumer-Side Onboarding

This recipe is for service authors who are adopting rho-kit v2 in a
**new downstream module**. It complements [bootstrap.md](bootstrap.md)
(which documents the kit-side Builder API) by focusing on the
`go.mod` shape, the smallest compilable program, and the mistakes the
review process keeps catching.

Snippet status: the Go program below compiles against the v2 API at
HEAD. Shell blocks are runnable from a downstream service checkout.

## 1. Module Setup

Until `v2.0.0` is tagged, downstream consumers using a local rho-kit
checkout must replace every transitively-required rho-kit module.

v2.0.0 ships the **lazy-adapter** architecture: importing `app/v2`
alone no longer pulls pgx, go-redis, amqp091, nats.go, otelgrpc, or
grpc-go. Adapter wiring lives in per-adapter sub-modules under `app/`:
`app/postgres`, `app/redis`, `app/amqp`, `app/nats`, `app/tracing`,
`app/grpc`. Services declare each adapter they need via
[`Builder.With`](#3-builder-recipes-by-adapter); only those adapter
modules pull in the matching SDK.

Minimal downstream `go.mod` for a Builder-based service that uses
Postgres + Redis + RabbitMQ + JWT:

```text
module github.com/acme/my-service

go 1.27.4

require (
    github.com/bds421/rho-kit/app/v2 v2.0.0
    github.com/bds421/rho-kit/httpx/v2 v2.0.0
    github.com/bds421/rho-kit/infra/sqldb/pgx/v2 v2.0.0
    github.com/redis/go-redis/v9 v9.18.0
)

// Until v2.0.0 ships on the module proxy, every transitively required
// rho-kit module must be replaced against a local checkout. Drop this
// block once you can resolve v2.0.0 from the proxy.
replace (
    github.com/bds421/rho-kit/app/v2                            => ../rho-kit/app
    github.com/bds421/rho-kit/authz/v2                          => ../rho-kit/authz
    github.com/bds421/rho-kit/core/v2                           => ../rho-kit/core
    github.com/bds421/rho-kit/crypto/v2                         => ../rho-kit/crypto
    github.com/bds421/rho-kit/data/v2                           => ../rho-kit/data
    github.com/bds421/rho-kit/flags/v2                          => ../rho-kit/flags
    github.com/bds421/rho-kit/grpcx/v2                          => ../rho-kit/grpcx
    github.com/bds421/rho-kit/httpx/v2                          => ../rho-kit/httpx
    github.com/bds421/rho-kit/infra/v2                          => ../rho-kit/infra
    github.com/bds421/rho-kit/infra/messaging/amqpbackend/v2    => ../rho-kit/infra/messaging/amqpbackend
    github.com/bds421/rho-kit/infra/messaging/natsbackend/v2    => ../rho-kit/infra/messaging/natsbackend
    github.com/bds421/rho-kit/infra/messaging/redisbackend/v2   => ../rho-kit/infra/messaging/redisbackend
    github.com/bds421/rho-kit/infra/redis/v2                    => ../rho-kit/infra/redis
    github.com/bds421/rho-kit/infra/sqldb/pgx/v2                => ../rho-kit/infra/sqldb/pgx
    github.com/bds421/rho-kit/io/v2                             => ../rho-kit/io
    github.com/bds421/rho-kit/observability/v2                  => ../rho-kit/observability
    github.com/bds421/rho-kit/resilience/v2                     => ../rho-kit/resilience
    github.com/bds421/rho-kit/runtime/v2                        => ../rho-kit/runtime
    github.com/bds421/rho-kit/security/v2                       => ../rho-kit/security
)
```

The exact set of replaces a service needs depends on which `With*()`
methods it calls. Run `go mod tidy` after the first build; the toolchain
will tell you which modules are still missing. Re-run `tidy` whenever
you add a new `With*()` call.

After `v2.0.0` is tagged on the proxy:

```bash
go get github.com/bds421/rho-kit/app/v2@v2.0.0
go get github.com/bds421/rho-kit/httpx/v2@v2.0.0
go mod tidy
```

Subpackages live under the module root, e.g.
`github.com/bds421/rho-kit/httpx/v2/middleware/stack`, not
`httpx/middleware/stack/v2`.

## 2. Minimal Working Program

A copy-pastable `main.go` that compiles against the v2 API at HEAD:

```go
package main

import (
    "log/slog"
    "net/http"
    "time"

    goredis "github.com/redis/go-redis/v9"

    "github.com/bds421/rho-kit/app/v2"
    "github.com/bds421/rho-kit/httpx/v2/middleware/stack"
    pgxbackend "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
)

var version = "" // set via -ldflags

func main() {
    app.Main("my-service", version, func(_ *slog.Logger) error {
        base, err := app.LoadBaseConfig(8080)
        if err != nil {
            return err
        }

        return app.New("my-service", version, base).
            With(postgres.Module(pgxbackend.Config{DSN: "postgres://localhost/my-service"})).
            With(redis.Module(&goredis.Options{Addr: "cache.internal:6379", Password: "***", TLSConfig: &tls.Config{ServerName: "cache.internal"}})).
            With(amqp.Module("amqps://broker.internal")).
            With(jwt.Module("https://issuer.example.com/.well-known/jwks.json",
                jwt.WithIssuer("https://issuer.example.com"),
                jwt.WithAudience("my-service"),
            )).
            With(ratelimit.IP(100, time.Minute)).
            Router(func(infra app.Infrastructure) http.Handler {
                mux := http.NewServeMux()
                // Register routes using postgres.Pool(infra), amqp.Publisher(infra), etc.
                return stack.Default(mux, infra.Logger)
            }).
            Run()
    })
}
```

Things this program demonstrates:

- `app.LoadBaseConfig(8080)` is the loader for the universal config.
- `app.New(name, version, base)` returns `*app.Builder`.
- `Router(fn)` is required; `Run()` blocks until SIGINT/SIGTERM.
- `infra.Logger` inside the router is the same logger that flows from
  `app.Main` through the lifecycle runner — use it for handler logs.

For multi-tenant scaffolds and the per-capability wiring details, run
`go run github.com/bds421/rho-kit/cmd/kit-new/v2 my-service -tenant`.

## 3. Where To Find Each Capability

The package decision tree in [AGENTS.md](../../AGENTS.md#package-decision-tree)
is the canonical "I need to X, what do I import?" reference. Quick
pointers for the most common downstream wiring:

| Capability | Builder wiring | Accessor |
|---|---|---|
| Postgres pool, readiness | `With(postgres.Module(pgxbackend.Config{DSN:...}))` | `postgres.Pool(infra)` |
| Redis (TLS-required) | `With(redis.Module(*goredis.Options, ...kitredis.ConnOption))` | `redis.Connection(infra)` |
| RabbitMQ publisher/consumer | `With(amqp.Module(url))` | `amqp.Publisher(infra)`, `amqp.Consumer(infra)` |
| NATS JetStream | `With(nats.Module(natsbackend.Config))` | `nats.Connection(infra)`, `nats.Publisher(infra)` |
| JWT verification (JWKS) | `With(jwt.Module(jwksURL, jwt.WithIssuer(iss), jwt.WithAudience(aud)))` | `jwt.Provider(infra)` |
| PASETO verifier | `With(paseto.Module(provider))` | `paseto.Provider(infra)` |
| Feature flags | `With(flags.Module(provider))` | `flags.Client(infra)` |
| Tenant extraction | `With(tenant.Module(extractor))` | _(middleware; read via `coretenant.FromContext`)_ |
| Per-tenant budget | `With(budget.Module(store))` | `budget.Store(infra)` |
| In-process rate limit | `With(ratelimit.IP(n, window))` | `ratelimit.IPLimiter(infra)` |
| Keyed rate limit | `With(ratelimit.Keyed(name, n, window))` | `ratelimit.KeyedLimiter(infra, name)` |
| Cron jobs | `With(cron.Module())` | `cron.Scheduler(infra)` |
| Leader election | `With(leader.Module(elector))` | `leader.Elector(infra)` |
| SLO checker | `With(slo.Module(slos...))` | _(internal /slo handler)_ |
| Object storage | `With(storage.Module(backend))` | `storage.Backend(infra)`, `storage.Manager(infra)` |
| Audit logger | `With(auditlog.Module(store))` | `auditlog.Logger(infra)` |
| Action logger | `With(actionlog.Module(logger))` | `actionlog.Logger(infra)` |
| Approval store | `With(approval.Module(store))` | `approval.Store(infra)` |
| Authorization decider | `With(authz.Module(decider))` | `authz.Decider(infra)` |
| In-process event bus | `With(eventbus.Module())` | `eventbus.Bus(infra)` |
| Signed-request middleware | `With(signedrequest.Module(resolver, store))` | _(middleware)_ |
| HTTP server config | `With(http.Module(http.WithoutTLS(), ...))` | _(consumed by Builder)_ |
| Typed HTTP handlers | `httpx.JSON[Req,Resp](logger, fn)` etc. | — |

The full list of Builder methods is in
[bootstrap.md](bootstrap.md#builder-methods).

## 4. What Is NOT Auto-Wired

The Builder is opinionated but not magical. The following capabilities
require explicit opt-in:

- **pgx pool stat collector / JWKS metrics collector.** The Builder
  registers health checks for every `With*()` it owns, but Prometheus
  collectors that require a `prometheus.Registerer` are only attached
  when the relevant package's `WithRegisterer(...)` option is passed
  (defaults to `prometheus.DefaultRegisterer` when omitted). Inspect
  each adapter's options if you use a custom registry for test
  isolation.
- **`httpx/middleware/csrf`.** Not added by `stack.Default`. Pass it
  via `stack.WithOuter(csrfMW, csrf.RequireJSONContentType)`.
- **`httpx/middleware/idempotency`.** The Builder does not mount the
  idempotency middleware on every route — wire it on the specific mux
  subtree that needs it.
- **OpenTelemetry tracing.** `With(tracing.Module(cfg))` is opt-in;
  without it the Builder runs with no tracer provider and
  `app.HTTPClient(infra)` is the non-tracing client.
- **Audit logger, approval store, action logger.** Register via
  `With(auditlog.Module(store))`, `With(approval.Module(store))`,
  `With(actionlog.Module(logger))`. The kit ships in-memory
  implementations for tests but production backends (Postgres)
  live in adapter sub-modules.
- **Migrations.** `WithMigrations(fs)` runs goose migrations from an
  `embed.FS` you supply; the Builder does not generate schemas.

## 5. Common First-Mistake Checklist

Reviews keep catching the same five mistakes in downstream services:

1. **Wrong `BaseConfig` import.**
   `app.BaseConfig` is the type. Do NOT import `core/v2/config.BaseConfig`
   — there is no such type in `core/config`. Build your service config
   struct by **embedding** `app.BaseConfig`, and populate it with
   `app.LoadBaseConfig(defaultPort)`.

2. **Calling `httpx.JSON(handler)` without the logger.**
   The signature is
   `httpx.JSON[Req,Resp](logger *slog.Logger, fn func(ctx, *http.Request, Req) (Resp, error))`.
   Pass the same `*slog.Logger` that flows in from `app.Main` /
   `infra.Logger`. The same logger argument is required by
   `JSONNoBody`, `JSONStatus`, `JSONNoBodyStatus`, and `NoContent`.

3. **Plaintext Redis URI bypassing FR-077.**
   `With(redis.Module(&goredis.Options{Addr: "cache:6379"}))` against
   a non-loopback host without a `TLSConfig` is rejected at `Run()`
   time. Set `Options.TLSConfig` (TLS 1.2 floor enforced) and a non-
   empty `Password`. Use `redis.WithoutTLS()` only on a reviewed
   local-dev boundary; there is no `KIT_ENV` escape hatch.

4. **Custom modules implementing `Close`, not `Stop`.**
   `app.Module.Stop(ctx context.Context) error` is the v2 method.
   Services migrating from v1 must rename their `Close()` to
   `Stop(ctx context.Context) error` (or embed `app.BaseModule` whose
   default `Stop` returns nil).

5. **Direct `net/http.Server` or `http.DefaultClient`.**
   Both are rejected by `kit-doctor`. Use `httpx.NewServer(addr,
   handler, ...)` and `httpx.NewHTTPClient(...)` (or the Builder's
   `app.HTTPClient(infra)`).

6. **Reinventing a kit primitive.**
   If your service grows a `clock/`, `retry/`, `lock/`, `idempotency/`,
   `cache/`, `queue/`, `signing/`, `secret/`, `validate/` (etc.)
   package, the kit already has one. `kit-doctor`'s
   `kit-primitive-collision` rule flags consumer package names that
   match a kit primitive — the finding is INFO-level (collisions are
   sometimes intentional; the rule names the kit equivalent so the
   reviewer can confirm). Before writing one, check the **Package
   Decision Tree** in the root `AGENTS.md` — every primitive the kit
   ships has a row. The shortest list of primitives to know about:

   | I want to… | Kit primitive |
   |---|---|
   | Get current time (mockable in tests) | `core/clock` |
   | Read the time per line or request where the system clock is slow (HPET) | `core/clock.Fast` |
   | Retry with backoff | `resilience/retry` |
   | Distributed lock | `data/lock/{pgadvisory,redislock}` |
   | HTTP idempotency / typed cache | `data/idempotency`, `data/cache` |
   | Background queue / job | `data/queue/{redisqueue,riverqueue}` |
   | Cron schedule | `runtime/cron` (+ `data/cron/pgstore` for persistence) |
   | HMAC sign / verify | `crypto/signing` |
   | Hash a password | `crypto/passhash` |
   | Seal a credential or token in a DB column | `crypto/envelope` |
   | Zeroable secret holder | `core/secret` |
   | Validate input struct | `core/validate` |
   | Redact errors / values | `core/redact` |
   | Crypto-random string / ID | `core/randstr` / `core/id` |
   | Tenant-aware context | `core/tenant` |
   | Typed errors w/ HTTP+gRPC mapping | `core/apperror` |
   | Slog field constructors | `observability/logattr` |
   | OAuth2 / OIDC login | `auth/oauth2` |
   | Outbound webhook | `httpx/webhook` |
   | HTTP-response compression | `httpx/middleware/compress` |

   If you genuinely need a domain-specific concept that happens to
   share a name with a kit primitive, rename your package (e.g.
   `mylock`, `domainqueue`) to keep the distinction explicit.

## 6. Programs That Outgrow The Builder

When a service needs custom transports or non-standard shutdown order,
drop down to `runtime/lifecycle.Runner` directly — the kit's
sub-packages have no upward dependency on `app/v2` and can be composed
independently. See
[bootstrap.md → Manual Wiring](bootstrap.md#manual-wiring).

## 7. Lazy Adapters (shipped in v2.0.0)

v2.0.0 ships per-adapter sub-modules so HTTP-only services do not pay
the build-time cost of pgx, go-redis, amqp091, nats.go, otelgrpc, or
grpc-go. Each adapter exports a `Module(cfg) app.Module` constructor
and typed `<Resource>(infra)` getter:

| Sub-module                        | Module entry point              | Getter                       |
| --------------------------------- | ------------------------------- | ---------------------------- |
| `app/postgres/v2`                 | `postgres.Module(cfg, opts…)`   | `postgres.Pool(infra)`       |
| `app/redis/v2`                    | `redis.Module(cfg, opts…)`      | `redis.Connection(infra)`    |
| `app/amqp/v2`                     | `amqp.Module(url, opts…)`       | `amqp.Connection/Publisher/Consumer(infra)` |
| `app/nats/v2`                     | `nats.Module(cfg, opts…)`       | `nats.Connection/Publisher(infra)` |
| `app/tracing/v2`                  | `tracing.Module(cfg)`           | (auto-wires HTTP client)     |
| `app/grpc/v2`                     | `grpc.Module(reg, addr, opts…)` | `grpc.Server(infra)`         |

Compose the service from only the adapters it actually needs:

```go
app.New("my-service", version, base).
    With(postgres.Module(pgxbackend.Config{DSN: dsn})).
    With(amqp.Module("amqps://broker.internal")).
    Router(routerFn).
    Run()
```

A service that imports only `app/v2` + `httpx/v2` and registers no
adapter modules does NOT pull pgx, go-redis, amqp091, nats.go,
otelgrpc, or grpc-go transitively.

## 8. Upgrading from v1.x

v2 is a breaking release. A v1.x service:

1. **Updates import paths.** Every kit import carries the `/v2` module-path
   suffix (`github.com/bds421/rho-kit/httpx/v2`).
2. **Replaces the removed Builder shortcuts** with adapter modules:
   `WithPostgres(cfg)` → `With(postgres.Module(cfg))`, `WithRedis(opts, …)`
   → `With(redis.Module(opts, …))`, `WithRabbitMQ(url)` →
   `With(amqp.Module(url))`, `WithNATS(cfg)` → `With(nats.Module(cfg))`,
   `WithTracing(cfg)` → `With(tracing.Module(cfg))`.
3. **Deletes `WithProductionDefaults()`.** Its checks run in every
   `Builder.Build()`; there is no development mode and no `KIT_ENV` or
   `APP_ENV` escape hatch. The opt-outs are deliberate declarations:
   `WithoutTLS` (was `WithProductionAllowPlaintext`),
   `AllowInternalNonLoopback` (was `WithProductionInternalExposed`),
   `WithoutJWTIssuer` (was `WithJWTAllowAnyIssuer`), `WithoutJWTAudience`
   (was `WithJWTAllowAnyAudience`). `WithJWT(...)` without `WithJWTIssuer`
   or `WithoutJWTIssuer` fails `Build()`.
4. **Wires `RequireS2SAuth` for mTLS callers.** `auth.RequirePermission`,
   `auth.PermissionByMethod` and `auth.RequireScope` bypass only for the
   trusted-S2S marker that verified mTLS stamps; a request without a
   permissions claim gets 403. JWTs carry explicit permissions claims.
5. **Runs `kit-doctor ./...`** against the upgraded service for drift from
   the kit's secure defaults.

The per-release changes since v2.0.0 are in [CHANGELOG.md](../../CHANGELOG.md).

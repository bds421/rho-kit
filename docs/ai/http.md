# HTTP — Server, Middleware, JSON Helpers

Packages: `httpx`, `httpx/middleware/stack`, `httpx/middleware/auth`, `httpx/middleware/csrf`, `httpx/middleware/cors`, `httpx/middleware/ratelimit`, `httpx/middleware/budget`, `httpx/budget`, `httpx/middleware/logging`, `httpx/middleware/metrics`, `httpx/middleware/requestid`, `httpx/middleware/timeout`, `httpx/middleware/clientip`, `httpx/middleware/maxbody`, `httpx/middleware/inflight`, `httpx/middleware/idempotency`, `httpx/webapp`

Snippet status: Go blocks in this recipe are illustrative fragments unless
explicitly introduced as generated or executable code. Buildable golden-path
evidence lives in `cmd/kit-new` scaffold tests and `examples/agentic-service`.

## When to Use

Every HTTP service uses `stack.Default()` for the canonical middleware chain. Use `httpx` for server creation, JSON encoding/decoding, and error responses. Use individual middleware packages for specific concerns.

## Quick Start

```go
Router(func(infra app.Infrastructure) http.Handler {
    mux := http.NewServeMux()
    mux.HandleFunc("GET /users/{id}", getUser(infra))
    mux.HandleFunc("POST /users", createUser(infra))
    csrfMW := csrf.New(
        csrf.WithSecrets(cfg.CSRFSecret, cfg.PreviousCSRFSecrets...),
        csrf.WithAllowedOrigins(cfg.PublicOrigin),
    )

    return stack.Default(mux, infra.Logger,
        stack.WithOuter(csrfMW, csrf.RequireJSONContentType),
        stack.WithInner(auth.JWT(jwt.Provider(infra))),
    )
})
```

## Middleware Stack Order

`stack.Default()` applies middleware outer-to-inner:

```
[Outer] → metrics → requestID → tracing → logging → [Inner] → handler
```

- **Outer**: Rate limiting, CSRF — reject early before any work
- **Inner**: Auth, permissions — closest to the handler
- **Logging**: Access, request-scoped, panic-recovery, and service-error logs
  redact request path values by default. Use route-pattern metrics/traces or
  explicit application attributes for intentionally non-sensitive route names.

```go
stack.Default(mux, logger,
    stack.WithOuter(
        ratelimit.Middleware(ratelimit.IPLimiter(infra)),
        csrf.New(
            csrf.WithSecrets(cfg.CSRFSecret, cfg.PreviousCSRFSecrets...),
            csrf.WithAllowedOrigins(cfg.PublicOrigin),
        ),
        csrf.RequireJSONContentType,
    ),
    stack.WithInner(
        auth.JWT(jwt.Provider(infra)),
        auth.RequirePermission("users:read"),
    ),
    stack.WithQuietPaths("/ready", "/health"), // logged at Debug level
)
```

## Authentication Recipes

```go
// JWT-only (human-shaped sub → ActorUser):
auth.JWT(jwt.Provider(infra))

// JWT service account (client_credentials-style client_id claim → ActorService):
auth.JWT(jwt.Provider(infra), auth.WithJWTServiceActorFromClaim("client_id"))
auth.ChainMiddleware(
    auth.NewJWTAuthenticator(jwt.Provider(infra), auth.WithJWTServiceActorFromClaim("azp")),
)

// Service-to-service (JWT OR mTLS):
auth.RequireS2SAuth(jwt.Provider(infra), []string{"payment-service", "order-service"},
    auth.WithS2SImpersonationGuard(func(r *http.Request, identity, userID string) error {
        return authorizeServiceUser(r.Context(), identity, userID)
    }),
    auth.WithS2SJWTIdentity(auth.WithJWTServiceActorFromClaim("client_id")),
)

// RBAC after auth (fail-closed; trusted S2S needs matching claims unless bypass):
auth.RequirePermission("orders:write")
auth.RequirePermission("admin:manage", auth.WithTrustedS2SBypass()) // service-level trust

// Method-aware RBAC (GET=read, POST/PUT/DELETE=write):
auth.PermissionByMethod("orders:read", "orders:write")

// API key scopes:
auth.RequireScope("api:write")
auth.RequireScopeStrict("api:write") // never honours WithTrustedS2SBypass

// Access identity in handler:
subject := auth.Subject(r.Context())   // visibility / RLS UUID
actor := auth.Actor(r.Context())       // audit attribution id
kind := auth.ActorKindFromContext(r.Context())
userID := perms := auth.Permissions(r.Context()) // nil for mTLS S2S

// Multi-credential Bearer chain (session, OAuth access, scoped keys, JWT):
auth.ChainMiddleware(
    auth.NewSessionAuthenticator(sessionValidator),
    auth.NewScopedKeyBearerAuthenticator(scopedResolver),
    auth.NewJWTAuthenticator(jwtProvider),
)

// Actionlog / MCP actor string from verified auth context:
auditActor := auth.FormatActorFromContext(r.Context()) // "user:<uuid>", "service:<id>", ...

// Custom JWT claims for mapping: jwt.WithStringClaims("my_claim") on the Provider.
```

gRPC mirrors the same subject/actor context keys via `grpcx/interceptor.Subject`,
`Actor`, and `ActorKindFromContext` after `AuthUnary` or `MTLSAuthUnary`.
Pass `interceptor.AsAuthOption(interceptor.WithJWTServiceActorFromClaim("client_id"))`
to `AuthUnary` for service JWT mapping. `ActorKind` and audit formatting live in
`security/identity` (shared by both transports). Prefixed JWT subjects (`usr_<uuid>`)
are normalized by `jwtutil.NormalizeSubjectID`.

Outbound gRPC clients wired via `grpcx/client.NewClient` automatically propagate
verified identity from context through `x-subject-id`, `x-actor-id`,
`x-actor-kind`, `x-permissions`, and `x-scopes` metadata (plus legacy `x-user-id`
for subject). Values are stamped only from auth middleware context — never
forwarded from unverified inbound metadata. Call
`interceptor.AppendOutgoingIdentity(ctx)` manually when building custom client
chains. mTLS S2S admission adopts entitlement metadata so downstream
`RequirePermission` / `RequireScope` still enforce user claims without
`WithTrustedS2SBypass`.

For HTTP S2S hops, call `auth.AppendOutgoingIdentity(ctx, req)` before dialing a
trusted peer so `X-User-Id`, `X-Permissions`, and `X-Scopes` are forwarded;
`RequireS2SAuth` adopts the entitlement headers on the mTLS branch.

Identity-bearing headers such as `X-User-Id`, tenant headers, MCP `X-Actor-Id`,
and approval actor headers are treated as singleton tokens: duplicate lines,
comma-combined values, whitespace, and control characters are rejected or
rejected before audited work runs unless a middleware documents an explicit
opt-out. Do not parse identity headers with `Header.Get`; use verified context
values where possible, or the kit's explicit trusted-header helpers.
`X-Request-Id` and `X-Correlation-Id` are also singleton safe tokens. Values
outside the kit correlation-token alphabet are replaced instead of echoed into
response headers or propagated to downstream calls.

## Rate Limiting Recipes

```go
// IP-based (via Builder + app/ratelimit bridge):
app.New(...).With(ratelimit.IP(100, time.Minute))
// The middleware is auto-applied at PhaseRateLimit — no manual
// stack.WithOuter needed. Reach for ratelimit.IPLimiter(infra) only
// when wrapping a specific route with a tighter cap than the baseline.
// An IPv6 client counts by its /64 (WithIPv6Prefix to change it); a keyed
// limiter keys an address by clientip.Key for the same count.
// WithErrorWriter answers its 400, 429 and 503 in the service's own
// error format, such as problem details (Retry-After is set first).

// Any data/ratelimit.Limiter (gcra, tokenbucket, redis or a Fallback of
// redis and memory), with the RateLimit-Policy / RateLimit fields:
mux.Handle("/api/", ratelimit.Limit{Limiter: shared, Policy: ratelimit.PerMinute(120)}.Middleware(apiHandler))

// Keyed per-user (via Builder + app/ratelimit bridge):
app.New(...).With(ratelimit.Keyed("api", 10, time.Second))
// then in router:
mux.Handle("/api/", ratelimit.KeyedMiddleware(
    kitratelimit.KeyedLimiter(infra, "api"),
    func(r *http.Request) string { return auth.Subject(r.Context()) },
)(apiHandler))
```

Both return `429` with `Retry-After` header.

Builder-managed rate limiters register their cleanup loops automatically. When
constructing `ratelimit.NewLimiter` or `NewKeyedLimiter` manually, run
exactly one cleanup loop per limiter and propagate its error. The limiter
satisfies `lifecycle.Component` (`Start(ctx) error` / `Stop(ctx) error`):

```go
go func() {
    if err := limiter.Start(ctx); err != nil {
        logger.Error("rate limiter cleanup stopped", "err", err)
    }
}()
// On shutdown:
_ = limiter.Stop(shutdownCtx)
```

`Start` rejects nil contexts, uninitialized limiters, and duplicate starts.

Builder-created IP and keyed rate limiters are wired with these metrics
automatically. Manual rate limiters expose the same stable Prometheus counters
and retry-after histograms:

```go
metrics := ratelimit.NewMetrics(ratelimit.WithRegisterer(prometheus.DefaultRegisterer))

limiter := ratelimit.NewLimiter(100, time.Minute,
    ratelimit.WithMetrics(metrics),
    ratelimit.WithLimiterName("public_api"),
)

keyed := ratelimit.NewKeyedLimiter(10, time.Second,
    ratelimit.WithKeyedMetrics(metrics),
    ratelimit.WithKeyedLimiterName("api_key"),
)
```

Metric contract:

- `http_ratelimit_decisions_total{limiter,kind,outcome}`
- `http_ratelimit_retry_after_seconds{limiter,kind}`

`kind` is `ip` or `keyed`. Outcomes are `allowed`, `limited`,
`invalid_client_ip`, `invalid_key`, `unavailable`, `degraded_passthrough`, and
`degraded_rejected`. `limiter` must be a static low-cardinality name; never
use a raw IP, API key, tenant ID, user ID, or route parameter.

## Budget Recipes

Use `httpx/middleware/budget` for inbound per-request cost budgets and
`httpx/budget` for outbound provider-spend accounting. Tenant-scoped inbound
budgets require tenant middleware to run first; the default key function fails
closed with `400` when no tenant key is present. Use
`budgetmw.WithAllowMissingKey()` only on routes where missing budget attribution
is intentional, such as public health checks. The Redis budget backend uses
Lua for atomic accounting, so configure caps at or below `9_007_199_254_740_991`
units.

```go
tenantBudget := budgetredis.New(redisClient, 1_000_000, time.Hour)

return stack.Default(mux, logger,
    stack.WithOuter(
        tenant.New(), // default: tenant required on every method
        budgetmw.Middleware(tenantBudget,
            budgetmw.WithScope("tokens-per-hour"),
        ),
    ),
)
```

Outbound wrappers pre-charge before dispatch and, when configured, reconcile
against an authoritative response header. Transport errors retain the
pre-charge by default because a timeout or broken connection can happen after a
paid upstream has already done work; add `httpbudget.WithRefundOnTransportError()`
only for providers that guarantee failed requests are never billed.

```go
// Start from a kit-hardened client (sane timeouts, TLS floor) and
// wrap its Transport with the budget enforcer. The kit anti-pattern
// list forbids reaching for http.DefaultClient / http.DefaultTransport.
base := httpx.NewHTTPClient(10*time.Second, nil)
base.Transport = httpbudget.Wrap(base.Transport, tenantBudget, tenantID,
    httpbudget.WithEstimateHeader("X-Estimated-Tokens"),
    httpbudget.WithActualHeader("X-Actual-Tokens"),
)
```

## JSON Request/Response

```go
// Decode with 1MB limit, JSON Content-Type check, and error response on failure:
var req CreateUserRequest
if !httpx.DecodeJSON(w, r, &req) { return } // writes 415 on non-JSON, 400 on malformed or invalid requests

// Respond with JSON:
httpx.WriteJSON(w, r, http.StatusOK, user)

// Error response (structured {error, code}):
httpx.WriteError(w, http.StatusNotFound, "user not found")
// Error JSON responses include Cache-Control: no-store.

// Map apperror types to HTTP status automatically:
httpx.WriteServiceError(w, r, logger, err)
// NotFound→404, Validation→400, Conflict→409, AuthRequired→401,
// RateLimit→429 (+Retry-After), OperationFailed→500 (generic body),
// Permanent→422, else→500 (generic "internal error")

// Validation errors with field details:
httpx.WriteValidationError(w, logger, err)
// {"error":"...", "code":"VALIDATION", "fields":[{"field":"email","message":"..."}]}
```

Use `httpx/problemdetails` for RFC 7807 responses exposed to third-party
clients:

```go
problemdetails.Write(w, problemdetails.FromError(err,
    problemdetails.WithBaseURL("https://errors.example.com/docs"),
    problemdetails.WithInstance(r.URL.EscapedPath()),
))
```

`WithBaseURL` accepts only absolute `http`/`https` documentation roots with a
host and no credentials, query, or fragment components.
`WithInstance` requires path-only values such as `r.URL.EscapedPath()`;
query strings often carry OAuth codes, reset tokens, or presigned data and
should not be reflected into error bodies.

## HTTP Server & Client

```go
// Server with safe defaults (35s read, 5s header, 35s write, 60s idle, 1MB headers):
// read and write cover the stack's 30s handler timeout plus the header read.
// Raise WithReadTimeout and WithWriteTimeout with stack.WithTimeout.
// app.Builder wires ErrorLog automatically; manual servers should pass the service logger.
serverLog := slog.NewLogLogger(logger.Handler(), slog.LevelWarn)
srv := httpx.NewServer(":8080", handler, httpx.WithErrorLog(serverLog))
wsSrv := httpx.NewServer(":8080", handler, httpx.WithErrorLog(serverLog), httpx.WithWriteTimeout(0)) // WebSocket

// HTTP client (always use instead of http.DefaultClient):
client := httpx.NewHTTPClient(10*time.Second, tlsConfig) // nil TLS = no mTLS
client := httpx.NewTracingHTTPClient(10*time.Second, tlsConfig) // with OpenTelemetry
client := httpx.NewHTTPClient(10*time.Second, tlsConfig, httpx.WithFollowRedirects(3)) // explicit redirect opt-in
client := httpx.NewResilientHTTPClient(httpx.WithResilientIdleConnTimeout(30*time.Second)) // circuit breaker + kit transport defaults

// app.HTTPClient(infra) is pre-configured (tracing-aware if app/tracing.Module is registered)
```

Kit-created outbound HTTP clients block redirects by default and return
`httpx.ErrRedirectBlocked`. Enable redirects only when the downstream contract
requires them, and always use a small hop limit with `WithFollowRedirects` or
`WithResilientFollowRedirects`.
`WithTLSConfig` and `WithResilientTLS` snapshot caller-owned TLS configs when
the option is created; later mutation of the original `*tls.Config` does not
change the server or resilient client.

Package-level `websocket.Handle` tracks upgraded connections for graceful
shutdown. Drain them with `websocket.Shutdown(ctx)` alongside the HTTP server;
use `websocket.NewHub` plus `Hub.Shutdown` only when separate listeners or test
fixtures need isolated connection registries.

## Safe Redirects

Validate untrusted redirect targets before passing them to `http.Redirect`.
Relative targets stay local; absolute targets must match an explicit allowlist.

```go
target, err := httpx.SafeRedirect(r.URL.Query().Get("next"), "accounts.example.com")
if err != nil {
    target = "/"
}
http.Redirect(w, r, target, http.StatusSeeOther)
```

`SafeRedirect` rejects scheme-relative URLs (`//evil.example`), encoded
scheme-relative paths, userinfo, backslashes, control bytes, non-HTTP schemes,
malformed percent escapes, and absolute hosts outside the allowlist.

Use `httpx/urlutil.AppendPaths` for static URL construction where each dynamic
part must remain one path segment. It preserves harmless existing percent
escapes, but re-encodes encoded separators and dot segments so caller-supplied
parts cannot smuggle extra path levels.

## Request ID

The `httpx/middleware/requestid` package sets a unique request ID on every request (from `X-Request-Id` header or auto-generated). Extract it in handler code via `core/contextutil`:

```go
reqID := contextutil.RequestID(r.Context()) // core/contextutil
```

The middleware stores the ID using `contextutil.SetRequestID(ctx, id)`, so retrieval is always via `contextutil.RequestID(ctx)`.

## Other Middleware

```go
// CSRF (defense-in-depth, use both):
csrf.New(
    csrf.WithSecrets(cfg.CSRFSecret, cfg.PreviousCSRFSecrets...),
    csrf.WithAllowedOrigins(cfg.PublicOrigin),
)                           // double-submit cookie + HMAC token validation
csrf.RequireJSONContentType // rejects POST/PUT/PATCH with bodies without JSON Content-Type

// Request timeout (503 on expiry, 408 when a body read hits its deadline, 503 when
// cancelled before the handler answered; never an empty 200; skips WebSocket upgrades):
timeout.Timeout(30 * time.Second)

// Max body size (413 on excess):
maxbody.MaxBodySize(10 << 20) // 10 MiB

// CORS: install only on browser cross-origin APIs, with explicit origins.
// Omit the middleware entirely when no CORS API is exposed.
cors.New(cors.WithAllowedOrigins("https://app.example.com"))

// Client IP (proxy-aware, for rate limiting):
ip := clientip.ClientIP(r) // trusts X-Real-IP, X-Forwarded-For from loopback peers only
```

## Requests in Flight

Rate limits bound how often each client calls, not how many requests the server
holds when many call at once. `app/http.WithInFlightLimit` bounds those: a
request waits for one of the bulkhead's slots at most its `MaxQueueWait`, and is
refused with 503 and `Retry-After` (1 s, `inflight.WithRetryAfter`) when none
frees, so a server past its capacity sheds load instead of piling it up. A
bulkhead that waits must cap its waiters (`WithMaxQueue`) and wait less than
the stack's timeout:

```go
slots := bulkhead.New("api", 256,
    bulkhead.WithMaxQueueWait(100*time.Millisecond), // a short burst waits
    bulkhead.WithMaxQueue(256),                      // and no more than this many
    bulkhead.WithMetrics(bulkhead.NewMetrics()))
apphttp.Module(
    apphttp.WithStackOptions(stack.WithBodyDeadline(2*time.Second, 256<<10)),
    apphttp.WithInFlightLimit(slots, inflight.WithErrorWriter(writeProblem)))
```

A slot bounds work, not a client's pace:

- The limit runs at `app.PhaseInFlight`, after the rate limit: a client over its
  limit is refused before it waits for a slot.
- It reads the whole body before the request takes a slot, so a client that
  sends its body slowly holds none, and a request never reads its body while it
  holds one. A body over `inflight.WithMaxBody` (1 MiB; set it to the largest
  ordinary body) is answered 413, one that fails to arrive 408, both without a
  slot. The body is held in 4 KiB chunks, charged against
  `inflight.WithBodyBudget` (64 MiB for all requests together) once bytes arrived
  for them; past it a request with a body is refused with 503.
- `stack.WithBodyDeadline`, which the limit requires with a minimum rate, bounds
  how slowly a body may come: each read waits at most the idle time, all reads
  together idle + bytes/minRate, never past the request timeout or the server's
  `ReadTimeout`.
- Only ordinary requests count (`stack.IsOrdinary`): WebSocket upgrades on
  `WithWebSocketPaths`, reads under `WithStaticPaths` and `WithStreamingRoutes`
  keep no slot, so one client holding long requests cannot starve the short
  ones. Exempt other long requests with `inflight.WithExempt`, or give them a
  second `WithInFlightLimit` of their own.
- The budget is shared, and nobody is signed in before the body is read: clients
  that send large bodies and then hold them open can spend it, and every request
  with a body (signed-in ones too) is refused until they stop. Cap each client
  address's share with `inflight.WithBodyBudgetPerAddress(n, trustedProxies)`
  (IPv6 counted by its /64), so it takes many addresses, not one. Size it so the
  rate limit makes that expensive: a body is held about
  min(idle + maxBody/minRate, timeout, `ReadTimeout`), and the budget should be
  at least the rate limit's allowance per second, summed over clients, times
  maxBody times that hold. A short idle and a high minimum rate keep the hold at
  a few seconds (2 s and 256 KiB/s hold a 1 MiB body about 6 s).
- Time spent reading the body counts toward the request timeout, so the
  bulkhead's wait must stay below it (`WithInFlightLimit` panics otherwise).

A slot is held until the handler returns. Metrics: `bulkhead_in_flight{name}`
and `bulkhead_acquisitions_total{name,outcome="full"}` (refused). Without the
app Builder, mount `inflight.Middleware(slots, inflight.WithExempt(notOrdinary))`
after your rate limiter, inside `stack.Default`.

## Uploads and Downloads (Streaming Routes)

The stack's timeout buffers each response up to 1 MiB (500 above) and gives every
route 30 seconds, and the server's `ReadTimeout` and `WriteTimeout` (35 s each)
cut off longer transfers. Name the routes that move large bodies with
`stack.WithStreamingRoutes`; each gets its own deadlines and streams unbuffered,
while every other route keeps the buffering timeout and the server timeouts stay
short:

```go
handler := stack.Default(mux, logger, stack.WithStreamingRoutes(
    stack.StreamingRoute{Pattern: "POST /files", Timeout: 5 * time.Minute, Idle: 30 * time.Second, MinRate: 16 << 10},
    stack.StreamingRoute{Pattern: "GET /files/{id}/content", Timeout: 5 * time.Minute, Idle: 30 * time.Second, MinRate: 16 << 10},
))
// With app.Builder: apphttp.Module(apphttp.WithStackOptions(stack.WithStreamingRoutes(...)))
```

- `Pattern` is an `http.ServeMux` pattern and matches as the mux would (`GET`
  also matches `HEAD`; a path the mux would redirect, or a 405, matches none).
- `Timeout` bounds the request: the handler's context and the connection's read
  and write deadlines (set through `http.ResponseController`) end with it.
- `Idle` is the longest one body read waits for the client's next bytes, or one
  32 KiB write waits for the client to take it.
- When the handler returns, the read deadline moves to `Idle` from then (to now
  when a body read already ran into its deadline, so the handler's answer to
  that failure is not spent on draining a dead body) and the write deadline
  `Idle` past that, so net/http's drain of unread body and then the response
  tail stay bounded. Keep the server's `WriteTimeout` above zero (the kit's
  default is 35 s): it resets the
  write deadline for the next request on the connection, which otherwise
  inherits this one. A handler that hijacks the connection keeps the route's
  deadlines on it and must set its own.
- `MinRate` (bytes per second, 0 off) is measured on bytes moved: the body's
  reads together may wait `Idle + read/MinRate`, the response's writes
  `Idle + written/MinRate`. Time the handler spends between reads or writes
  (storage, a queue slot) does not count. A too-slow transfer fails with
  `stack.ErrTransferTooSlow` (it wraps `os.ErrDeadlineExceeded`).

The handler sees its context end rather than a 503; enforce body size limits
in it (or with `maxbody`). The routes apply with `stack.WithoutTimeout` too.

## Web App

`webapp.New` serves a built single-page app (for example a Vite build
embedded with `go:embed`): files by path, `index.html` for every other path,
precompressed `.br`/`.gz` siblings by `Accept-Encoding`, ETags, and a year of
immutable caching under the hashed prefix. Mount it behind
`stack.WithStaticPaths` so large files stream instead of going through the
timeout middleware's 1 MiB buffer:

```go
app, err := webapp.New(dist, webapp.WithImmutable("assets/"))
if err != nil {
    return err
}
mux.Handle("/", app)
handler := stack.Default(mux, logger, stack.WithStaticPaths("/assets/"))
```

To mount the same build below a path, build assets with relative URLs, include
`<base href="/">` in its index, and pass `webapp.WithBasePath("/accounts")`.
Strip that prefix before the handler and use `/accounts/assets/` for the stack's
static paths. The option rewrites the index once; precompressed assets are kept.

## Typed Handlers (Reduce Boilerplate)

Generic handlers that auto-decode JSON, validate, call your function, and encode the response:

```go
// POST with JSON body — decodes, validates, encodes response:
httpx.Handle(mux, "POST /users", logger, func(ctx context.Context, r *http.Request, req CreateUserRequest) (UserResponse, error) {
    user, err := svc.Create(ctx, req)
    if err != nil { return UserResponse{}, err } // auto-mapped via apperror
    return toResponse(user), nil
})

// GET with no body — just returns a response:
httpx.HandleNoBody(mux, "GET /users/{id}", logger, func(ctx context.Context, r *http.Request) (UserResponse, error) {
    id := r.PathValue("id")
    return svc.GetByID(ctx, id)
})

// POST returning 201 Created — custom status code:
httpx.HandleStatus(mux, "POST /orders", logger, func(ctx context.Context, r *http.Request, req CreateOrderRequest) (int, OrderResponse, error) {
    order, err := svc.Create(ctx, req)
    if err != nil { return 0, OrderResponse{}, err }
    return http.StatusCreated, toOrderResponse(order), nil
})
```

All three automatically:
- Decode JSON with 1MB body limit
- Validate using `validate.Struct()` (returns 400 with field details)
- Map `core/apperror` types to HTTP status codes via `WriteServiceError`
- Encode success responses as JSON; error responses include `Cache-Control: no-store`

## Middleware Chains (Custom Ordering)

When `stack.Default()` doesn't fit, use `stack.Chain` for explicit composition:

```go
chain := stack.NewChain(
    middleware.Metrics,
    middleware.RequestID,
    middleware.Logging(logger),
)

// Immutable — Append returns a new chain:
withAuth := chain.Append(auth.JWT(provider))

handler := withAuth.Then(mux)     // or .ThenFunc(fn)
chain.Len()                        // number of middlewares
```

## Idempotency Middleware

Deduplicates requests by `Idempotency-Key` header:

```go
store := idempotency.NewMemoryStore() // use redisstore.New or pgstore.New in production
mux.Handle("/api/", idempotency.Middleware(store,
    idempotency.WithTTL(24*time.Hour),           // default
    idempotency.WithHeader("Idempotency-Key"),   // default
    idempotency.WithRequiredMethods("POST", "PUT", "PATCH"), // default
)(apiHandler))
```

- GET/HEAD/OPTIONS pass through without requiring the header
- POST/PUT/PATCH without the header return 400
- First request: captures response, stores it, returns normally
- Subsequent requests with same key: replays cached response
- Cache write/unlock work after the handler uses a bounded detached context
  that preserves request values such as tenant, trace, and logger data while
  surviving caller cancellation
- The middleware's own refusals (key missing or invalid, unauthenticated,
  header invalid, body unreadable or too large, key in flight, key reused,
  store failed) are written with `httpx.WriteError`; `WithRefusal(func(w, r,
  status, reason))` hands each to the service with its `Reason`, so a service
  that answers in RFC 9457 problem details maps each to its own type

## Path Parameters

```go
// UUID path parameter with validation:
id, ok := httpx.ParsePathID(w, r, "id") // writes 400 on invalid UUID
if !ok { return }

// Uint path parameter:
id, ok := httpx.ParseID(r) // from {id} wildcard

// Partial update helper (only sets non-nil fields):
updates := make(map[string]any)
maputil.SetIfNotNil(updates, "name", req.Name)   // *string
maputil.SetIfNotNil(updates, "age", req.Age)      // *int
```

## Anti-Patterns

- **Never** create or serve with `net/http` server entrypoints (`http.Server{}`, `http.ListenAndServe`, `http.Serve`) directly — use `httpx.NewServer` for safe defaults.
- **Never** use `http.DefaultClient` — use `httpx.NewHTTPClient` or `app.HTTPClient(infra)`.
- **Never** manually order middleware — use `stack.Default` with `WithOuter`/`WithInner`.
- **Never** pass `nil` JWT provider to `auth.JWT` — it panics by design.
- **Never** use `r.URL.Path` for metrics labels — use `r.Pattern` (Go 1.22+) to avoid cardinality explosion.

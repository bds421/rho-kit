# Resilience — Retry & Circuit Breaker

Packages: `resilience/retry`, `resilience/circuitbreaker`

Snippet status: Go blocks in this recipe are illustrative fragments unless
explicitly introduced as generated or executable code. Buildable golden-path
evidence lives in `cmd/kit-new` scaffold tests and `examples/agentic-service`.

## When to Use

| Scenario | Use |
|---|---|
| Transient failures (network blips, 503s) | `retry.Do` with `DefaultPolicy()` |
| Long-running worker that must restart on failure | `retry.Loop` with `WorkerPolicy()` |
| External service degrading (cascading failure risk) | `resilience/circuitbreaker` |
| External call that may fail and also flap | Both: circuit breaker wraps function, retry wraps CB |
| Permanent errors (bad input, disabled feature) | Neither — use `apperror.NewPermanent()` |

## Retry

### Policies

```go
// Default: 3 retries, 1s base delay, 30s max, 2x factor, ±25% jitter
retry.DefaultPolicy()

// Worker: unlimited retries, 3s base, 60s max, resets counter after 30s stable run
retry.WorkerPolicy()
```

### Single-Shot Retry

```go
err := retry.Do(ctx, func(ctx context.Context) error {
    return callExternalService(ctx)
}, retry.WithRetryIf(retry.RetryIfNotPermanent))
```

### With Custom Policy

```go
err := retry.DoWith(ctx, retry.DefaultPolicy(), func(ctx context.Context) error {
    return callAPI(ctx)
},
    retry.WithMaxRetries(5),
    retry.WithBaseDelay(500*time.Millisecond),
    retry.WithOnRetry(func(err error, attempt int, delay time.Duration) {
        logger.Warn("retrying", "attempt", attempt, "delay", delay, "err", err)
    }),
)
```

### Worker Loop (Infinite Restart)

```go
// Blocks until ctx cancelled. Logs restarts. Resets backoff after 30s of stability.
retry.Loop(ctx, logger, "email-consumer", func(ctx context.Context) error {
    return consumer.Run(ctx) // restarted on error
})
```

### Options

| Option | Description |
|---|---|
| `WithMaxRetries(n)` | 0=no retry, -1=unlimited |
| `WithBaseDelay(d)` | Initial delay |
| `WithMaxDelay(d)` | Delay cap |
| `WithFactor(f)` | Exponential multiplier |
| `WithJitter(f)` | ±fraction (0.25 = ±25%) |
| `WithFullJitter()` | Each delay drawn from zero up to the backoff ("full jitter"; replaces `Jitter`; `Policy.Rand` makes it deterministic in tests) |
| `WithDelayOverride(fn)` | Wait `fn(err)` instead of the backoff when positive (capped at `MaxDelay`) |
| `WithStableReset(d)` | Reset counter if fn ran this long before failing |
| `WithRetryIf(fn)` | Predicate — return false to stop retrying |
| `WithOnRetry(fn)` | Callback per retry (logging, metrics) |

### RetryIfNotPermanent

```go
retry.WithRetryIf(retry.RetryIfNotPermanent)
```

Skips retry when error wraps `apperror.PermanentError`. Use this for most external calls to avoid retrying structurally broken requests.

### Scheduled Retries of HTTP Attempts

Work retried by storing its next attempt time (a leased delivery, see
`batchworker.DrainLeased` in [utilities](utilities.md)) asks the policy what
follows an attempt instead of waiting in place:

```go
delay, again := policy.AfterHTTP(d.Attempts, status, err)
if again { d.NextAttemptAt = now.Add(delay) } else { d.NextAttemptAt = nil }
```

2xx is done; 408, 429 and 5xx back off (`Delay(attempt-1)`, drawn from zero
up to it under `FullJitter`; a positive `DelayOverride`, else the
`RetryAfter` of a `retry.StatusError` in err, is waited as given; all capped
at `MaxDelay`); other answers are final; with no answer `RetryIf` decides
(an attempt its lease cut short fails with `context.DeadlineExceeded` and is
retried); an attempt past `MaxRetries` stops. `retry.RetryableStatus(status)` is the status rule alone,
which `httpx/webhook` uses too.

An HTTP client reports an answer outside 2xx as
`&retry.StatusError{Status, RetryAfter}` (`httpx.ParseRetryAfter` reads the
header; `httpx/webhook` returns one): `Do`, `DoWith`, `Loop` and `AfterHTTP`
then wait the Retry-After instead of the backoff, and `AfterHTTP(attempt, 0,
err)` takes the status from it. Retries that many callers start at once
(deliveries an outage held back) spread best with `FullJitter`:

```go
policy := retry.Policy{MaxRetries: 5, BaseDelay: 30 * time.Second, MaxDelay: time.Hour, Factor: 2, FullJitter: true}
wait, _ := httpx.ParseRetryAfter(resp.Header.Get("Retry-After"), now)
delay, again := policy.AfterHTTP(d.Attempts, 0, &retry.StatusError{Status: resp.StatusCode, RetryAfter: wait})
```

## Circuit Breaker

Three states: **Closed** (normal) → **Open** (fail fast) → **Half-Open** (probe).

```go
cb := circuitbreaker.NewCircuitBreaker(5, 30*time.Second,
    circuitbreaker.WithName("payment-gateway"),
    circuitbreaker.WithPermanentSuccess(), // apperror.Permanent = success (not failure)
    circuitbreaker.WithOnStateChange(func(name string, from, to circuitbreaker.State) {
        logger.Warn("circuit breaker state change", "name", name, "from", from, "to", to)
    }),
)

err := cb.Execute(func() error {
    return paymentGateway.Charge(ctx, amount)
})
if errors.Is(err, circuitbreaker.ErrCircuitOpen) {
    return apperror.NewPermanent("payment service temporarily unavailable")
}

cb.State()      // "closed", "open", "half-open"
cb.StateValue() // typed State constant
```

### Options

| Option | Description |
|---|---|
| `WithName(s)` | Label for metrics/logs |
| `WithInterval(d)` | Rolling window for clearing failure counts |
| `WithMaxRequests(n)` | Allowed requests in half-open state |
| `WithOnStateChange(fn)` | Callback on state transitions |
| `WithIsSuccessful(fn)` | Custom success predicate |
| `WithPermanentSuccess()` | Treat `apperror.Permanent` as success |
| `WithIsExcluded(fn)` | Errors that are neither success nor failure (default: `context.Canceled`) |

### A Breaker per Key

A client that calls many dependencies (each host of an egress client, each
receiver of webhooks) keeps one breaker per key, so one failing dependency
pauses only its own calls:

```go
breakers := circuitbreaker.NewKeyed(5, time.Minute, 1024) // threshold, cooldown, at most 1024 keys
err := breakers.ExecuteCtx(ctx, host, func(ctx context.Context) error { return call(ctx, host) })
```

Every key's breaker shares the options; a key never becomes a metric label.
Past the bound a new key drops the closed breakers first, and only when all
are open, one open one. `security/netutil.WithEgressBreaker` builds on it.

### Nil Receiver

A nil `*CircuitBreaker` panics on every method, so missing wiring fails
fast instead of running a dependency unguarded.

## Combined Pattern

```go
cb := circuitbreaker.NewCircuitBreaker(5, 30*time.Second)

err := retry.Do(ctx, func(ctx context.Context) error {
    return cb.Execute(func() error {
        return externalService.Call(ctx)
    })
}, retry.WithRetryIf(func(err error) bool {
    // Don't retry when circuit is open — wait for cooldown
    return !errors.Is(err, circuitbreaker.ErrCircuitOpen) &&
        retry.RetryIfNotPermanent(err)
}))
```

## Anti-Patterns

- **Never** retry `apperror.PermanentError` — always use `RetryIfNotPermanent` or check manually.
- **Never** retry when circuit is open — it defeats the purpose of fast-failing.
- **Never** use `retry.Loop` for one-shot operations — it never returns until ctx is cancelled.
- **Never** set `MaxRetries: -1` without `StableReset` — backoff grows unbounded without reset.
- **Never** use very short circuit breaker cooldowns (<5s) — half-open probes hit the degraded service too aggressively.

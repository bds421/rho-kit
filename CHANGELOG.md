# Changelog

## v2.97.2 — 2026-12-22

### data/apikey/postgres

- **fix: revoking a rotated key takes effect at once.** `Store.Revoke` left
  a key alone that already had a revocation time, including the future one
  `Manager.Rotate` sets, so the old key kept working until its overlap
  ended. An earlier time now replaces a later one, as in
  `apikey.MemoryRepository`.

## v2.97.1 — 2026-12-18

### infra

- **fix: a refused database, Redis or storage setting is named in the
  startup log.** The configuration errors of `infra/sqldb`,
  `infra/redis` and the storage backends (`s3backend`, `azurebackend`,
  `gcsbackend`, `localbackend`, `sftpbackend`), the endpoint checks of
  `infra/storage` (`ValidateEndpointURL`, `ValidateEndpointURLAllowingInsecure`)
  and `s3backend`'s URL template and `Config.Bucket` checks are built with
  `redact.Safe`/`Safef`, so `app.Main` logs them as `error_message` (for
  example `STORAGE_S3_BUCKET is required`) instead of only
  `<redacted error: *errors.errorString>`. They name variables, never
  values: the `name` passed to `ValidateEndpointURL` and
  `redis.ValidateRedisURL` must be a setting's name. A repeated query
  parameter of `DATABASE_URL` is named only when it is one of libpq's
  parameters (such as `sslmode`); any other name stays out of the error
  (`sqldb: DATABASE_URL repeats a query parameter`), as the DSN is a
  secret.

## v2.97.0 — 2026-12-15

### auth/oauth2

- **fix: a logout token signed with a just-rotated key is busy, not
  invalid, while or right after another token fetched the keys.**
  `VerifyLogoutToken` answers `ErrLogoutTokenInvalid` for a token's key
  only when a key fetch that started after the token arrived succeeded and
  its keys do not verify it. Otherwise it answers `LogoutKeysBusyError`
  (RetryAfter until the next fetch is allowed, at least 1 s): a fetch too
  soon after the last one, a failed or cut-short fetch (also for the calls
  that waited for it), or a wait whose context ended. A failed key fetch,
  such as a redirect the client refuses, is now busy, not invalid. Before,
  go-oidc's remote key set let a call share a fetch from before it, and the
  token was refused for good. The logout key set is now the kit's own: keys
  another call's fetch brought are tried first, one fetch at a time with
  the call's context and the `WithFlowHTTPClient` client itself, at most
  1 MiB read, keys with `use: enc` skipped. The busy error unwraps to why
  the keys could not be fetched (redacted, with safe messages such as
  `fetch the key set: status 404`), so a failing key set URL can be logged
  and told apart from a rotation; `ErrLogoutKeysBusy` reads "the
  provider's current keys could not be fetched yet".

## v2.96.0 — 2026-12-12

Breaking for own `server.Store` implementations of `auth/oauth2/server`
(refresh families below), and for refresh tokens issued by v2.95.0: they
are refused (`invalid_grant`, nothing ends) and their client signs in
again. `Store.Token` returns access tokens only: a store that still holds
v2.95.0 refresh tokens in its token table filters or deletes them
(`AccessToken` also refuses a token with the refresh prefix or one that
lives longer than `AccessTokenLifetime`).

### auth/oauth2/server

- **breaking: a copy of a refresh token ends its grant at any age, in one
  record per grant.** A refresh token is now `<prefix><family>.<secret>`:
  the family is a random 128-bit value made with the grant's first
  tokens and stored only as its hash; the secret is new on every
  rotation. The store keeps one `Family` per grant with the current
  secret, and the previous one with its use and sealed answer only for
  `RefreshGrace`. The previous token within the grace gets its answer
  again; any other token of the family ends the grant however old it is
  (RFC 9700 section 4.14.2). Only the token rotated last counts as a
  retry: after a burst s1 to s2 to s3, a late s1 ends the grant. A refresh
  that loses a rotation race to two rotations is refused without ending
  the grant and reported as the event `refresh_race_lost`. An unknown
  family ends nothing, so knowing a grant's id ends no grant. No part of
  a refresh token may be logged: the family is its first 22 characters
  after the prefix. Before, every rotated token stayed as its own row
  until the grant ended, and deleting them earlier lost the detection. `Store` changes: `Redeem` takes the first `Family` instead of
  a refresh `Token`; `Family`, `RotateFamily` (a compare-and-set on the
  current secret, `ErrUsed` when it moved) and `ClearPrevious` replace
  `Rotate`; `Token` is an access token only (no `Refresh`, `UsedAt`,
  `Successor`); `DeleteGrantTokens` and `DeleteExpired` include families.
  `Sweep` calls `ClearPrevious` with the grace. `Revoke` with any refresh
  token of a family ends its grant.

## v2.95.0 — 2026-12-12

### auth/oauth2/server (new module)

- **feat: an MCP server can be its own OAuth 2.1 authorization server.**
  The new module does the protocol half of the MCP authorization
  specification for one resource: the two metadata documents, Client ID
  Metadata Documents through the caller's guarded client, Dynamic Client
  Registration, the code flow with PKCE S256 and `iss` (RFC 9207), opaque
  tokens stored as hashes, refresh rotation, and revocation (RFC 7009).
  A code used twice by its client, or a refresh token used again after a
  one-minute retry grace, ends the grant; a retry within the grace gets
  the same answer. The application answers the `Grants` port and keeps
  its users, consent page, scopes and audit; `Sweep` deletes what is over
  and dynamic clients no grant names.

## v2.94.0 — 2026-12-11

### data/queue/riverqueue

- **feat: a service can hold back the work of one part of it.**
  `periodic.Options.Middleware` runs River middleware around every job
  the registry's clients work, the tasks' runs included.
  `Registry.Queues` and `Registry.Tasks` name what was registered so far,
  so a service that lets several parts register on one registry knows
  which queues and tasks are a part's, and `periodic.TaskOf` names the
  task a run belongs to. Without middleware nothing changes.

## v2.93.0 — 2026-12-11

### all modules

- **fix: Go 1.27.5 and golang.org/x/net v0.64.0.** They close GO-2026-7038,
  7049, 7051 and 7052 in net/http, its HTTP/2 and encoding/json; every
  module now needs Go 1.27.5.

### security/netutil

- **feat: a slow answer can pause its receiver.** `EgressBreaker.Slow`,
  when set, counts an answer whose headers took longer than `Slow` as a
  failure of its breaker key, like a 408 or 5xx; the answer still reaches
  the caller. A receiver that answers only near the caller's timeout no
  longer keeps its breaker closed while it holds the caller's workers.
  Zero keeps the behaviour of before.

## v2.92.0 — 2026-12-10

### infra/sqldb/pgx

- **feat: a server CA that rolls over is trusted without a restart.**
  `Config.RootCAs` is called on every TLS handshake, and the server's
  chain and host name are verified against the pool it returns
  (`core/tlsclone.PeerVerifier`), so a pool keeps connecting after the
  database's certificate moved to a CA its process did not know at
  start. It requires `sslmode=verify-full`.

## v2.91.0 — 2026-12-10

### crypto/envelope

- **feat: one process seals what only another opens.**
  `crypto/envelope/kekhpke` is an asymmetric KEK: each DEK is sealed with
  HPKE (RFC 9180, `crypto/hpke`) to a public key. `NewSealer(id, pub)`
  only wraps and opens nothing (`ErrSealOnly`); `NewKEK(id, priv)` wraps
  and unwraps and rotates like `kekstatic` (`AddKey`, `Rotate`,
  `RemoveKey`, `Close`). Keys are `crypto/hpke` keys of any KEM: X-Wing for
  keys made in Go, X25519 or a NIST curve for PEM keys made with openssl
  (`ParsePrivateKeyPEM`, `ParsePublicKeyPEM`). The key ID is bound into
  each wrap. HPKE's base mode authenticates no sender: a sealer keeps
  values secret, not authentic beyond their binding. Needs Go 1.26 or newer.
- **feat: values move from one kind of KEK to another.**
  `envelope.WithOlder(current, older...)` wraps with `current` and unwraps
  with the first KEK that opens a wrap, so `RewrapColumn` moves values a
  symmetric key sealed under an asymmetric one. Name the current KEK's keys
  apart from the older ones'.

### crypto/envelope/pgcolumn

- **feat: a column whose rows are under different KEKs re-wraps one part
  at a time.** `Spec.Where` is the program's own SQL condition; every
  statement reads and replaces only the rows it holds for.

## v2.90.0 — 2026-12-10

### app/postgres

- **fix: a service that lost its database is not ready.** The pool's health
  check (`postgres`, and `postgres-<name>` of a `Named` pool) is critical:
  a failed ping answers readiness with 503 instead of 200 degraded, as the
  Redis module's check does, so the load balancer stops sending requests
  that would all fail. A service that keeps serving without its database
  passes `postgres.WithNonCriticalHealth()` to keep the previous answer; a
  service that added a critical ping of its own can drop it.

### httpx/middleware/idempotency

- **feat: a service writes the middleware's refusals in its own format.**
  `WithRefusal(func(w, r, status, reason))` receives each refusal with its
  `Reason` (`ReasonKeyMissing`, `ReasonKeyInvalid`, `ReasonUnauthenticated`,
  `ReasonHeaderInvalid`, `ReasonBodyUnreadable`, `ReasonTooLarge`,
  `ReasonInFlight`, `ReasonReused`, `ReasonStoreFailed`), so a service that
  answers in RFC 9457 problem details maps each to its own type instead of
  rewriting the `{error, code}` envelope. Unset, the answers are unchanged.

### infra/sqldb/pgx

- **feat: `Config.Tracer` traces the pool's statements.** A
  `pgx.QueryTracer` on the config is set on every connection of the pool,
  so a test records the statements an operation sends through the store's
  own pool (inside `InTx` too) instead of running it in a transaction of a
  separately traced pool. A tracer that also implements pgx's batch, copy,
  prepare, connect, acquire or release tracer interfaces traces those too.

### data/queue/riverqueue, app

- **feat: the job queue stops softly, within a budget of its own.**
  `periodic.Run(client, periodic.WithSoftStop(soft, hard))` starts the
  client on a context the stop does not cancel; when the background's
  context ends, the client takes no new job, lets the running ones finish
  for up to `soft`, then cancels what still runs and waits up to `hard`.
  `periodic.Run(client)` keeps cancelling the running jobs at once.
  `periodic.Run` gained variadic `RunOption`s: its calls compile
  unchanged, but a `Run` stored in a typed func variable needs the new
  type `func(*river.Client[pgx.Tx], ...periodic.RunOption) func(context.Context) error`.
  `Infrastructure.BackgroundWith(name, fn, opts...)` registers a
  background with lifecycle component options, so
  `lifecycle.StopBudget(soft+hard)` gives it that long to stop instead of
  its share of the runner's stop timeout (at most 5 s).

### resilience/retry

- **feat: full jitter.** `Policy.FullJitter` (`WithFullJitter()`) draws each
  delay of `Delay`, `NewBackoff`, `AfterHTTP`, `Do`, `DoWith` and `Loop` from
  zero up to the backoff instead of ±`Jitter` around it, so the retries of
  many callers that failed together spread out. `Policy.Rand` replaces the
  random source, for tests. Without it the jitter is unchanged.
- **feat: an HTTP answer's Retry-After.** `StatusError{Status, RetryAfter}`
  is an answer outside 2xx as an error; `Do`, `DoWith`, `Loop` and
  `AfterHTTP` wait its Retry-After (at most `MaxDelay`) instead of the
  backoff unless `DelayOverride` gives a wait, and `AfterHTTP` called with
  status 0 takes the status from it.

### resilience/circuitbreaker

- **feat: a breaker per key.** `NewKeyed(threshold, cooldown, maxKeys,
  opts...)` keeps one breaker per key (each host a client calls), at most
  `maxKeys`, dropping closed ones first.

### security/netutil

- **feat: a circuit breaker per host for the egress client.**
  `WithEgressBreaker(EgressBreaker{Threshold, Cooldown, MaxHosts, Key})`
  pauses the calls to a host after it failed several in a row (no answer,
  408 or 5xx; not 429, a refused or a canceled call): they fail at once
  with `ErrEgressHostDown` until its cooldown ends. `Key` keys the breakers
  by something other than the host and port, such as an owner and URL.

### httpx/webhook

- **fix: a retried delivery waits the receiver's Retry-After.** A 408, 429
  or 5xx is a `retry.StatusError` with the answer's Retry-After, which the
  retry policy waits instead of its backoff, at most its `MaxDelay`. Its
  error reads `webhook: receiver returned HTTP status 503` where it read
  `webhook: receiver returned 503`; a 3xx or 4xx keeps the old text. A
  caller that matched the text takes the status with `errors.As` into a
  `*retry.StatusError`. With the default policy a synchronous `Send` now
  waits up to `MaxDelay` (30 s) before each retry when the receiver sends
  Retry-After; under a tight context pass `WithRetryPolicy` with a lower
  `MaxDelay`.

### data/queue/riverqueue, infra/outbox, infra/outbox/postgres, security/netutil

- **feat: gauges of how long jobs and outbox entries wait and when a
  certificate ends.** `riverqueue.NewBacklogCollector(pool)` reports per
  queue `riverqueue_oldest_due_job_age_seconds` (the oldest job in state
  available, retryable or scheduled whose `scheduled_at` has passed, so a
  queue without a leader to promote its jobs shows its age) and
  `riverqueue_discarded_jobs` (within `WithDiscardWindow`, default 1h),
  read from `river_job` at scrape (`WithSchema`, `WithScrapeTimeout`,
  `WithLogger`). The outbox relay reports
  `outbox_oldest_pending_age_seconds` over a store that implements the new
  optional `outbox.OldestPendingObserver`, which `infra/outbox/postgres`
  does (`Store.OldestPending`), and has no series before such a store
  reported; the age grows at scrape while a relay is wedged, and a relay
  whose claim comes back empty refreshes its gauges at its first claim and
  when they last showed a backlog, since another replica may have drained
  it. `netutil.NewCertificateMetricsCollector(src, name)` reports
  `tls_certificate_expiry_timestamp_seconds` for the source's leaf and
  the trusted CA its chain ends in, read on every scrape. The outbox
  dashboard shows the age and `RhoKitOutboxEntryWaiting` alerts on it.

### crypto/envelope, crypto/envelope/pgcolumn (new module)

- **feat: re-wrap a stored column of sealed values under the current key.**
  `envelope.RewrapColumn(ctx, column, kek)` reads a `Column` in batches
  (`WithRewrapBatch`, default 500), skips the values already under the
  KEK's current key, re-wraps the others with `Encryptor.Rewrap` and
  replaces each only where its row still holds the value read, so a run is
  idempotent, a run that stopped half-way is finished by the next, and a
  value a writer sealed meanwhile is kept. It returns a `RewrapCount`
  (re-wrapped, current, changed, failed); a value it cannot re-wrap does
  not stop the others. The new module `crypto/envelope/pgcolumn` is the
  PostgreSQL `Column`: `New(querier, Spec{Schema, Table, Key, Value})`
  reads in the order of a unique key column and quotes every name as an
  identifier.

## v2.89.0 — 2026-12-09

### auth/saml

- **feat: a sign-in can ask the identity provider to authenticate again.**
  `StartRequest.ForceAuthn` sets ForceAuthn on the AuthnRequest, and
  `Finish` refuses an answer whose AuthnInstant is missing or more than a
  minute older than the request with `ErrNotReauthenticated`, so a
  provider that reuses its session cannot pass as a fresh sign-in.
  `Result.AuthnInstant` is when the provider authenticated the user;
  `samltest` reads ForceAuthn and writes a chosen AuthnInstant.

## v2.88.0 — 2026-12-08

### httpx, httpx/middleware/timeout

- **fix: a request cut short is never answered with an empty 200.** When a
  body read hit the server's read deadline, net/http cancelled the request
  and the timeout middleware returned without writing, so net/http sent
  an empty 200 that a client read as success. The middleware now answers
  a request whose body read ran into a deadline with 408 (`TIMEOUT`;
  `Connection: close` on HTTP/1.x only, since on HTTP/2 it would close
  the whole shared connection with a GOAWAY) unless the handler answered
  itself, and any other cancellation it sees before the handler finished
  (client gone, server shutdown) with 503 (`UNAVAILABLE`). The handler
  timeout stays 503 (`TIMEOUT`). It waits up to the post-timeout grace for
  the handler first.
- **fix: `NewServer`'s read timeout covers the handler timeout.** The
  default `ReadTimeout` is 35 s (was 15 s), the stack's 30 s handler
  timeout plus the 5 s header read, as `WriteTimeout` already was, so a slow
  body read runs into the handler timeout, not the connection deadline.
  `WithReadTimeout` sets it; raise it with the handler timeout.

### httpx/middleware/stack

- **fix: a streaming route's answer to a stalled upload reaches the client.**
  After the handler, both deadlines were Idle from then; net/http drains the
  unread body before it writes the response, so the drain of a body that
  had already run into its deadline spent the whole Idle and the answer
  missed its write deadline: the client saw the connection close. A body
  whose read hit its deadline is no longer drained, and the write deadline
  is Idle past the drain's.

## v2.87.0 — 2026-12-07

### core

- **feat: `safecast.IntToInt16` and `Int64ToInt16`, with their `Try`
  variants, narrow to int16.** A smallint column or field had no bounded
  cast, so its callers cast by hand and silenced gosec G115.

## v2.86.0 — 2026-12-07

### realtime/centrifuge

- **feat: `ErrUnavailable` marks a policy or authorizer error as a decision
  that could not be made, not a refusal.** Every error of a connect or
  refresh policy or a channel authorizer was permission denied, which SDKs
  never retry: one failed lookup (a busy database at a token refresh)
  ended a browser's realtime until the page was reloaded. An error that
  wraps `ErrUnavailable` now gets the temporary internal error (100), on
  which the client reconnects, refreshes or subscribes again after its
  backoff; any other error still refuses for good.

## v2.85.0 — 2026-12-07

### httpx

- **feat: `inflight.WithBodyBudgetPerAddress(n, trustedProxies)` caps the
  body one client address holds before its slot.** The shared
  `WithBodyBudget` is spent before anyone is signed in, so one host with
  many slow bodies could get every request with a body refused for
  everyone. Now a request past its address's share (behind the trusted
  proxies, IPv6 by its /64) gets 503 and Retry-After; `Middleware` panics
  when the share cannot hold the largest body.

## v2.84.0 — 2026-12-07

### app/http

- **feat!: `WithInFlightLimit(slots, opts...)` replaces
  `stack.WithInFlightLimit` and takes the slot after the rate limit and
  after the body.** In the stack, a slot was taken before the rate limit
  and before the body arrived: a few addresses posting slowly within
  their allowance held every slot, and everyone else got 503.
  - The limit runs at the new phase `app.PhaseInFlight`, between the rate
    limit and the signed-request check, so a client over its limit is
    refused before it waits for a slot.
  - It reads the whole body before the request takes a slot, so a client
    that sends its body slowly holds none, and a request never reads its
    body while it holds one. A body over `inflight.WithMaxBody` (1 MiB by
    default) is answered 413, one that fails to arrive 408, both without
    a slot. The body is held in 4 KiB chunks, charged against
    `inflight.WithBodyBudget` (64 MiB for all requests together) once
    bytes arrived for them, so the budget is the memory bodies take; a
    request that finds it spent is refused with 503.
  - Slow senders cannot hold slots, but the byte budget is shared before
    anyone is signed in; size it against the rate limit
    (`docs/ai/http.md`).
  - Only ordinary requests count (`stack.IsOrdinary`); `inflight.WithExempt`
    passes others, and a second `WithInFlightLimit` gives them a limit of
    their own.
  - The Builder panics when the wait is not shorter than the stack's
    timeout, the default stack is off, or no `stack.WithBodyDeadline` with
    a minimum rate bounds the bodies; the middleware refuses a body that
    no deadline bounds (`stack.HasBodyDeadline`).

### httpx

- **feat: `stack.WithBodyDeadline(idle, minRate)` bounds how the body of an
  ordinary request arrives**, as a streaming route's `Idle` and `MinRate`
  do: each read waits at most `idle`, all together `idle + bytes/minRate`.
  The deadline is armed only while a read waits. All reads end by the
  request's timeout or the server's `ReadTimeout`, whichever comes first
  (30 s without either). What net/http reads after the handler waits at
  most `idle`, and a handler the timeout left behind reads no more and
  sets no deadline.
- **feat: `stack.IsOrdinary(r)`** tells middleware inside the stack whether
  a request runs under the buffering timeout (not a WebSocket upgrade,
  static read or streaming route), and `stack.Resolve(opts...)` returns
  the configuration `Default` builds.

## v2.83.0 — 2026-12-07

### httpx

- **feat: `stack.WithInFlightLimit(slots)` bounds the requests a server
  works on at once.** A request waits for a slot of the bulkhead at most
  its `MaxQueueWait`, and is refused with 503 and `Retry-After` (1 s,
  `inflight.WithRetryAfter`) when none frees, so a server past its
  capacity sheds load instead of piling up requests and goroutines. Only
  requests under the buffering timeout count: WebSocket upgrades on
  `WithWebSocketPaths`, reads under `WithStaticPaths` and
  `WithStreamingRoutes` hold no slot, so long requests cannot starve
  short ones. The slot is held until the handler returns, also after the
  timeout answered. A bulkhead that waits must cap its waiters
  (`WithMaxQueue`) and wait less than the stack's timeout, or
  construction panics; a client that leaves while it waits gets no
  answer. `inflight.WithErrorWriter` writes the 503 in the service's
  error format. The middleware alone is
  `httpx/middleware/inflight.Middleware`.

### resilience/bulkhead

- **feat: `Acquire(ctx)` takes a slot and returns its release func**, for
  work that is not a func returning an error; `ExecuteCtx` uses it.
- **feat: `WithMaxQueue(n)` caps how many callers wait at once**; one more
  is refused with `ErrBulkheadFull` without waiting.
- **feat: the gauge `bulkhead_in_flight{name}`** shows the slots held
  (`WithMetrics`). `MaxQueueWait()` and `MaxQueue()` return the settings.

## v2.82.1 — 2026-12-07

### httpx

- **fix: a server whose TLS config answers each handshake with its own
  config speaks HTTP/2.** `NewServer` makes such a config (`GetConfigForClient`,
  as `app/http.WithReloadingTLS` builds through
  `netutil.ReloadingServerTLS`) offer the server's protocols, `h2` and
  `http/1.1` by default. net/http adds them to its own copy of the
  server's config only, which those handshakes never saw, so every client
  fell back to HTTP/1.1 with one request per connection, and a proxy in
  front needed a connection per request in flight. A config that names
  its `NextProtos` itself keeps them.

## v2.82.0 — 2026-12-07

### infra/sqldb/pgx

- **feat: `WithPool(ctx, from, to)` moves one pool's queries to another
  for background work.** On that ctx, `Pool.Querier`, `Pool.InTx` and
  `Pool.Notify` of `from` use `to` when ctx carries no transaction; other
  pools are untouched. Background work keeps its own connections through
  the services built on the requests' pool. Stores that hold a
  `*pgxpool.Pool` (the outbox store and inbox, the audit log's
  `AppendChained`, River, the `pgstore` packages) are not redirected:
  build them on the background pool. A transaction in ctx always wins: it
  never moves to another pool and nothing nested takes a second
  connection; `RefuseNestedAcquire` checks each pool, and `AfterEnd` and
  `BeforeCommit` run as before on whichever pool runs the transaction.
  `to` runs `from`'s queries with its own rights, so it must reach the
  same database as the same role (`postgres.AlternateOf` checks that), and
  the ctx must never reach request handling. `Querier` on a nil or
  uninitialised pool now returns a querier whose calls fail instead of
  panicking.

### app/postgres

- **feat: `Named(name, cfg)` opens a second pool next to `Module`.** It is
  the module `postgres-<name>`, publishes its pool under
  `NamedResourceKey(name)` (read it with `NamedPool(infra, name)`), reports
  the health check `postgres-<name>` and labels its metrics with the
  instance `<name>`, never the main pool's `primary`. It takes no
  migrations and closes after the background tasks that use it. With
  `AlternateOf()` it compares its session with the main pool's at startup
  (database, `current_user`, `session_user`, `search_path`, the default
  read-only and isolation settings, the server's start time and recovery
  state) and refuses to start on any difference, naming the fields, which
  `pgxbackend.WithPool(ctx, main, named)` requires. A later `ALTER ROLE`,
  or a `SET ROLE` by application code on a pooled connection, is beyond a
  startup check.

### runtime/lifecycle

- **fix: the Runner no longer starts a component it already stopped.**
  `Run` starts each component on its own goroutine, and a shutdown right
  after startup could stop a component before its goroutine called
  `Start`; `Start` then ran after `Stop`, and a component whose `Start`
  waits for a later `Stop` (a server that shuts down before it listens)
  blocked `Run` for good. The Runner now records the stop under a lock and
  skips `Start` for a component already stopped. A Runner runs once: a
  component it stopped stays stopped.

## v2.81.0 — 2026-12-06

### infra/outbox

- **fix: a slow key no longer holds back the keyed relay.** With
  `WithPublishKey` the relay claimed the next batch only when every key
  of the current one had finished, so one key with a few entries in a row
  kept the other workers idle and a backlog grew. It now claims rolling:
  it keeps up to `WithBatchSize` entries claimed and not yet marked, and
  claims more as soon as at most half of them are left. A key has one run
  at a time; an entry of a key still running when it is claimed joins
  that run and keeps its slot meanwhile (at most the window's worth), so
  the order per key holds as before. Up to `WithMaxConcurrentPublishes`
  runs publish at once: with n above 1 a slow key takes one of the n slots
  and the other keys go on; with the default of 1 the keys still go one at
  a time, and a slow key still delays the rest. The entries that went out
  are marked together every 100 ms, every half batch size, when nothing is
  left running and when a claim needs their room, so at most a batch size
  of published entries waits for its mark, as before. After an entry fails
  for good, the entries of its key claimed while it ran are pending again
  before the next claim and go out before newer entries of the key. Holds after a failure (including the
  wait for stale recovery when the retry could not be recorded), the
  heartbeat of everything claimed, per-row fencing, shutdown within the
  5 s budget and the stop after a failed mark carry over. `FetchPending`
  is unchanged: the key is a Go function the store cannot evaluate, so an
  entry of a running key waits in its run instead of being skipped by the
  claim. Without `WithPublishKey` the relay is unchanged.

## v2.80.0 — 2026-12-06

Breaking for own `outbox.PendingResetter` implementations (`ResetPending`
takes a `notBefore` time) and for anyone relying on published outbox
entries being kept 7 days (the default is now 10 minutes; set
`WithRetention` to keep them longer).

### infra/outbox

- **feat: `WithPublishKey(key)` publishes a batch by key.** Each key's
  entries go out one after another in claim order, and up to
  `WithMaxConcurrentPublishes(n)` keys go out at once (one at a time
  without it). The next batch is claimed when every key of this one is
  done, so one relay keeps a key's order across batches. A failed entry
  holds back the rest of its key: those entries return to pending, due no
  earlier than the failed entry's retry, and entries of the key claimed
  before then are held back the same way; other keys go on. An entry that
  fails for good holds back its key only for that batch. When the store
  could not record the failure (a transient database error), the failed
  entry stays claimed until stale recovery returns it, and its key is held
  until then (`WithStaleDuration` plus ten poll intervals). Shutdown, the
  heartbeat, the per-row mark and the drain work as before. The order per
  key holds within one running relay, across its batches and retries. The
  hold lives in the relay's memory: entries of a key claimed after a
  restart can overtake an earlier entry still waiting for its retry, and
  replicas share no holds; a consumer that needs a strict order across
  restarts and replicas orders by its own sequence. A shutdown that ends a
  failing publish still keeps the rest of its key due no earlier than the
  retry. The store must implement
  `PendingResetter`; `NewRelay` panics otherwise. Without a key function
  the relay publishes as before.
- **breaking: published entries are kept for 10 minutes by default, not 7
  days.** A published row has no part in delivery any more, and every one
  kept makes each vacuum of the table longer, during which the claim reads
  past dead index entries. `WithRetention` documents that cost. Set
  `WithRetention` to keep the old window.
- **breaking: `PendingResetter.ResetPending(ctx, ids, notBefore)`.** A
  non-zero `notBefore` makes the rows due no earlier than that time; zero
  leaves when they are due as it was. Other stores implementing it add the
  parameter.

### infra/outbox/postgres

- **fix: the shutdown reset returns claimed rows to pending.**
  `ResetPending` compared the `uuid` columns with `text` parameters, so
  Postgres refused every call; rows claimed at shutdown waited for stale
  recovery (5 minutes by default) instead of being claimable at once.
- **feat: the migration `20261206000006_outbox_autovacuum` vacuums and
  analyzes `outbox_entries` after 1,000 dead rows whatever the table's
  size** (`autovacuum_vacuum_scale_factor` and
  `autovacuum_analyze_scale_factor` 0, thresholds 1,000), without a cost
  delay, so FetchPending does not read past an ever longer tail of dead
  index entries. Expand-only; `MigrationsInSchema` applies it in the
  schema. Apply the migrations before deploying.

## v2.79.2 — 2026-12-06

### auth/oauth2

- **fix: no request goes through the bare `http.DefaultTransport` any
  more.** A client without a transport sent discovery, token exchange,
  refresh, userinfo and JWKS requests through `http.DefaultTransport`, the
  process-wide transport any package may change, whose bounds the kit does
  not set. `NewClient`, `NewFlow` and
  `NewConnector` now give the default client, and an injected client
  without a transport, the module's bounded shared transport (dial and TLS
  handshake timeouts, idle limits, proxy from the environment); an injected
  client keeps its own `Timeout`, `CheckRedirect` and `Jar`; its `Timeout`,
  if it sets one, or the request's context bounds the wait for the answer
  (an injected client without a `Timeout` has no other limit), and the caller's `*http.Client` is not changed.
  An injected client with a transport keeps it. An egress guard (an SSRF
  allowlist) is the caller's injected client. The logout key fetch stays
  bounded as before. `kit-doctor` reports no `default-http-client` finding
  for the module.

## v2.79.1 — 2026-12-06

### observability/auditlog

- **fix: an audit append after the end of a transaction no longer fails a
  committed change.** A refusal or failure logged inside `Pool.InTx`, and a
  success deferred by `ErrChainHeadUnknown` or `ErrCannotJoin`, are
  appended right after the transaction ends. When that append failed (its
  retry included), the outermost `InTx` returned the error, even though
  the change had committed: a request answered with an error for it, and a
  River job retried it. Such a failure is now logged and counted as a drop
  (`WithDroppedCounter`, `WithOnDrop`) and not returned, so `InTx` answers
  with the transaction's own outcome. A success appended before the commit
  still rolls the change back when it fails. Other `pgxbackend.AfterEnd`
  callers are unchanged.
- **fix: `WithOnDrop` gets a ctx that is not canceled with the append.**
  It keeps the append's values, so a handler can still do I/O when the
  drop came from a deadline, such as `Config.AfterEndTimeout` for an
  append after the end of a transaction.
- `Log`, `LogE` and the docs say that inside `Pool.InTx` only a success
  appended before the commit can fail the change; refusals, failures and
  deferred successes surface only as drops. A service that must fail on
  those logs them outside `InTx` or acts in `WithOnDrop`.

## v2.79.0 — 2026-12-06

Breaking for callers of `pgxbackend.AfterEnd` (the function gets the
outcome), for own `auditlog.AfterEnder` Stores (now `TxHooks`), and for
services that log a success inside `Pool.InTx` without `postgres.WithTx`:
it was appended on its own at once and is now appended in their
transaction before COMMIT, so a failed or timed-out append rolls their
change back, the entry disappears with a rolled-back change, and the chain
lock is held from the append to COMMIT (below).

### infra/sqldb/pgx

- **feature: `BeforeCommit(ctx, fn)` runs work as a transaction's last.**
  Queued functions run in order on the outermost transaction after the
  `InTx` callback returned nil and right before COMMIT, on the
  transaction's ctx, and may run statements and queue more. An error rolls
  the transaction back and is returned by `InTx`. A function queued in a
  nested `InTx` whose savepoint rolls back is dropped with it.
- **feature: `BeforeCommitLast(ctx, fn)` runs after all `BeforeCommit`
  work.** The last phase starts once no `BeforeCommit` function is left,
  including those queued while they ran; after that `BeforeCommit` refuses
  more. For work that must be the very last, such as an append that holds
  a lock until COMMIT, so no other queued work takes locks after it.
- **change: `AfterEnd(ctx, func(ctx) error)` → `AfterEnd(ctx, func(ctx,
  committed bool) error)`.** The function learns whether the transaction
  committed, so work that must follow only a commit needs no second hook.

### observability/auditlog, observability/auditlog/postgres

- **change: inside `Pool.InTx`, a success event appends when logged → right
  before COMMIT.** Appended mid-transaction, it took the chain lock and
  held it while the transaction went on taking row locks: two such
  transactions could deadlock or run into the audit's lock timeout, and
  every other append waited for the rest of the transaction. Now `LogE`
  queues it with `BeforeCommitLast`, and it is appended in the transaction
  as its last statement, after all other before-commit work. With
  `postgres.WithTx` it already joined the change and still does. Without
  it, the success was appended on its own at once; now a failed or
  timed-out append rolls the change back, the entry disappears with a
  rolled-back change, and the chain lock is held from the append to
  COMMIT. `postgres.WithTx` is no longer needed inside `InTx`; it stays for
  transactions begun elsewhere.
- **change: a success whose chain head is sealed by an unknown key, or in
  a transaction that is not READ COMMITTED, fails the change → is
  appended right after the commit.** The append inside the transaction
  neither waits nor fails: on `ErrChainHeadUnknown` or
  `ErrCannotJoin` (new; `postgres.ErrNotReadCommitted` wraps it) the entry
  is queued to run after the transaction ends, only if it committed,
  outside any transaction. In that case the entry is written right after
  the change, not with it; a failure is logged, counted as a drop and
  returned by `InTx`. A COMMIT that fails, also one whose outcome is
  unknown because the connection was lost, drops such an entry, though the
  change may have committed.
- **feature: `WithUnknownHeadRetry(d)` waits `d` and tries once more** when
  an append outside a transaction (on its own, or queued after one ended)
  meets `ErrChainHeadUnknown`, as after a rotation another replica records
  first. Never inside a transaction. The wait ends with the append's
  context: with `infra/sqldb/pgx`, set `Config.AfterEndTimeout` above `d`;
  an outermost `InTx` whose queued append waits returns up to
  `min(d, AfterEndTimeout)` later.
- **change: `auditlog.AfterEnder` → `auditlog.TxHooks`** with
  `BeforeCommit` and `AfterEnd(ctx, func(ctx, committed bool) error)`.
  Refusals and failures are queued after the end as before.

## v2.78.0 — 2026-12-06

Breaking for callers that nest `Pool.InTx` or call `Inbox.Process` inside
a transaction (both run in a savepoint), and for code that counts on a
refusal audited inside `InTx` being written before `LogE` returns (below).

### infra/sqldb/pgx

- **change: a nested `Pool.InTx` joins the outer transaction → runs in a
  savepoint of it.** A service called inside another's transaction runs
  on the caller's connection, never a second one. Its success releases
  the savepoint, and its writes commit or roll back with the outermost
  transaction. Its error rolls back to the savepoint, undoing only its
  own writes, and the caller decides whether to go on or fail; so does a
  panic. When it swallows a failed statement and returns nil, the
  release fails, and `InTx` rolls back to the savepoint and returns that
  error. The outer transaction stays usable in every case; the kit names
  and ends the savepoints itself. Inside it, `TxFromContext` returns the
  outermost transaction, whose statements run in the savepoint.
  Before, a nested failure kept its writes in the transaction, and an
  outer caller that went on after it committed them. Each nested call
  costs two statements (`SAVEPOINT`, `RELEASE`).
- **feature: `Config.RefuseNestedAcquire` fails an acquire made inside a
  transaction of the same pool.** Code that holds a transaction and takes
  a second connection of the same pool (a store that queries the raw
  `*pgxpool.Pool` inside `InTx`) waits for one more connection while it
  holds one; enough concurrent callers wedge the pool, and requests end
  in timeouts. With the option on, such an acquire fails at once with an
  error wrapping `ErrNestedAcquire` that names the calling function and
  line. Meant for test pools and development: it costs one context
  lookup per acquire, and is off by default because it turns a latent
  wedge into failed requests. Transactions put into the context with
  `WithTx` are recognised too.
- **feature: a ctx kept past its transaction fails with `ErrTxDone`.**
  `InTx` and every call on `Pool.Querier` refuse a context whose
  transaction's callback has returned, for example in a goroutine
  started inside it, instead of writing into a finished or finishing
  transaction. `errors.Is(err, pgx.ErrTxClosed)` holds for it too. A
  second nested `InTx` on a transaction that already runs one fails with
  `ErrTxConcurrentUse`: one transaction is not safe for concurrent use.
- **change: `Pool.Notify` takes its own connection → inside `InTx` runs
  in the context's transaction.** PostgreSQL delivers the notification
  when the transaction commits and drops it on a rollback.
- **feature: `AfterEnd(ctx, fn)` runs work right after the outermost
  transaction ends.** On commit and on rollback alike, once the
  connection is back in the pool, in the order queued. For work that must
  survive a rollback without a second connection while the transaction
  holds one. Its error is returned by the outermost `InTx`, joined with
  the transaction's own; a crash between the end and `fn` loses `fn`'s
  work. Each `fn` runs with its own deadline, `Config.AfterEndTimeout`
  (default `DefaultAfterEndTimeout`, 5 s). A function offered after the
  queue ran is refused (`false`), so its caller does the work itself.
- **feature: `RunInTx(ctx, begin, fn)` is `InTx` for code that begins the
  outermost transaction itself.** `Pool.InTx` is built on it.

### observability/auditlog, observability/auditlog/postgres

- **change: inside `Pool.InTx`, a denied or failed event appends on a
  second connection at once → right after the outermost transaction
  ends.** The Postgres store implements the new `auditlog.AfterEnder`
  through `pgxbackend.AfterEnd`: the entry is appended on commit and on
  rollback alike, so it still survives a rolled-back change, but auditing
  no longer holds one connection while waiting for another, and a refusal
  logged after a joined success entry no longer fails with
  `ErrChainHeld`. `LogE` returns nil for a queued event; a failed append
  is logged, counted as a drop and returned by that `InTx`; so is one
  that ran past the after-end deadline. A crash
  between the end of the transaction and the append loses the entry. The
  event keeps the time it was logged; the chain holds the order of the
  appends and verifies. Outside `InTx` nothing changes.

### infra/outbox/postgres, infra/inbox/postgres

- **change: `Inbox.Process` / `ProcessInTx` inside a caller's
  transaction join it → run in a savepoint of it.** A handler error now
  rolls back the claim with the handler's writes, so a caller that goes
  on keeps no receipt for work that did not happen. An owned transaction
  for a duplicate delivery now commits (it wrote nothing) instead of
  rolling back.

## v2.77.0 — 2026-12-06

Breaking for own `Outcomer` implementations: `MarkPublished` takes the ids
of a batch (below).

### infra/outbox, infra/outbox/postgres

- **fix: the relay drains a backlog without waiting for its next tick.**
  A poll that claimed a full batch, published from it and marked it
  polls again at once, through the wake channel, so shutdown and cleanup
  still take their turn between batches. Before, a relay without wakes
  delivered at most `batchSize / pollInterval` entries a second (100
  with the defaults), however many waited. A full batch of which nothing
  went out (the publisher is down), or whose mark failed, still waits
  for the tick. While a backlog drains, the pending gauge is refreshed
  once per poll interval, not after every batch.
- **change: `Outcomer.MarkPublished(ctx, id string, publishedAt) error` →
  `MarkPublished(ctx, ids []string, publishedAt) (lost map[string]error,
  err error)`; the relay marks a batch published with one statement.**
  `lost` holds the rows it could not mark (`ErrStaleState`,
  `ErrNotFound`) per id; `err` is an error of the whole call. The relay
  publishes a batch, then marks what went out; before, every entry cost
  a round trip to the database between two publishes. The postgres
  store does it in one `UPDATE … FROM unnest`, each row still fenced by
  its claim token, and tells not-found from stale in the same statement.
  The batch heartbeat stops right before the mark, so the two multi-row
  updates never hold the same rows' locks at once.
- **fix: shutdown marks what a batch already published.** The relay
  stops before the next entry and marks the entries that went out, so
  the shutdown reset no longer returns them to pending to be published a
  second time. The mark and the reset share one 5 s deadline.
- The package doc states the delivery and ordering guarantees: at least
  once, with at most one batch re-published after a crash; first
  attempts in claim order per relay; a retry goes out when due, after
  the entries that followed it; consumers that need order per key order
  by their own key.

## v2.76.0 — 2026-12-05

### realtime/centrifuge

- **feature: `WithConnectRate(perSecond, burst)` admits new connections
  at a bounded rate.** A token bucket per node, full at `burst`; a
  connection past it is refused with too many requests (111), a
  temporary error on which the client SDKs reconnect after their
  backoff, so a deploy or an outage reaches the database as a stream.
  The check runs after the token is verified and before the connect
  policy: a client without a valid token spends no admission. A rate of
  zero or less admits everyone. Refusals count as the connect outcome
  `refused`.
- **feature: `WithConnectRatePerUser(perSecond, burst)` gives each subject
  its share.** A bucket per subject (the token's `sub`), asked before
  `WithConnectRate`'s bucket for everyone: one account with a valid
  token, or one token used again and again, can no longer take the
  admissions every other client needs. A subject past its share is
  refused with the same 111 and spends nothing of the node's bucket. The
  buckets are `data/ratelimit/tokenbucket`'s, at most 100,000 subjects,
  swept; the module now requires `data/v2`.
- **feature: `Node.Drain(ctx, period)` ends a node's connections spread
  over a period.** Called before `Stop`, it refuses new connections and
  disconnects the open ones evenly over `period` with the shutdown
  disconnect (3001), on which clients reconnect to the other replicas;
  what is left when ctx ends is disconnected at once.

## v2.75.0 — 2026-12-05

### data/budget

- **feature: `Fallback{Shared, Local}` keeps a budget while its store
  fails.** It charges Shared (Redis) and, while Shared fails, Local
  (memory), as `data/ratelimit.Fallback` does for limiters: a Redis
  outage narrows the cap to one instance instead of refusing every
  charge. The switch and the return are logged once each. An invalid key
  or amount, and a caller that has gone, do not switch. `Charge` returns
  a `Charge` whose `Refund` credits the budget that took it, for the
  period of the charge, once and at most the amount charged (a second
  `Refund` answers `ErrRefunded`); `Fallback` does not implement `Refunder`, so
  `budget.Refund` reports it as unable to refund.

### auth/oauth2

- **feature: a refused code exchange says why.** `ErrCodeExchange` from
  `Connector.Finish` and `Flow.Finish` wraps an `*ExchangeError` with the
  token endpoint's HTTP status and its RFC 6749 §5.2 `error` value
  (`invalid_grant`, `invalid_client`, …), Status 0 when no answer came,
  or a 2xx status for an answer without a usable token. It never carries
  the code, the verifier, the client secret, a token, `error_description`
  or `error_uri`; an `error` value that is not a short token of letters,
  digits, `_`, `-` and `.` is left out.

### infra/redis, app/redis

- **feature: the server's memory as gauges.** `redis_memory_used_bytes`
  and `redis_memory_max_bytes` (INFO memory `used_memory` and
  `maxmemory`, 0 when the server has none), labelled `redis_instance`,
  so an alert fires before a full server answers writes with OOM errors
  or evicts keys. `CollectMemoryMetrics` samples once,
  `StartMemoryMetricsCollector` on an interval (at once, then per tick;
  a failed sample keeps the last values); `app/redis.Module` runs it
  every 15 seconds. A cluster or ring client is not sampled. A user whose
  ACL refuses `INFO` (NOPERM) is not asked again, but the collector runs
  until its context ends, so it never stops the service; only the roles
  allowed `INFO` (`+info|memory` is enough) report the server.

## v2.74.0 — 2026-12-05

### realtime/centrifuge

- **feature: `NewCoalescer(publish, interval)` sends the latest message per
  channel at most once per interval.** The first message for a quiet
  channel goes out at once; what follows within the interval waits, and
  only the newest goes out when it ends. Publishes of one channel never
  overlap or overtake: the interval starts when a publish returns.
  `Close` sends what waits and is final, after it every message goes out
  at once; `Waiting` counts the channels with a message waiting, for a
  gauge; `WithCoalescerErrorHandler` hears of a failed delayed publish.

### httpx/middleware/ratelimit, app/ratelimit

- **feature: the IP limiter answers in the service's error format.**
  `WithErrorWriter(write)` (also `app/ratelimit` for `IP`) writes the
  middleware's own 400, 429 and 503, such as RFC 9457 problem details,
  in place of the kit's JSON error, so a service answers every refusal
  alike. Retry-After is set before `write` runs. `Keyed` takes none.

### core/clock

- **feature: `clock.Fast` reads the wall clock through the CPU's counter**
  (rho-mclock's `Wall`, the system clock re-read every second), for a
  time taken per line or per request where the system clock is slow to
  read. It stays within a few microseconds of `time.Now`, at microsecond
  resolution, and never goes back across goroutines; its times carry no
  monotonic reading.

## v2.73.0 — 2026-12-05

### realtime/centrifuge

- **feature: the server chooses what a connection receives.** A connect
  policy names channels in `ConnectionPolicyReply.Subscriptions`, and the
  connection is subscribed to them as it connects, with the recovery the
  channel's policy gives; channels the client asks for at connect are not
  read. `Node.Subscribe` and `Node.Unsubscribe` add and remove a channel on
  every connection of a user ID, whatever scope a connection was given and
  without an authorizer; `Node.UnsubscribeAll` ends a channel for everyone.
  `Connection.Subscribe`, `Unsubscribe` and `Channels` act on one
  connection, for a refresh policy that converges its channels; a channel
  the connection already holds is left as it is.
- **feature: `Node.PublishMany` publishes one message to many channels**
  with bounded concurrency (64 by default), and returns the channels that
  failed with each distinct error once. `WithChannelHistory` keeps broker
  history per channel on every server-side publish; it and
  `WithSubscriptionRecovery` must be safe for concurrent use.
- **feature: `WithClientSubscriptionLimit` caps the subscriptions a client
  makes itself**, apart from those the server makes. A subscribe counts from
  its admission until it ends or fails, so subscribing at once cannot pass
  the cap, and a connection that has gone leaves no count behind.

## v2.72.0 — 2026-12-05

### httpx/middleware/ratelimit, app/ratelimit, httpx/middleware/clientip

- **change: the IP limiter counts an IPv6 client by its /64.** One host
  usually holds a whole /64, so counting each address on its own gave it
  2^64 allowances. `WithIPv6Prefix(bits)` (also `app/ratelimit`) sets
  another length, 128 for the old count; an IPv4 address and an
  IPv4-mapped IPv6 address stay one client. `Limiter.Allow` refuses a key
  that is not an address with `ErrInvalidKey`. `clientip.Key(ip)` and
  `clientip.Prefix(ip, bits)` give the same key for keyed limiters and
  counters; `Limiter.ClientIP` still returns the whole address.

### auth/saml, auth/oauth2, httpx, core/redirect

- **fix: a SAML sign-in returns only to a path of the origin.** `Flow.Start`
  kept `StartRequest.RedirectTo` as given and `Finish` handed it back, so a
  caller redirecting to it after sign-in could be sent to another site. It
  now keeps it only when it is origin-relative, as `auth/oauth2` does.
  The check is the new `core/redirect.Relative`, which `auth/oauth2` and
  `httpx.SafeRedirect` share.

## v2.71.0 — 2026-12-04

### httpx/middleware/ratelimit, app/ratelimit

- **feat: exempt requests from the IP limiter.** `WithExempt(func(*http.Request) bool)`
  passes the requests it names through the IP middleware uncounted
  (outcome `exempt`), so a route can be limited after authentication
  instead, through the published limiter's `Allow` and `ClientIP`, while
  the rest of the mux stays limited before it. `app/ratelimit.WithExempt`
  passes it to `IP`; `Keyed` refuses it.

## v2.70.0 — 2026-12-04

### runtime/lifecycle, app, app/http

- **feat: a component's own stop budget.** `Runner.Add` takes
  `ComponentOption`s; `StopBudget(d)` gives that component `d` to stop
  in place of its share of the stop timeout (at most five seconds) and
  extends the shutdown's ceiling by `d`, so the other components keep
  their shares. `app/http.WithDrainTimeout(d)` gives the public server such
  a budget (through the new optional `app.DrainProvider`), for requests
  that take longer to finish than the share, such as large uploads. The
  container's stop timeout must cover the stop timeout plus `d`.

## v2.69.0 — 2026-12-03

### auth/oauth2

- **change: the userinfo request is chosen per provider, `WithFlowUserInfo()` →
  `Config.UserInfo`.** A Flow serving several providers asked every
  provider's userinfo endpoint, sending each the access token, though
  only some keep profile claims out of their ID tokens. Set
  `Config{..., UserInfo: true}` for those providers in the resolver's
  Config instead of the flow option. `oauth2test.Issuer.UserInfoAsks`
  counts the requests.

## v2.68.0 — 2026-12-03

### auth/oauth2

- **feat: `WithFlowUserInfo` returns the userinfo claims of a sign-in.**
  Some providers keep profile claims such as `picture` out of their ID
  tokens. With the option, `Flow.Finish` also asks the provider's userinfo
  endpoint with the sign-in's access token and returns its claims as
  `Result.UserInfo`, only when their `sub` is the ID token's (OpenID
  Connect Core 1.0 section 5.3.2). A provider without the endpoint, a
  failed request or another `sub` leaves `UserInfo` nil, and the sign-in
  succeeds on the ID token. `Claims` stay the authority for identity.
  `oauth2test.Issuer.SetUserInfo` serves such an endpoint in tests.

## v2.67.0 — 2026-12-01

### observability/auditlog/postgres

- **feat: `WithAppendHook` runs in each append's transaction.** The hook
  gets the transaction and the appended event after the insert and before
  the commit, in the Store's own transaction and in one joined with
  `WithTx`, rotation markers included. What it writes there, such as an
  outbox row that tells the readers of the log, commits or rolls back with
  the entry; before, it needed a second transaction, and a crash between
  the two lost it. Its error fails the append.

### auth/oauth2

- **feat: `Provider.AuthParams` adds parameters to the authorization
  request.** Some servers issue a refresh token only when the request asks
  for offline access (`access_type=offline`), or a new one on a second
  consent only with `prompt=consent`. `Connector.Start` adds
  `AuthParams` to the authorization URL, for a fixed provider and one found
  by discovery alike. A Provider whose `AuthParams` name a parameter of the
  flow itself (`response_type`, `client_id`, `redirect_uri`, `scope`,
  `state`, `code_challenge`, `code_challenge_method`, `resource`) is
  refused by `Start` and `Finish`.

## v2.66.0 — 2026-11-30

### infra/storage/localbackend

- **feat: `Backend.RemoveStaleTemporaries` removes a crashed write's temp
  files.** Put and Copy stage a `.tmp-*` file beside the key and rename it
  at the end; a process that dies in between left that file for good, since
  Delete does not reach it and List skips it.
  `RemoveStaleTemporaries(ctx, olderThan)` walks the root through the same
  `os.Root` as the other methods and removes the regular `.tmp-*` files whose
  modification time is older than `olderThan` (which must be positive). It
  follows no symlink, removes no directory or object, ignores a file that
  vanished meanwhile, joins the errors of single removals without stopping,
  stops on a cancelled ctx and returns the count.

## v2.65.0 — 2026-11-30

No breaking changes outside the integration test helpers
(`storagetest.StartMinIO` is now `StartSeaweedFS`).

### core/config

- **feat: `Parser.PositiveInt` and `Parser.Fail`.** `PositiveInt(name,
  fallback)` collects an error for a value that is not a whole number above
  zero and returns the fallback for it; `Fail(err)` adds an error of the
  caller's own check (a bound, a range across two settings) to the list
  `Err` reports.

### auth/saml

- **fix: `Metadata` needs only the service provider's side.** It checks
  `SPEntityID`, `ACSURL`, `SPKey` and `SPCertificate` and no longer the
  identity provider's entity ID, SSO URL and certificates, which the
  metadata does not name, so a service provider publishes it before its
  identity provider is set up. `Flow.Start` and `Flow.Finish` check the
  whole `Config` as before.

### data/queue/riverqueue

- **feat: `periodic.Registry.QueueClient`, a worker client that never
  leads.** It works only the queues added with `Queue`, without leader
  election (so without the periodic tasks and River's maintenance), without
  the default queue and with `FetchOnlyKnownKinds`, for a second role on
  the same schema; a registry without a queue returns `ErrNoQueue`.

### infra/storage, infra/storage/s3backend, infra/storage/encryption

- **feat: ranged reads.** `storage.RangeReader` (`GetRange(ctx, key,
  storage.Range{Offset, Length, IfMatch})`, found with `AsRangeReader`) reads
  part of an object; `localbackend` (an ETag from device, inode, size and
  modification time), `membackend` and `s3backend` (an HTTP Range with
  If-Match, the size from Content-Range, an endpoint that ignores the range
  fails) implement it. An offset past the end fails with
  `ErrInvalidRange`, an `IfMatch` of another version with `ErrObjectChanged`.
  `WithHooks` implements it itself: the key is validated and `AfterGet` fires.
  `storage.OpenReaderAt` gives an `io.ReaderAt` in 1 MiB blocks for formats
  with random access, such as a zip kept as one object, and pins the version
  it opened, so a replaced object fails rather than mixing versions.
  `encryption`'s `GetRange` reads the header and only the 64 KiB segments a
  range falls in and authenticates each; a changed, moved, reordered or
  cut-off segment fails with `ErrInvalidCiphertext`, its ETag names the
  version by the header, and `OpenReaderAt` authenticates the size by reading
  the last block at open.

### infra/storage/storagetest

- **test: the S3 conformance tests run on SeaweedFS.** MinIO no longer
  publishes its server images, so `StartMinIO` is replaced by
  `StartSeaweedFS` (an image pinned by digest), and the build tag `minio`
  by `s3`.

## v2.64.0 — 2026-11-29

Every workspace module is released at v2.64.0 (`release/v2.64.0`). No breaking changes.

### httpx/middleware/ratelimit, app/ratelimit, app/redis

- **feat: limits shared by every instance.** `WithShared(limiter)` and
  `WithKeyedShared(limiter)` make `Limiter` and `KeyedLimiter` count in a
  shared limiter (`data/ratelimit/redis`), so a limit holds for a service
  and not per replica; while it fails, each instance counts in its own
  memory (`ratelimit.Fallback`). `KeyedLimiter.AllowN` returns
  `ErrSharedCount` on such a limiter. `app/ratelimit.WithRedis()` does it
  for `IP` and `Keyed` (which now takes options) on the Redis of
  `app/redis`, registered first; `app/redis.ConnectionProvider` gives
  other modules' Init the connection.

### data/lock/redislock

- **feat: `Slots`, keyed slots across instances.** `NewSlots(client,
  perKey)` bounds the holders of a key at once on one Redis; a held slot
  renews its lease (`WithSlotsLease`, 30s) until release, a dead holder
  frees its slot when the lease ends, and times come from Redis.

## v2.63.0 — 2026-11-29

Every workspace module is released at v2.63.0 (`release/v2.63.0`). No breaking changes.

### auth/saml (new module)

- **feat: SAML 2.0 service provider** for applications that keep their own
  sessions, beside `auth/oauth2.Flow`, on gosaml2 0.12.0 and goxmldsig
  1.6.1. `Flow.Start` signs an AuthnRequest (RSA-SHA256, HTTP-Redirect),
  stores it under a RelayState and binds it to the browser with a cookie;
  `Flow.Finish` checks the binding before it takes the request once, and
  accepts exactly one signed assertion after refusing XSW 1 to 8, stray
  or nested signatures, other transforms, comments, prefixed IDs, SHA-1,
  HMAC and encrypted content. It checks Destination, Recipient, Audience,
  InResponseTo, bearer, validity with skew, IssueInstant age, NameID
  format and replay; keys under RSA 2048 or P-256 are refused, and the
  provider's certificates are tried one at a time for rotations.
  `Metadata`, `ParseIdPMetadata`; `auth/saml/cache` stores on
  `data/cache`; `auth/saml/samltest` is a local identity provider.

### data/cache

- **feat: `Taker`, a read-once `Take`.** `MemoryCache.Take` returns and
  removes a key under its lock; `rediscache.Cache.Take` uses GETDEL (Redis
  6.2 or later; a server error is returned, not a miss). Of callers taking
  one key at once, exactly one gets its value.

## v2.62.1 — 2026-11-29

Every workspace module is released at v2.62.1 (`release/v2.62.1`). No breaking changes.

### auth/oauth2

- **fix: 408 and 429 from the token endpoint are transient, not a
  refusal.** Every answer below 500 counted as a refused refresh, so a
  timeout or rate limit ended a `Client` session (even within
  `WithRefreshOutageGrace`) and made `Connector.Fresh` return
  `ErrGrantRefused`. A refusal is now a status that
  `resilience/retry.RetryableStatus` does not name (400, 401 and the other
  4xx); 408, 429, 5xx and transport failures keep the session within the
  grace period and make `Fresh` return `ErrTokenRefresh`.

## v2.62.0 — 2026-11-28

Every workspace module is released at v2.62.0 (`release/v2.62.0`). No breaking changes.

### auth/oauth2

- **feat: `Connector`, the application as the OAuth client of a third
  party** (an MCP server, a meeting tool), without OpenID Connect.
  `Start(ctx, ConnectStart{Provider, Binding, Data})` stores state and PKCE
  verifier in the `StateStore` with a caller key and returns the
  authorization URL (S256 challenge, scopes, RFC 8707 `resource`).
  `Finish(ctx, binding, AnswerFrom(query), resolver)` takes the state once,
  refuses another binding (`ErrStateMismatch`), an expired state, an error
  answer and an answer of another issuer (RFC 9207, `ErrIssuerMismatch`),
  and exchanges the code with verifier and resource. `Fresh(ctx, provider,
  current, store)` refreshes a token that is stale ahead of its expiry
  (`WithConnectorRefreshAhead`) or that the store's `RenewalDue` names,
  inside the caller's `TokenStore.UpdateToken` lock and only while it is
  still due, keeps the old refresh token when the answer has none, and
  falls back to tokens another process stored meanwhile; errors
  `ErrGrantRefused` (sign in again) and `ErrTokenRefresh` (transient; 408
  and 429 since v2.62.1).
- `oauth2test.Issuer` issues refresh tokens and redeems them once
  (rotating; `OmitRefreshToken(true)` keeps them), and reports
  `Refreshes()` and the `Resource()` of the last token request.

### runtime/concurrency

- **feat: `KeyedSlots.TryAcquire(key) (release, ok)`** takes a slot of the
  key and one of all without waiting; `ok=false` holds nothing.

### runtime/batchworker

- **feat: `Worker.Wake()`** runs the next batch at once; calls coalesce, the
  interval stays the fallback.
- **feat: `DrainLeased(ctx, Lease{Duration, Batch}, claim, attempt,
  finish)`** works through due items one at a time, each claimed alone with
  a lease; the attempt's context ends with the lease, and a finish that
  returns `ErrLeaseLost` (another worker took the item) is no error.

### resilience/retry

- **feat: `Policy.AfterHTTP(attempt, status, err) (delay, retry)`** for
  retries scheduled by a stored next-attempt time: 2xx done, 408/429/5xx
  back off (Retry-After through `DelayOverride`, capped at `MaxDelay`),
  other answers final, no answer per `RetryIf`, past `MaxRetries` stop.
  `RetryableStatus(status)` is the status rule; `httpx/webhook` uses it.

## v2.61.0 — 2026-11-28

Every workspace module is released at v2.61.0 (`release/v2.61.0`). No breaking changes.

### observability/tracing

- **feat: export traces over mutual TLS.** `Config.TLS` secures the OTLP
  connection with the caller's `*tls.Config` instead of the system roots,
  so a collector that requires a client certificate can be reached. Go
  asks `GetClientCertificate` on every handshake: with
  `netutil.ReloadingClientTLS(src)` the exporter presents a renewed
  certificate from its next connection and verifies the collector against
  the source's current CAs. `Init` clones the config with a TLS 1.3 floor
  and refuses `InsecureSkipVerify` unless a peer verifier replaces the
  verification; `Insecure` and `TLS` together fail `Validate`.

### httpx/middleware/metrics

- **fix: the innermost route pattern labels a request.** `CaptureRoute`
  wrote its request's `Pattern` into the route slot after the handler
  returned, so around a mux that routes to another mux the outer pattern
  (often `/`) replaced the inner one and every request through the nested
  mux had one label and span name. The first non-empty pattern recorded
  now stays: wrap each mux in `CaptureRoute` and a request is labelled
  with the inner mux's pattern, method stripped as before; a path the inner
  mux does not match keeps the outer pattern.

### observability/slo

- **feat: leave routes out of a latency objective.** `SLO.LatencyExclude`
  drops every histogram label combination that matches one of its filters
  from the latency percentile, after `LatencyLabelFilter`, so routes whose
  duration is the client's (uploads, downloads) do not burn the budget of
  the rest.

### crypto/envelope

- **feat: `kektest.Conform`**, the contract every KEK passes, as subtests:
  a wrap unwraps to its DEK under the returned key ID and does not hold
  the DEK in the clear, two wraps differ, nothing aliases, unknown key IDs
  and changed, truncated or empty wraps are refused, concurrent wraps each
  unwrap to their own DEK. `kekstatic` conforms.

## v2.60.0 — 2026-11-27

Every workspace module is released at v2.60.0 (`release/v2.60.0`). No breaking changes.

### observability/auditlog/postgres

- **fix: applying a cut needs no UPDATE on the events.** `Store.ApplyCut`
  read the oldest entries with `SELECT … FOR UPDATE`, and PostgreSQL takes
  that row lock only for a role with UPDATE, so a pruning role had to hold
  UPDATE on the table it should only read and delete. The chain lock that
  every append and cut takes already serialises them, so the read takes no
  row lock now. A pruning role needs SELECT and DELETE on
  `audit_log_events` and SELECT, INSERT and UPDATE on `audit_log_retention`.

## v2.59.0 — 2026-11-27

Every workspace module is released at v2.59.0 (`release/v2.59.0`). No breaking changes.

### auth/oauth2

- **fix(security): the logout key fetch keeps the client's redirect policy.**
  `Flow.VerifyLogoutToken` fetched the provider's keys with a new
  `http.Client` that only took the transport of `WithFlowHTTPClient`, so a
  `CheckRedirect` that refuses redirects (an egress guard) did not apply to
  the JWKS. It now uses a copy of that client with the bounded transport.
- **feat: a too-soon key fetch has its own error.** A logout token that
  would need the keys again within `WithFlowKeyRefetchInterval` fails with
  `*LogoutKeysBusyError` (`errors.Is` `ErrLogoutKeysBusy`) carrying
  `RetryAfter`, instead of `ErrLogoutTokenInvalid`. Answer it 503 with
  `Retry-After`: a provider that rotated its key retries and is heard.

## v2.58.0 — 2026-11-27

Every workspace module is released at v2.58.0 (`release/v2.58.0`). No breaking changes.

### infra/storage/encryption

- **feat: a store without the key deletes and lists.** `WithoutKey(backend)`
  wraps an encrypted store without a key: `Delete`, `Exists`, `List` (with
  plaintext sizes), the exact-version metadata calls and `DeleteVersion`
  work as through `New`; `Put`, `Get`, `Copy` and `GetVersion` fail with
  `ErrNoKey` before the backend is called. A process that only purges no
  longer holds a key that reads every object.

## v2.57.0 — 2026-11-27

Every workspace module is released at v2.57.0 (`release/v2.57.0`). Breaking for
own `ReplayCache` implementations: the interface gains `Forget`.

### auth/oauth2

- **feat: `Flow.VerifyLogoutToken` admits after verification.** Optional
  admission functions run on a verified token after its `jti` is recorded,
  so neither a forged nor a replayed token reaches them; an error is
  returned as it is and the `jti` forgotten (`ReplayCache.Forget`, new), so
  the provider may deliver the token again. A budget per provider that only
  verified first deliveries spend cannot be used up by others.
- **fix(security): forged logout tokens no longer fetch the provider's
  keys each.** go-oidc fetches the keys again whenever a signature does not
  verify; logout tokens are now checked against a key set per issuer that
  fetches at most once per `WithFlowKeyRefetchInterval` (default one
  minute).
- `oauth2test.Issuer.KeyFetches` counts key set fetches.

## v2.56.0 — 2026-11-27

Every workspace module is released at v2.56.0 (`release/v2.56.0`). No breaking changes.

### httpx/mcp

- **feat: rate limits per operation inside a tool call.** `WithCallLimits`
  makes every operation a handler runs count against the caller's limits:
  the handler calls `Charge(ctx)` before each, which asks every limit with
  the MCP request and returns a `*CallLimitedError` (matching
  `ErrCallLimited`, a rate-limit apperror, with `RetryAfter`) when one
  refuses. `LimitByIP` adapts the per-IP limiter (its client address,
  trusted proxies included) and `LimitByKey` a keyed limiter under a key
  taken from the request.

## v2.55.0 — 2026-11-27

Every workspace module is released at v2.55.0 (`release/v2.55.0`). No breaking changes.

### app

- **feat: `Builder.Worker`** wires a role without a public server
  (`WithoutPublicServer`) on the infrastructure the modules populated: it
  runs where the `RouterFunc` would, with the same `Background`
  registration. `Validate` refuses it on a service with a public server.

### data/queue/riverqueue/periodic

- **feat: `InsertOnly` enqueues kinds only a worker role registers**
  (River's `SkipUnknownJobCheck`); the enqueuing role needs no stand-in
  worker.

### infra/outbox/postgres

- **feat: `WithNotify(channel)`** makes `Insert` send a notification in
  the entry's transaction, delivered at commit.
- **feat: `Listen(ctx, pool, channel, wake)`** holds a LISTEN connection of
  its own and wakes a relay (`relay.Wake`) per notification and after every
  (re)connect; it connects again after `WithListenRetry` (1 s) when the
  connection fails, and returns nil when ctx ends.

## v2.54.0 — 2026-11-27

Every workspace module is released at v2.54.0 (`release/v2.54.0`). No breaking changes.

### auth/oauth2

- **feat: `Flow.VerifyLogoutToken`, back-channel logout without kit
  sessions.** It checks a `logout_token` the provider of a `Config` given
  per call posted (OpenID Connect Back-Channel Logout 1.0: signature, `iss`,
  `aud`, `exp`, `iat` at most five minutes old and a minute ahead, the
  logout event, `sid` and/or `sub`, no `nonce`), records its `jti` and
  returns `LogoutToken{Issuer, Subject, SID}`; errors
  `ErrLogoutTokenInvalid` and `ErrLogoutTokenReplayed`. The replay cache is
  the state store when it implements `ReplayCache` (`auth/oauth2/redis`
  does), otherwise in-process; `WithFlowReplayCache` sets one. `Client` and
  `Flow` share the checks.
- `Result.SID` is the sign-in's provider session, so the application can
  record it for the logout.
- `oauth2test.Issuer.LogoutToken` signs back-channel logout tokens for tests.

## v2.53.0 — 2026-11-27

Every workspace module is released at v2.53.0 (`release/v2.53.0`). No breaking changes.

### app

- **fix: a `Background` task that returns nil leaves the service running.**
  The lifecycle runner shut the service down when any component returned,
  so a one-shot start-up task stopped it with exit 0. A task that finishes
  with nil now waits for the shutdown; an error still stops the service.

### httpx/mcp

- **feat: `ToolError`,** a handler error whose `Text` the caller reads
  (`isError: true`); its cause is only logged and audited.
- **feat: content results.** A handler whose `Out` is `Contents` answers
  with `Text`, `Image`, embedded `Resource` and `ResourceLink` items instead
  of JSON, and its tool has no output schema. A panic while the content is
  built fails the call as `internal error`; nil items are skipped.
- **feat: `WithAnnotations`** sends a tool's title and every hint
  (read-only, destructive, idempotent, open world) explicitly.
- **feat: `WithToolFilter`** lists each caller only the tools it keeps
  (the listing only; calls still dispatch).
- **feat: `WithMaxRequestBytes`** replaces the SDK's 4 MiB request bound.

### infra/storage/storagetest

- **feat: the suites remove what they write.** `BackendSuite` and
  `ListerSuite` delete every key they put when the test ends.
- **feat: `NewS3Bucket`** creates a bucket of the test's own on a given
  endpoint and removes it, objects first, in `t.Cleanup`.

### observability/auditlog/postgres

- **feat: tables in a chosen schema.** `WithSchema` names
  `audit_log_events` and `audit_log_retention` as `"schema".table` in every
  statement; `MigrationsInSchema` puts the schema first on each migration's
  `search_path` (for the session, reset at its end, in a `NO TRANSACTION`
  migration) and fails when the schema does not exist.

### runtime/concurrency

- **feat: `KeyedSlots`,** a bound in all and per key (uploads and downloads
  per caller): waits until the context ends, releases once, forgets idle
  keys.

### security/netutil

- **feat: `NewEgressClient`,** an http.Client for URLs callers name. The
  dialer judges every address in `Control` after DNS: public addresses over
  https; for a host and port `WithEgressHosts` lists, http and the internal
  ranges (loopback, RFC 1918, unique-local, CGNAT), never link-local or
  metadata. No proxy. Redirects are bounded, keep https, never lead from a
  host not listed into a listed one and drop the `WithEgressStripOnRedirect`
  headers on another host. Requests go through a listed and a public
  connection pool by their verdict, so a host taken off the list never
  reuses a connection opened while it was listed. The allowlist is asked
  about the lowercased host; a host that is not ASCII is refused.
  `WithEgressMaxResponse` fails a read past its bound. `EgressDialer` is the
  dialer alone.

## v2.52.1 — 2026-11-27

Every workspace module is released at v2.52.1 (`release/v2.52.1`). A
security fix: update from v2.52.0.

### auth/oauth2

- **fix(security): `Flow` refuses an answer of another provider.** In
  v2.52.0 `Flow.Finish` exchanged the code with the provider its state named
  without checking which provider answered, so with several providers an
  attacker controlling one could mix up the flows (RFC 9207). The state now
  keeps the issuer, and before the exchange `Finish` requires the resolved
  `Config` to name it, the callback to come to the path of its
  `RedirectURL` (give each provider its own), and the `iss` parameter to
  equal the issuer when discovery announces
  `authorization_response_iss_parameter_supported` or one is sent;
  otherwise `ErrIssuerMismatch`. `StateEntry` gains `Issuer`.
- `oauth2test.Issuer.SendIssuer` announces and sends `iss`. The test provider serves
  https (an httptest TLS server; `Client` trusts it), so its issuer is a
  valid OpenID Connect issuer.

## v2.52.0 — 2026-11-27

Every workspace module is released at v2.52.0 (`release/v2.52.0`). No breaking changes.

### auth/oauth2

- **feat: `Flow`, a sign-in without kit sessions.** `NewFlow(stateStore)`,
  `Flow.Start` and `Flow.Finish` run the authorization-code flow with
  state, nonce, PKCE (S256), the per-state browser binding cookie and
  single-use state, and return the verified issuer, subject and claims
  (`Result`). The application mints its own session and cookie. The
  provider `Config` is passed per sign-in and found again at the callback
  through a `Resolver` by the `Key` the start stored, so providers can be
  added and changed while the process runs; discovery is cached per issuer
  (`WithFlowDiscoveryTTL`, `Flow.Forget`). `StateEntry` gains `Key` and
  `Data`.
- **feat: `oauth2test.NewIssuer`,** a local OpenID Connect provider for
  tests of relying parties: discovery, JWKS, an authorization endpoint that
  signs the configured claims in at once (or denies), a token endpoint that
  checks client, registered redirect URI and PKCE verifier.
- The browser binding of `Client` and `Flow` is one implementation.

### auth/oauth2/redis

- **feat: `Store.TakeState`** reads and deletes a state with GETDEL; the
  `States()` view implements `Take`, so `Client` and `Flow` consume a state
  atomically instead of Get then Delete.

## v2.51.1 — 2026-11-27

Every workspace module is released at v2.51.1 (`release/v2.51.1`). No breaking changes.

### realtime/centrifuge

- **fix: an expired connection token gets "token expired", not "invalid
  token".** A connect with a validly signed token whose `exp` has passed now
  gets `ErrorTokenExpired` (code 109), on which centrifuge SDKs fetch a new
  token through `getToken` and retry. Before, it got the terminal
  `DisconnectInvalidToken`, so a client that reconnected with its stored token
  after sleep, a network break or a server restart stopped for good. A refresh
  with an expired token gets the same code marked temporary, so the SDK
  retries the refresh on the open connection instead of disconnecting. A bad
  signature or any other verification failure stays `DisconnectInvalidToken`.
  A token past its `exp` but within the verifier's clock skew counts as
  expired too; it used to start a connection that centrifuge refused with
  the non-retryable `ErrorExpired`, or, with a connect policy, a reconnect
  loop on `DisconnectExpired`.
  The expired connect is logged at debug, not as a warning.
- **docs:** `WithJWTAuth` and `WithVerifiedRefreshPolicy` say that without a
  refresh policy the node closes each connection when its token expires.

### security/jwtutil

- **feat: `ErrTokenExpired`.** Verification returns it (wrapping jwx's
  error) when the signature verified and `exp` has passed.

## v2.51.0 — 2026-11-27

### infra/storage/encryption: streaming format (breaking)

- **feat!: objects are encrypted in segments and stream.** Put encrypts
  while the backend reads and Get decrypts while the caller reads, so each
  holds about two 64 KiB segments of memory, whatever the object's size;
  the 256 MiB limit is gone. The format is Tink's AES-GCM-HKDF streaming
  AEAD (STREAM): a 40-byte header with a random salt, a key per object
  derived with HKDF-SHA256 from the main key with the storage key as info,
  and AES-256-GCM segments whose nonces carry the segment number and a
  last-segment flag. A truncated, reordered, changed or moved object fails
  with the new `ErrInvalidCiphertext`. Get authenticates the first segment
  before it returns; later damage is a Read error, and io.EOF only follows
  the authenticated last segment. Put with `ObjectMeta.Size` set gives the
  backend the exact ciphertext size and fails on content of another length.
- **breaking: objects written by v2.50.0 or earlier do not decrypt.** The
  single-message format is not read any more; re-encrypt such objects with
  the old release's Get and this release's Put.
- **breaking: the memory caps and their metrics are removed.**
  `MaxEncryptableSize`, `DefaultMaxOpenPlaintextReaders`, the `Option`
  type, `WithMaxConcurrentEncryptions`, `WithoutMaxConcurrentEncryptions`,
  `WithMaxConcurrentDecryptions`, `WithoutMaxConcurrentDecryptions`,
  `WithMaxOpenPlaintextReaders`, `WithoutMaxOpenPlaintextReaders`,
  `WithMetricsRegisterer`, `Metrics`, `NewMetrics`, `MetricsOption`,
  `WithRegisterer` and the `storage_encryption_open_reader_*` metrics are
  gone: memory no longer grows with object size. `New(backend, keys)`
  takes no options.
- **breaking: Get's reader does not seek.** It was a `bytes.Reader` over the
  whole plaintext; `storagehttp.ServeFile` now streams encrypted objects
  without Range support.

### infra/storage/storagehttp

- **fix: a streamed download that fails midway is aborted.** ServeFile
  streamed a non-seekable object chunked and returned the copy error, so a
  backend failure or a tampered encrypted object reached the client as a
  complete 200. After the first byte, a failure now panics with
  `http.ErrAbortHandler`, which aborts the connection (HTTP/2: resets the
  stream). The response carries `Content-Length` from the backend's size.

### httpx/middleware/stack, app/http

- **feat: `WithStreamingRoutes(routes ...StreamingRoute)`** gives upload
  and download routes their own deadlines instead of the buffering
  timeout. A `StreamingRoute` names an `http.ServeMux` pattern, a
  `Timeout` for the whole request (handler context and connection
  deadlines), an `Idle` bound per body read and per 32 KiB response write,
  and a `MinRate` in bytes per second measured on the bytes moved; a
  too-slow transfer fails with `ErrTransferTooSlow`. The deadlines are set
  through `http.ResponseController`, so the server's ReadTimeout and
  WriteTimeout stay short for every other route, which keeps the buffering
  timeout. When the handler returns, both deadlines move to `Idle` from
  then, bounding net/http's tail flush and body drain; keep the server's
  WriteTimeout above zero, or the next request on the connection inherits
  that write deadline. A handler that hijacks the connection must set its
  own. Through `app.Builder`: `apphttp.WithStackOptions`.

### infra/outbox/postgres, infra/inbox/postgres

- **feat: tables in a chosen schema.** `MigrationsInSchema(schema)` returns
  the migrations with the schema first on each migration's search_path
  (for its transaction only, so goose keeps finding its version table),
  failing when the schema does not exist instead of creating the tables in
  `public`; give `migrate.Config` a schema-qualified `TableName`.
  `WithSchema(schema)` (Store) and `WithInboxSchema(schema)` (Inbox,
  `inboxpostgres.WithSchema`) name the tables schema-qualified in every
  statement, so sessions need no search_path. `inboxpostgres.New` takes
  options.

### realtime/centrifuge

- **feat: `WithAllowedOrigins(origins ...string)`** makes the WebSocket
  handler accept exactly the listed origins (`scheme://host[:port]`,
  case-insensitive, default ports normalised) instead of comparing the
  Origin with the request's Host, which fails behind a reverse proxy. An
  upgrade without Origin is refused; an invalid or empty list panics.

### infra/storage/s3backend

- **fix: `STORAGE_S3_SSE=none` switches server-side encryption off.** An
  empty variable counts as unset and gave `AES256`, so the opt-out could
  not be set from the environment. `SSENone` names the value.
- **fix: Put takes a body that cannot seek.** Over plain HTTP the SDK must
  hash the payload in advance and failed on any stream (an HTTP upload, a
  validated or encrypted body). With `ObjectMeta.Size` set such a body now
  goes with an unsigned payload, as over HTTPS (over an insecure endpoint
  it is then unsigned and unchecked: emulators only); without a size it is
  spooled to a file first, since S3 needs a Content-Length.
  `WithSpoolDir(dir)` places the spool, `WithMaxSpoolBytes(n)` caps it
  (default `DefaultMaxSpoolBytes`, 5 GiB; a longer body fails with
  `storage.ErrValidation`).

## v2.50.0 — 2026-11-27

### every module: Go 1.27 (breaking)

- **build!: rho-kit needs Go 1.27.** Every module declares `go 1.27.4`, so
  a consumer needs Go 1.27.4 or newer and a `go` directive of at least
  1.27.4 in its go.mod. `kit-new` scaffolds `go 1.27` and a CI job on
  Go 1.27.4. Go 1.27's `go fix` modernised the code
  (`sync.WaitGroup.Go`, `t.Context`, range over integers,
  `errors.AsType`, `slices` and `maps`); behaviour is unchanged.

### security/jwtutil: jwx v4 (breaking)

- **build!: jwx v4.** `jwtutil.WithSigningMethod` takes a
  `jwa.SignatureAlgorithm` from `github.com/lestrrat-go/jwx/v4/jwa`; a
  consumer that passes one imports that path instead of `.../jwx/v3/jwa`.
  No other jwx type is part of the kit's API. On Go 1.27 jwx v4 needs no
  `GOEXPERIMENT`. Verification changes only for malformed input: jwx v4
  rejects protected headers with control characters or invalid UTF-8 and
  malformed NumericDate strings such as `"1.5.5"`.

### app/redis, infra/redis, grpcx/client, security/jwtutil, authz/openfga

- **fix: the TLS clones accept a `netutil.ReloadingClientTLS` config.**
  `app/redis.Module`, `infra/redis.Connect`/`ConnectUniversal`/
  `Config.Options`, `grpcx/client.WithTLSConfig`, the JWKS HTTP client of
  `security/jwtutil` and the OpenFGA HTTP client panicked or failed on its
  `InsecureSkipVerify`, although the kit's peer verifier
  (`tlsclone.PeerVerifier`) in `VerifyConnection` checks chain and host
  name on every handshake. They now clone with
  `tlsclone.WithAllowPeerVerifier()`, as the messaging backends and the
  outbound HTTP client do; `InsecureSkipVerify` with no or another
  `VerifyConnection` is still refused.

### infra/sqldb/pgx

- **feat(infra/sqldb/pgx): `Config.ClientCertificate func() (*tls.Certificate,
  error)`** is called on every TLS handshake, so each new physical
  connection presents the current client certificate and a renewed one
  needs no restart; pass the `ClientCertificate` method of a
  `netutil.CertificateSource`. It is set on the TLS config of the primary
  host and of every TLS fallback. `Connect` fails when the DSN does not
  enable TLS or also sets `sslcert`/`sslkey`; the sslmode checks and the
  server verification are unchanged. Existing connections keep their
  certificate until `Pool.Reset` or their lifetime ends.

### every module

- **build: each module carries its license.** A module zip holds only its
  own directory, so none had the root `LICENSE.md`, and pkg.go.dev and
  license scanners found no license. Every directory with a go.mod (the
  published modules, examples included, and the internal `tools/*`
  modules) now has a `LICENSE` identical to `LICENSE.md`, and
  `make check-publishable` (run by `ci`, `ci-fast`, `release-candidate`
  and the release workflow) fails for a tracked go.mod without one.

### infra/sqldb/dbtest

- **feat(infra/sqldb/dbtest): one PostgreSQL container per package.**
  `NewCluster(prefix)` shares a container among a package's tests:
  `Database(t)` creates an empty database per test and drops it when the
  test ends, the container starts with the first database, and `Run(m)`
  from TestMain removes it. The Postgres integration tests in
  `testing/integrationtest` use it (auditlogpg 108 s to 6 s).

### Makefile

- **build(Makefile): the release candidate runs the unit tests once.**
  `test-cover` (`go test -race -coverprofile`, every workspace package in
  one invocation, plus the tool modules under race) stands for `test-race`
  and `test-short`, which `ci` and `ci-fast` keep; `test-race` and `build`
  run in one invocation too, and `test-integration` runs only the packages
  with integration files.

### infra/sqldb/dbtest/pgtemplate (new module)

- **feat(infra/sqldb/dbtest/pgtemplate): copy each test database from a
  migrated template.** `Template{Prefix, Hash, Owner, Build}.Clone` creates
  a test database with `CREATE DATABASE … TEMPLATE`, building the template
  of `Hash` first when the cluster has none, under an exclusive advisory
  lock that also drops the templates of other hashes under the prefix;
  copies hold the lock shared, so no template goes while it is copied. A
  copy takes the template's privileges on the database (`datacl`), which
  `CREATE DATABASE` leaves out, so the admin connection is a superuser; a
  copy that fails half-way is dropped. Only templates go: an unfinished
  build of another hash stays, and a copy may not take the prefix.
  `Hash(sets, modules, extra...)` names the state from the migration files,
  the versions of named modules and extra text, and fails on a module the
  binary does not link.

### dependencies

- **chore(deps): every requirement at its newest release that is at least
  7 days old** (supersedes Dependabot #153, #109–#111 and #119–#122),
  among them River v0.51.2, pgx v5.13.0, gRPC v1.85.0, nats.go v1.56.0,
  amqp091-go v1.17.0, goose v3.30.1, go-jose v4.1.9, testcontainers-go
  v0.45.0, the Kubernetes client v0.37.2, the AWS SDK (s3 v1.116.0, kms
  v1.63.0), google.golang.org/api v0.316.0 and golang.org/x/crypto
  v0.59.0, net v0.63.0, oauth2 v0.38.0.
- **chore(deps)(resilience/retry): cenkalti/backoff v6.** The new major
  changes only backoff's own retry helpers; `ExponentialBackOff`, which
  the kit wraps, is unchanged.
- **build:** golangci-lint v2.15.0 (its errcheck now checks errors
  received from a channel, which the tests and an example now do; two
  functions over the gocognit limit are split), govulncheck v1.10.0, and
  the workflows and the `kit-new` CI template pin actions/checkout v7.0.1
  and actions/setup-go v7.1.0 by commit SHA.
- **build(tools): `make check-dashboard-metrics` reads tracked files
  only** (`git ls-files`), so a worktree or untracked copy under the
  checkout no longer satisfies it. The redis, redis stream and redis queue
  metric helpers take the full metric name, so the check finds each name
  as one literal; the exposed names are unchanged.

## v2.49.0 — 2026-11-20

Every workspace module is released at v2.49.0 (`release/v2.49.0`). No breaking changes.

### httpx/openapifilter (new module)

- **feat(httpx/openapifilter): serve part of an OpenAPI contract per run.**
  `Filter{Extension, Keep}` keeps the operations whose extension value
  `Keep` accepts (unmarked ones always), and `Apply`/`Spec` drop the rest,
  the paths left empty, the tags no kept operation names and the
  components only removed operations reached; a component no path reached
  (a webhook payload) stays. `NewRoutes` is a mux for oapi-codegen's
  `BaseRouter` that registers only kept operations, so the others answer
  as unknown paths, and `Missing` lists kept operations no handler
  registered. `Unknown` lists operations with a value the filter does not
  decide. The module owns the kin-openapi dependency (allowlisted).

## v2.48.2 — 2026-11-15

Every workspace module is released at v2.48.2 (`release/v2.48.2`). No breaking changes.

### data/queue/riverqueue

- **fix(data/queue/riverqueue): the periodic registry's clients never
  reindex.** River's nightly reindexer runs REINDEX on its job table's
  indexes, which needs the owner of River's tables; a service's
  least-privilege job login is not, so every run failed with
  `permission denied for index river_job_*`. `Client` and `InsertOnly`
  now share one configuration with `ReindexerSchedule` set to
  `river.NeverSchedule()`.

## v2.48.1 — 2026-11-12

Every workspace module is released at v2.48.1 (`release/v2.48.1`). No breaking changes.

### testing/expandonly

- **fix(testing/expandonly): a retried concurrent index build may drop its
  own index first.** `DROP INDEX [CONCURRENTLY] IF EXISTS x` passes when the
  same file creates `x` and no earlier migration of the set creates it
  (history and DO blocks included), so a migration can clean up the invalid
  index a failed `CREATE INDEX CONCURRENTLY` left and build it again
  ([database](docs/ai/sqldb.md)). A drop without IF EXISTS, of an index an
  earlier migration created, or of one the file never creates still needs
  `-- contract: vX.Y.Z <why>`. Every file of a set is now parsed, history
  too; one PostgreSQL cannot parse fails the check.

## v2.48.0 — 2026-11-12

Every workspace module is released at v2.48.0 (`release/v2.48.0`). No breaking changes.

### infra/sqldb/pgx

- **feat(infra/sqldb/pgx): `IsTransient` tells database errors that pass
  from the work's own.** True when the context ended, the server could not
  be reached or timed out, pgx never sent the statement, or the server
  refused the work for its own state (SQLSTATE classes 08, 40, 53, 57, 58).
  Every other error comes back on every try, so a queue consumer can retry
  only transient errors and dead-letter the rest
  ([database](docs/ai/sqldb.md#transient-errors)). It classifies only: an
  error a message itself causes on every try (a statement timeout) is also
  transient, so a consumer still bounds its retries per message.

## cmd/kit-basepin v2.47.0, cmd/kit-vulngate v2.47.0 — 2026-11-11

### cmd/kit-vulngate, cmd/kit-basepin

- **feat(cmd/kit-vulngate): a finding upstream has not fixed waits.**
  `-upstream pinned=report.json` names a scan of the pinned image's tag as
  it is now. A finding that would fail in the pinned image but that newest
  image still carries is listed as `waits on upstream: <newest image>
  <id>`, recorded in the baseline with that image (`upstream`, name:tag@
  the scanned platform's manifest digest, not the index digest) and
  passes: no release of ours can fix it. Once the newest image drops it,
  it fails, as moving the pin fixes it. A scan that is not of the pinned
  repository by its tag is refused.
- **feat(cmd/kit-basepin): pins move themselves.** `-text file` checks
  every `name:tag@sha256:…` a file names (a Makefile, a script, a
  workflow); `-fixes file`, generated, names pinned digests whose findings
  the tag's newest image drops, which override the wait like
  `-advisories`; `-write` moves every pin past its wait or named by an
  advisory, replacing the old digest wherever the files read write it, and
  drops the `-advisories` entries of the digests it moved. A pin whose new
  digest has no known age stays, is listed and fails the run (exit 1).
  `-verify program` checks each new digest before anything is written and
  its result is named with the move.

## v2.46.0 — 2026-11-11

Every workspace module is released at v2.46.0 (`release/v2.46.0`). `make lint` fails on Go that is not `gofmt -s` formatted (`check-fmt`); the workspace is formatted.

### data, data/ratelimit/redis, data/queue/riverqueue, httpx, realtime/centrifuge, observability

- **feat(data/ratelimit): `Fallback`** asks a shared limiter (Redis) and,
  while it fails, a local one, so an unreachable Redis narrows the budget
  to one instance instead of refusing every request; it logs once when the
  shared limiter starts failing and once when it answers again.
- **feat(data/ratelimit/redis): a failure names its class.** The error of
  a failing Redis call carries the class of the failure (`context_canceled`,
  `pool_timeout`, `reply_NOAUTH`, `network_timeout`, …) in its safe
  message, never the driver's text.
- **feat(httpx/middleware/ratelimit): `Limit`**, a middleware over any
  `data/ratelimit.Limiter` (memory, Redis or a `Fallback`), a budget per
  key (`Keys`; the client address by default; a request `Keys` names no
  budget for is refused), with the
  draft-ietf-httpapi-ratelimit-headers fields: `RateLimit-Policy` on every
  answer (`Policy`, `PerMinute`, `SetPolicy`), `RateLimit` and
  `Retry-After` on a refusal (`SetRemaining`), `Retry-After: 5` while the
  limiter itself fails; `Refuse` and `Unavailable` write a product's own
  problem bodies.
- **feat(httpx/middleware/ratelimit): the limiters are
  `data/ratelimit.Limiter` implementations.** `KeyedLimiter.Allow(ctx,
  key)` and `Limiter.Allow(ctx, ip)` return `(allowed, retryAfter
  time.Duration, err)`, so either can be handed to `tenant.New` or any
  other consumer of the one limiter interface; `AllowN(ctx, key, n)` has the
  same shape. Key validation and `ErrInvalidKey`/`ErrInvalidLimiter` are
  `data/ratelimit`'s.

- **feat(data/queue/riverqueue/periodic): a service's recurring tasks on
  River.** `Registry` runs a task every interval (`Every`, `Add`), per
  organization every interval (`EveryPerOrg`: a dispatcher lists the
  organizations, each becomes its own job under the scope
  `Options.OrgContext` derives) and on demand (`Task`, `RunTask`,
  `RunOrgTask`); a service's own kinds go through `AddWorker`, whose
  worker `Timeout` and a task's `Timeout` size River's stuck-job rescue to
  the longest job, so a job within its time is never run twice; `Client`, `InsertOnly`, `Run` and `Migrate` are the
  lifecycle. A run is unique while it waits or runs (`UniqueWhileWaiting`),
  so a completed run never blocks the next tick. The job kinds are
  `rho.periodic` and `rho.org_task`; a product that moves here from its
  own kinds leaves their queued jobs to be discarded as unknown.
- **feat(httpx/problemdetails): coded problems.** `Coded` is a problem an
  API declares once (`Declare`, listed by `Declared` for a test to prove
  each code has its texts) and answers with parameters (`With`), found in a
  wrapped error by `Is`, and written by `WriteCoded` with the extensions
  `code`, `params`, `requestId` and a `Retry-After` header.
- **feat(httpx): `ParseRetryAfter`** reads a `Retry-After` value in
  seconds, fractions rounded up, or as an HTTP date.
- **feat(httpx/middleware/clientip): `Middleware`** sets each request's
  `RemoteAddr` to the client behind the trusted proxies, keeping the port,
  so rate limits, audit and logs that key on `RemoteAddr` agree with
  `ClientIPWithTrustedProxies`; with no trusted proxies it rewrites nothing.
- **feat(realtime/centrifuge): `NewConnectionTokens`** turns a PEM signing
  key into the signer of a service's connection tokens and the verifier
  `WithJWTAuth` takes, for one issuer, audience, lifetime and claim set.
- **feat(observability/logging): `Config.Output`** is where the log goes
  (stdout unless set), for a command whose stdout an operator reads.
- **tools/golangci.yml** is the linter set every product's `.golangci.yml`
  starts with, between its `# rho-kit golangci.yml begin` and `end`
  lines; `make lint-config` prints the digest a product pins in its
  `.golangci.sha256`.

Breaking: `clientip.ClientIPWithTrustedProxies(r, nil)`,
`ratelimit.WithTrustedProxies` and `auditlog.WithTrustedProxies` with an
empty list trust no proxy (the client is `RemoteAddr`); `clientip.ClientIP`
alone keeps the loopback default. `KeyedLimiter.AllowKey` and the `Allow(key) (bool, int)` wrapper,
`ValidateKey`, `MaxKeyBytes`, `ErrInvalidKey` and `ErrInvalidLimiter` of the
middleware package are removed (`AllowN`'s retry-after is a Duration);
`middleware/auth.UserID` (use `Subject`) and its `authtest` helper
`WithUserID` (now `WithSubject`, which stamps the subject key), and
`openapi.Options.ErrorMapper` (which `Mount` never read; pass the mapper to
`StrictErrorHandler`) are removed.

### crypto

- **feat(crypto): one sealing API.** A value kept at rest is sealed with
  `crypto/envelope`: `envelope.NewBox` over a `kekstatic.KEK` or a KMS
  adapter binds each value to its purpose and record and rotates through
  the KEK. `envelope.KeyID(blob)` names the key a blob is under, which a
  reseal pass needs; `kekstatic.ErrUnknownKeyID` is the error of a key the
  KEK no longer holds. `crypto/encrypt` keeps the AES-256-GCM primitive
  (`NewGCM`, `EncryptBytesAAD`, `DecryptBytesAAD`).

Breaking: `crypto/secretcrypt`, `encrypt.FieldEncryptor` (with its
`enc:v1:`/`enc:v2:`/`enc:v3:` prefixes), `encrypt.Keyring`/`Key`/
`ErrUnknownKey` and `masking.DecryptAndMaskURL` are removed. A value one of
them sealed is opened with crypto v2.39.0 or earlier and sealed anew with a Box before
this release is taken; nothing in this release reads the old forms.

### auth/oauth2/redis

- **feat(auth/oauth2/redis): `WithEncryption` seals with an
  `envelope.Box`** over a `kekstatic.KEK` of the keys, bound to the Redis
  key. Key IDs are 1-32 bytes of `[A-Za-z0-9._:/-]`.

Breaking: values sealed by an earlier release (the `rk1.` keyring form) are
read as absent, so every signed-in user signs in again once after the
deploy.

### httpx/middleware/signedrequest/redis

Breaking: `WithNonceTimeout`, an alias of `WithCallTimeout`, is removed.

### grpcx

Breaking: `interceptor.UserID` is removed; `Subject` reads the subject.

### infra

Breaking: `infra/storage/retry` and `infra/storage/circuitbreaker`, storage
wrappers over `resilience/retry` and `resilience/circuitbreaker` with option
sets of their own, are removed; wrap a storage call in the resilience
packages directly.

### testing/integrationtest

- The `cryptoencrypt` integration test went with `encrypt.FieldEncryptor`.

## testing/expandonly v2.45.0 — 2026-11-10

- **feat(testing/expandonly): a library's migration sets.** `Set.Upstream`
  names where a set's files come from when a product runs a library's
  migrations beside its own. Their contract comments name the library's
  releases, so each one past `After` must be adopted in `Options.Adopted`
  under the product release that first ships it, and that release counts
  for the rollback floor; an undeclared contraction there names the
  library, and an adoption that matches no declaration is a finding.

## testing/expandonly v2.44.0 — 2026-11-10

- **feat(testing/expandonly): schema migrations stay expand-only, as a
  test.** `Run` and `Check` classify each goose Up section from
  PostgreSQL's parse tree (pg_query_go, cgo, tests only): dropping,
  renaming, retyping or tightening what existed before the file (a column,
  table, index, constraint, function; NOT NULL, a CHECK, a unique index,
  row-level security, a REVOKE, an owner, role or setting change,
  TRUNCATE) is a finding that names the
  statement, file and line, unless the file declares
  `-- contract: vX.Y.Z <why>`. DO blocks are read through their PL/pgSQL.
  `Set.After` leaves the history out; `Options.Floor` checks the rollback
  floor file against the newest declared release.

## observability v2.44.0 — 2026-11-09

- **feat(observability/health): the probe speaks mTLS.**
  `HealthCheckOptions.TLS` makes the probe use HTTPS with that client
  configuration (a client certificate, the listener's CA, a server name),
  for a readiness endpoint that requires a client certificate.
  `CheckHealth(ctx, opts)` runs one probe and returns its error;
  `RunHealthCheckOptions` wraps it and exits. The probe no longer goes
  through a proxy from the environment, keeps no connection open, takes an
  IPv6 host with or without brackets, and refuses a port outside 1–65535
  before it dials.

## crypto v2.39.0 — 2026-11-09

- **feat(crypto/envelope): only the current formats open.** `Decrypt` and
  `Rewrap` read only v3 blobs; a v2 blob fails with `ErrUnsupportedVer`.
  `Box.Open` opens only values sealed with the length-prefixed binding; a
  value sealed before v2.37.0 with purpose and binding joined by "/"
  fails with `ErrAuthFailed`.

Breaking: seal every v2 blob and pre-v2.37.0 Box value anew (open, then
seal) with crypto v2.38.0 before taking this release.

## security v2.41.0 — 2026-11-09

- **feat(security/netutil): `SSRFSafeDialer`.** A DialContext that resolves
  and checks the target on every call and dials it as the dynamic
  transport does (which now uses it), for a client that is not net/http.
- **feat(security/netutil): `ErrBlocked` and `ErrUnresolved`.** Every
  refusal of the guard wraps `ErrBlocked` (a malformed host or dial
  address, a private/reserved literal, every resolved address
  private/reserved, no address of the dialed family); a DNS failure or an
  empty answer wraps `ErrUnresolved`, which a later try may pass. Test them
  with `errors.Is`; the texts changed: "ssrf: host is private/reserved" is
  now "ssrf: blocked: private/reserved address", "ssrf: all resolved IPs
  are private/reserved" is "ssrf: blocked: every resolved address is
  private/reserved".

## security v2.40.0 — 2026-11-09

- **fix(security/netutil): the SSRF transports dial every permitted
  address.** `SSRFSafeTransport`, `SSRFSafeClient` and the dynamic
  transport resolve once, keep every address the guard permits and try
  them IPv6 and IPv4 alternating (RFC 8305), starting with the family of
  the first answer, the next one when an address does not answer, at most
  six addresses within one 10-second dial budget. A host
  whose path over one family is broken is reached over the other; before,
  only the first permitted address was dialed. `ResolveAndValidate`
  returns the first address of that order.
- **feat(security/netutil): `WithSynthesizedNAT64`.** Together with
  `WithNAT64` it also tries each permitted IPv4 address through the prefix,
  IPv6 first, so an IPv6-only host reaches an IPv4-only name without
  DNS64. `WithNAT64` alone still only accepts addresses in the prefix.

## observability v2.43.0, observability/auditlog/postgres v2.43.0 — 2026-11-08

- **feat(observability/auditlog): one retention mechanism with a sealed
  record.** `ComputeCut` (and `Logger.ComputeCut`) verifies the chain and
  returns the `Cut` of the oldest contiguous events written before a given
  time; the newest event always stays. `Cut.Encode` / `DecodeCut` sign it
  for the role that removes events (`CutSigner` / `CutVerifier`, Ed25519
  through `NewEd25519CutSigner` / `NewEd25519CutVerifier`, a lifetime the
  caller sets). `RetentionRecord{Watermark, Removed, PrunedBefore,
  PrunedAt}` is sealed with a retention key the caller provides;
  `RetentionRecord.Verification(period, minimum, now)` turns it into the
  `Verification` to verify with. `Logger.Prune` is the one-role path:
  verify from the record, cut, apply. Retention below the caller's minimum
  fails with `ErrRetentionTooShort`, a record without its seal with
  `ErrRecordUnsealed`, a cut that no longer matches with `ErrCutRefused`.
- **feat(observability/auditlog): past a watermark the first remaining
  event must not be older than `Verification.PrunedBefore`.**
- **feat(observability/auditlog/postgres): `Store.ApplyCut` and
  `Store.RetentionRecord`.** ApplyCut removes a cut and replaces the sealed
  record in `audit_log_retention` (migration `20261109000001`) in one
  transaction, under the chain lock and with the rows locked, and joins a
  `WithTx` transaction.

Breaking: `RetentionStore` is `RetentionRecord` plus `ApplyCut`;
`Store.DeleteBefore`, `RetentionJob` and `WithRetentionWatermarkSink` are
gone, since they removed events without a record the chain could verify
from. Schedule `Logger.Prune`, or `ComputeCut` and `ApplyCut` in two roles.

## observability v2.42.0 — 2026-11-08

- **feat(observability/auditlog): `Verification.Removed` tells a pruned
  anchor from a cut tail.** Given how many events retention removed in all,
  kept with the watermark out of the store writer's reach, positions count
  from the chain's first event ever: `Head.Events` includes the removed
  events, the anchor must sit at its position past a watermark too, and an
  anchor that is gone is `ErrAnchorPruned` only when its position is among
  the removed events; past them the tail was cut, `ErrChainBroken`.
  Without `Removed` verification behaves as before.
- **feat(observability/auditlog): `VerifyStore`.** Anchored verification
  with the chain keys alone, for operator tooling that neither appends nor
  lists and so holds no cursor key.
- **feat(observability/auditlog): `Verification.PrunedBefore` keeps a
  sweep within the retention period from passing as retention.** An anchor
  that is gone counts as pruned only when its time is before PrunedBefore
  (the earlier of the recorded cut and now minus the retention period);
  without a time, or written since, it fails with `ErrChainBroken`.
- **feat(observability/auditlog): `Head` carries its event's time and is
  text.** `Head.At` is the latest write time of the walked events up
  to the newest (a backdated newest event keeps the time written before it,
  as retention removes only a contiguous oldest part written before its cut).
  `MarshalText` writes a head as one word, `events:keyID:hmac:at` (HMAC in
  hex, at in Unix microseconds, empty only when no event was walked), and
  `UnmarshalText` reads it back (`ErrInvalidHead` otherwise), so operators
  keep and pass back the whole anchor.

## testing/doctruth v2.41.1 — 2026-11-08

- **fix(testing/doctruth): a module RunHosts scans must be built from the
  packages.** A misspelt or renamed `Modules` entry matched no package and
  left the scan empty, so the check passed; it is now an error.
- **feat(testing/doctruth): `HostOptions.SkipFiles`.** Path globs, relative
  to Root, of built files that hold data rather than defaults (an embedded
  schema's examples) are not scanned.

## testing/doctruth v2.41.0 — 2026-11-08

- **feat(testing/doctruth): the hosts a repository dials stay declared and
  documented.** `doctruth.RunHosts(t, HostOptions{Root, Declared, NotDialed,
  Document})` reads the https:// literals in the Go, cgo and embedded files
  the commands are built from (`go list -deps` outside any workspace, with
  the release's `GOOS` and `Tags`, in the repository's `Modules`): each
  host must be declared (a name or `*.domain`) or named as not dialed, and
  each declared host must be listed in the document's "Outbound hosts"
  section. A host a dependency dials by default goes in `Unnamed`; a dial
  without an https:// literal is not seen.

## testing/doctruth v2.40.1 — 2026-11-08

- **fix(testing/doctruth): a repository name broken before an indented line
  matches.** The continuation of a list item starts with its indent, so
  "the account" and "  platform's" did not join as "account platform"; the
  line is joined without its indent.

## testing/doctruth v2.40.0 — 2026-11-08

- **feat(testing/doctruth): a repository's docs stay true to its tree, as
  a test.** `doctruth.Run(t, Options{Root, OtherRepositories})` fails when
  the architecture document's package section (a folder tree in code blocks
  or a package table) names a folder that does not exist or leaves out a Go
  package under cmd/ and internal/ (test fixtures and gen/ exempt), and
  when a backticked repository path in the architecture, security, ADR,
  README or top-level deploy documents does not resolve. A path git ignores
  counts as resolved; a line, the line after it, or a section naming one of
  `OtherRepositories` cites that repository and is skipped; `vX.Y.Z`, `<` and
  `{` mark patterns. `Check` returns the findings for other callers.

## security v2.39.0 — 2026-11-07

- **fix(security/netutil): `ReloadingServerTLS` keeps the caller's checks
  on every handshake.** Each handshake took a config of its own with only
  the certificate, CA pool, ClientAuth and TLS 1.3, so what the caller set
  on the returned config afterwards, `VerifyConnection` (who may connect),
  `VerifyPeerCertificate` or `NextProtos`, never applied: any certificate
  of the CA passed. A handshake now takes a clone of the caller's config
  with the current certificate and CA pool.

## app v2.39.0, app/http v2.39.0 — 2026-11-07

- **feat(app/http): the internal ops server can take a TLS configuration
  of its own.** `apphttp.WithInternalTLS(cfg)` serves /health, /ready and
  /metrics with `cfg` instead of the kit server TLS, so they can require a
  client of their own (a monitor's workload certificate) apart from the
  public API's clients, also in a service without a public server or kit
  TLS. The Builder reads it through the optional `app.InternalTLSProvider`.
  Leaving loopback still needs `WithInternalNonLoopback`. The config
  covers /health and /ready too: when it requires client certificates,
  every probe of the internal port needs one as well.

## observability v2.39.0, observability/auditlog/postgres v2.39.0 — 2026-11-07

- **feat(observability/auditlog): an entry commits with its change.**
  `auditlog.Join(ctx, tx)` hands a Store the caller's transaction;
  `LogE` passes it for success events only, so a refusal or failure stays
  on record when the change rolls back. `auditlog/postgres.WithTx(ctx, tx)`
  joins a `pgx.Tx`: the event is appended inside it and commits or rolls
  back with the change. The transaction must be READ COMMITTED
  (`ErrNotReadCommitted` otherwise), and it holds the chain lock until it
  ends, so append as its last statement before COMMIT. A refusal or failure
  logged from that ctx after a joined append fails at once with
  `ErrChainHeld`: log it before the success entry or outside the change.
- **feat(observability/auditlog/postgres): bounded lock wait and no
  forks.** An append waits for the chain lock at most `WithLockTimeout`
  (default 5 s, at least 1 ms; `New(pool, opts...)`). Migration
  20261107000001 adds a unique index on `prev_hmac` (built
  `CONCURRENTLY`, outside a transaction), so an append that chained onto a
  stale head fails instead of forking the chain. On a chain that
  already forked, the migration stops before building anything and names
  how many links are shared (find them with `SELECT prev_hmac FROM
  audit_log_events GROUP BY 1 HAVING count(*) > 1`); an INVALID index an
  interrupted build left is dropped and built again.

## cmd/kit-basepin v2.39.0 — 2026-11-07

- **feat(cmd/kit-basepin): pinned images stay current.** Reads the images
  Dockerfiles pin (`FROM name:tag@sha256:…`, also with `--platform`, or
  `FROM ${X}` with a pinned, possibly quoted `ARG X` default) and the
  service images of `-compose` files (`image:`, or a `${X:-…}` default; a
  variable without default is listed as not checked, an image of an
  `-own` prefix skipped), and asks the registry which digest each tag
  names now. A pin behind its tag fails (exit 1) once the tag's digest is
  past the dependency wait (`-wait`, 7 days), dated by Docker Hub's tag
  API or a `tags/list` with upload times (Google's registries). A digest
  dated only by its build date, or not at all, fails too, the output
  naming a build date as such. Within the wait the old pin passes, unless
  `-advisories` names the pinned digest with an advisory, which overrides
  the wait. A pin of one platform's manifest is current while the tag's
  index lists it. Exit 2 for a `FROM` or image without tag and digest, a
  `FROM ${X}` whose `ARG` has no pinned default, an `ARG` line with more
  than one name, an advisory for a digest nothing pins or that the tag
  still has, and a token realm that is not https on the registry's own
  host or its known auth host (auth.docker.io for Docker Hub). Anonymous
  pulls only; standard library only.

## cmd/kit-vulngate v2.39.0 — 2026-11-07

- **feat(cmd/kit-vulngate): third-party components and the previous
  release.** `-policy` names a repository's third-party components: an
  upstream image by repository (`"image"`), or a binary someone else
  releases inside an image of ours by report name and file (`"target"`,
  `"path"`, `path.Match` patterns). What no component holds is ours. A
  component no report holds is fine (a gate may scan one image only).
- **feat(cmd/kit-vulngate): a stateful baseline.** `-baseline` takes the
  previous release's third-party findings (component, package and
  vulnerability ID or alias, not the version), each `inherited` or `new`;
  `-record` with `-release` writes this run's when the gate passes. An
  inherited finding is tracked, as its deadline counts from when the
  component ships the fix, which the reports cannot tell. Any other is
  new: held to its deadline from the package's fix, and recorded with its
  first day and due date, which every later gate holds it to until it is
  gone; recording never makes it inherited. `-record` needs `-baseline`,
  so a missing baseline never turns findings inherited; only the first
  baseline (`-report -record -initial`, of what is deployed) or a reviewed
  edit of the committed file marks an entry inherited. Without `-baseline`
  every third-party finding is new, as strict as before.
- **feat(cmd/kit-vulngate): an inherited known exploited finding fails**
  once `inheritedKev` (default 14 days) has passed since the package's
  fix; one whose fix date is unknown fails at once.
- **feat(cmd/kit-vulngate): the baseline names its release.** The gate
  prints it; `-previous` refuses a baseline of neither the previous
  release nor this one (a rerun).
- **feat(cmd/kit-vulngate): `-report` lists what is deployed** by the same
  rules, with each finding's owner (`own` or the component) and deadline,
  and exits 1 when one is past its deadline, for a monitor to notify.
- **feat(cmd/kit-vulngate): deadlines come from the policy file**
  (`"deadlines": {"kev": "72h", "inheritedKev": "14d", "critical": "7d",
  …, "unknown": "90d"}`); an unknown key or a negative deadline exits 2.

Breaking:
- A low finding is held to 90 days, not to the next release.
- `-kev`, `-critical`, `-high`, `-medium` and `-low` are gone (exit 2);
  set the deadlines in the `-policy` file.

## v2.38.0 — 2026-11-06

- **feat(httpx/middleware/ratelimit): KeyedLimiter.AllowN takes n requests
  at once.** It allows them when all of them fit in the key's window and
  counts them all; when it refuses, it counts none, so a batch that does not
  fit spends nothing of what is left (a refused `Allow` still counts, as
  before). A count below one or above the limit is `ErrInvalidCount`.
- **fix(deps): github.com/klauspost/compress v1.20.3** in every module that
  requires it. v1.20.1 panics on crafted two-block zstd frames
  (GO-2026-6865, GHSA-fpmh-frq8-7rj8), reachable through `codec/zstd`'s
  decoder; v1.20.3 carries the fix of v1.20.2, re-applied (fse count and
  norm checks, huff0 weights tableLog), and is the version the platform
  pins.

## cmd/kit-vulngate v2.37.1 — 2026-11-05

- **fix(cmd/kit-vulngate): an acceptance can be limited to one image.**
  `image` (`name[:tag]@sha256:<digest>`) in an accepted finding makes it
  apply only to reports of that image: a registry scan by digest names it
  (grype `registry:name@sha256:…`), and `image=report.json` names it for a
  report of an archive built from it. Repository and digest are compared,
  Docker Hub's implied registry and `library/` normalised, the tag
  ignored. Without `image` an acceptance applies everywhere, as before.
- **fix(cmd/kit-vulngate): two reports of one name are refused** (exit 2):
  their findings would be listed as one target, so a clean report could
  stand for a dirty one.

## v2.37.0 — 2026-11-05

- **fix(crypto/envelope): Box keeps binding elements apart.** The caller
  AAD was purpose and binding joined by "/", so `Seal(x, "a/b")` and
  `Seal(x, "a", "b")` were interchangeable. New seals bind
  `"\x00envelope.Box/v2\x00"` followed by the uvarint-length-prefixed
  purpose and each binding element. `Open` still accepts values sealed the
  old way (one KEK call either way); no old AAD can equal a new one because
  `NewBox` refuses a purpose starting with a NUL byte. Old values stay
  ambiguous until resealed: reseal them to bind them unambiguously.
- **fix(observability/auditlog): rolling chain-key rotation.** Every append
  checks which configured key sealed the chain head and never seals with an
  older one. `WithNextChainKeys(next...)` lets a replica still sealing with
  the previous key verify with the new one and seal with it once the head
  does; a replica that does not know the head's key refuses with the new
  `ErrChainHeadUnknown` instead of adding events no verification accepts.
  Rotate in two rolls: new key as next key everywhere, then as sealing key
  (docs/ai/credential-rotation.md). Replicas on earlier kit versions must
  be upgraded before a rotation.
- **fix(observability/auditlog): `ErrAnchorPruned`.** When retention removed
  the anchored event and later ones, verification returns `ErrAnchorPruned`
  instead of `ErrChainBroken` ("tail was truncated"), unless a remaining
  event carries a key older than the anchored one.
- **feat(infra/sqldb/migrate, app/postgres): `Config.AllowAhead`.** Takes a
  database a newer release migrated as up to date, for rolling deploys and
  rollbacks under expand/contract; a squashed chain then goes undetected.
  `postgres.WithMigrationsAllowAhead()` sets it for every set. The default
  still refuses with `ErrAhead`.
- **fix(httpx, infra/messaging/{nats,kafka,amqp}backend): a no-op
  `VerifyConnection` no longer lifts the `InsecureSkipVerify` refusal.**
  Only the reloading client config's verifier does (new
  `tlsclone.PeerVerifier`, `VerifiesPeer`, `WithAllowPeerVerifier`;
  `netutil.IsReloadingClientTLS`), clones included.
- **fix(runtime, infra/outbox, httpx/middleware/ratelimit,
  realtime/centrifuge): stopped before start ends cleanly.**
  `cron.Scheduler`, `eventbus.Bus`, `batchworker.Worker`, `outbox.Relay`,
  the ratelimit limiters and `centrifuge.Node` wrap
  `lifecycle.ErrStoppedBeforeStart` when Stop ran before Start, so the
  Runner ends cleanly. `infra`, `httpx` and `realtime/centrifuge` now
  require `runtime/v2`.
- **fix(auth/oauth2/redis): `WithEncryption` uses `encrypt.Keyring`.** Same
  `rk1.` format; stored sessions and login states keep decrypting.
- **feat(auth/oauth2): `WithErrorRenderer(func(w, r, Failure))`** replaces
  the sign-in error page; `Failure{Kind, Status, ReturnTo, RetryURL}` with
  `FailureSignIn`, `FailureRefused`, `FailureUnavailable`. The built-in
  page stays the default. Since v2.21.0 callback failures answer with this
  HTML page instead of plain text.
- **fix(auth/oauth2): step-up `login_hint` from the live session.**
  `WithStepUpHintClaim(name)` picks the claim (default
  `preferred_username`, empty for none); a session past its absolute
  lifetime or idle timeout no longer supplies a hint. The sign-in retry
  window is a `time.Duration` (unchanged 2 minutes).
- **fix(codec/zstd):** `NewDecoder` refuses a `MaxSize` below `MinMaxSize`
  (1 KiB) with a clear error; new `Decoder.Close`, after which Decode
  returns `ErrClosed`.
- **fix(cmd/kit-vulngate):** `-kev`, `-critical`, `-high`, `-medium` and
  `-low` set the deadlines (defaults unchanged); a named `-accepted` file
  that does not exist exits 2 instead of counting as empty.
- **fix(security): retract v2.12.0**, whose `WithAllowedNetworks` let a
  wide IPv6 network reach IPv4 hosts.
- **docs:** `infra/messaging/natsbackend` `Fetch` states that messages
  delivered after it returned are redelivered after AckWait;
  `app/oidc.SessionClaims` names the module's own routes; examples and
  tests use neutral names (`urn:example:roles`); AGENTS.md states that the
  kit stays public and generic.

Breaking:
- `auditlog.Store.AppendChained`'s build takes the head `Event` instead of
  the previous HMAC; custom stores pass the newest event (the zero `Event`
  on an empty chain). `LogE` refuses (`ErrChainHeadUnknown`) a head no
  configured key sealed, which earlier chained on silently.
- `envelope.NewBox` panics on a purpose starting with a NUL byte; Box
  values no longer open with `Encryptor.Decrypt` and the `"purpose/..."`
  AAD.
- `centrifuge.RedisBackendConfig.PlaintextUnsafe` is now `WithoutTLS`.
- TLS configs with `InsecureSkipVerify` and a `VerifyConnection` of their
  own are refused by kit transports and messaging backends.

## cmd/kit-vulngate v2.36.1 — 2026-11-05

- **feat(cmd/kit-vulngate): patch deadlines as a release gate.** Reads
  grype JSON reports of the images and SBOMs that ship and fails when a
  vulnerability with a published fix is past its deadline, counted from the
  fix's date: CISA KEV 72 hours, critical 7 days, high 30, medium 90 (also
  without a severity), low by the next release. `-accepted` takes dated
  exceptions with a reason; one past its date counts again. Standard
  library only.

## v2.36.1 — 2026-11-04

- **fix(observability/auditlog): a missing or short chain key is no
  tampering.** Verification given no chain key, or one shorter than
  `MinChainKeyLen`, returns the new `ErrNoChainKey` instead of a wrapped
  `ErrChainBroken`, so a monitor that alerts on `ErrChainBroken` does not
  report a configuration error as a broken chain.

Error identity change: the standalone `VerifyChainFrom` and
`VerifyChainKeys` given a chain key shorter than `MinChainKeyLen` now return
`ErrNoChainKey` instead of `ErrChainBroken`; `errors.Is(err, ErrChainBroken)`
no longer matches that case.

## v2.36.0 — 2026-11-03

- **fix(observability/auditlog): the anchor binds its key and position.**
  v2.35.0 accepted an anchor equal to the retention watermark even after
  events were walked, and did not bind the anchored key, so whoever held a
  retired chain key could still cut and re-extend the tail. `Head` now
  carries `KeyID` beside `HMAC` and `Events`, and `Verification.Anchor`
  takes the whole `Head`: the anchored event must be sealed by the anchored
  key and, without a watermark, sit at the anchored position; no event from
  it on may carry an older key; once retention removed the anchored event,
  the watermark stands for it under the same key rule. An empty chain's
  head names the newest key.

Breaking: `Verification.Anchor` is a `Head`, not `[]byte`; pass the `Head`
a verification returned. v2.35.0's anchor check is not to be relied on.

## v2.35.0 — 2026-11-03

- **feat(observability/auditlog): rotate chain and cursor keys, anchor the
  head.** `WithChainKeys(newest, older...)` takes `ChainKey{ID, Key}`; the
  newest key seals new events with its ID bound into the HMAC, after a
  rotation marker (`RotationAction`) the Logger appends before its first
  event or at `Logger.RecordRotation`. `Logger.Verify` and the standalone
  `VerifyChainKeys` check each event against the key that sealed it and
  refuse an event sealed by a key older than the latest marker, a newer key
  without its marker, and an event without a key ID after a marker.
  `Verification.Anchor` takes the HMAC (`[]byte`) of the head an earlier
  verification returned: a chain no longer containing it (tail truncated or
  rewritten) fails.
  `WithCursorKeys(newest, older...)` accepts cursors of older keys. `Close`
  zeroes every key. Existing chains and `WithChainKey` keep verifying
  unchanged.
- **feat(observability/auditlog/postgres): `Store.Head`** returns the newest
  event (`auditlog.HeadReader`), so a rotation is recorded once.
- **feat(crypto/encrypt): `Keyring`, an AEAD over several keys.**
  `NewKeyring(newest, older...)` seals with the newest key and prefixes
  each ciphertext with its key ID (`"id." || ciphertext`); `Decrypt` opens
  with the key the ID names, `Current` tells whether a value needs
  resealing, and an unlisted ID fails with `ErrUnknownKey`.
- **feat(httpx/websocket): per-key connection limits.**
  `WithKeyLimits(NewKeyLimit(n, key))` caps concurrent connections per key
  (client address, member, ...) and refuses the upgrade beyond it with 429
  and `Retry-After`; `KeyLimit.Room` lets a status endpoint report whether
  a key could still connect. Refusals count under the
  `max_connections_per_key` reason.

No breaking changes.

## v2.34.1 — 2026-11-03

- **fix(infra/sqldb/migrate): operators see why a database is refused.**
  `ErrAhead` and its details (version table, recorded version, newest
  migration file) are safe messages, so `app.Main` and other redacting
  loggers show them instead of a redacted error.

No breaking changes.

## v2.34.0 — 2026-11-03

- **feat(infra/sqldb/migrate): refuse a database ahead of the files.**
  `Up` (and with it `postgres.WithMigrations`/`WithMigrationSet`) returns
  an error wrapping `migrate.ErrAhead`, naming the version table, the
  recorded version and the newest migration file, when the database
  records a version above the newest file of the set: one migrated by a
  newer release or by a chain since squashed into a baseline. goose alone
  took such a database as up to date and skipped later migrations.

No breaking changes for databases at or below the newest file.

## v2.33.1 — 2026-10-28

- **fix(data/cache): tenants never share a compute.** `ComputeCache` over a
  tenant-scoped backend (`cache/tenant.Wrap`) keyed singleflight by the
  cache key alone, so a concurrent miss of the same key by another tenant
  received the first tenant's value. The flight key now includes the
  caller's tenant ID, and the compute context carries that tenant ID (and
  no other caller value), so the result is stored under the right tenant.

No breaking changes.

## v2.33.0 — 2026-10-26

- **feat(auth/oauth2): `prompt=create`.** `GET /oauth/login` accepts
  `create` (Initiating User Registration via OpenID Connect 1.0) alone or
  with `login`, `consent` and `select_account`; a registration never
  names the signed-in person as `login_hint`.

No breaking changes.

## v2.32.0 — 2026-10-26

- **feat(messaging/natsbackend): `Fetch`.** Pulls one batch from a
  durable JetStream pull consumer with a message cap and a byte cap at
  once, an expiry and an optional idle heartbeat. Returns the messages
  received so far with the context error on cancellation; reports a
  missing consumer, a deleted consumer and a first message beyond the
  byte cap as distinct errors.
- **feat(messaging/natsbackend): multi-token subjects.** `Subject` joins
  values into a subject, each escaped into one token by `SubjectToken`
  (reversible with `ParseSubjectToken`, distinct values stay distinct);
  `ValidateSubject` and `ValidateFilter` check subjects and filters.

No breaking changes.

## v2.31.1 — 2026-10-26

- **chore(deps): the go-deps-minor-patch group** (Dependabot #142), among
  them centrifuge v0.40.1 with protocol v0.23.1 and pgx v5.11.0.
- **fix(realtime/centrifuge): `Connection.Disconnect` latches the
  publication write policy closed** before the close. centrifuge v0.40
  flushes the queue before it unsubscribes, so the guard no longer relied
  on the unsubscription: a PermissionDenied or Shutdown close still sends
  no further publication and makes no policy call. A close through
  `Underlying()` bypasses the kit and gets centrifuge's own order.
- **test(infra/sqldb/pgx):** pgx v5.11 refuses an unescaped `=` in a URL
  query value; the embedded-`sslmode` bypass test covers that and the
  escaped URL and keyword/value forms.
- **test(codec/zstd):** the slot bound is asserted directly instead of
  through the process heap, which measured GC timing.

No breaking changes.

## v2.31.0 — 2026-10-26

- **feat(sqldb/migrate): `DownTo`.** Rolls back to an explicit version, so
  a test or tool that needs the schema from before a migration keeps
  reaching it when later migrations are added (repeated `Down` calls do not).

No breaking changes.

## v2.30.0 — 2026-10-26

- **feat(httpx/webapp): `WithCSPNonce`.** index.html carries the request's
  nonce from `middleware/cspnonce` as `<meta property="csp-nonce" nonce="…">`,
  which React Aria reads for the style elements it adds, so an app needs no
  `style-src 'unsafe-inline'`. The page is then rendered per request
  (uncompressed, no ETag, `no-store`).

No breaking changes.

## v2.29.2 — 2026-10-25

- **fix(deps): mimetype v1.4.16** in `infra` (storage), `app/storage`, the
  storage backends, `uploadsec/clamav`, `storagetest` and `kittest`: v1.4.15
  is retracted by its author (quadratic time on crafted CDF files), and the
  storage layer sniffs uploaded content with it.

No breaking changes.

## v2.29.1 — 2026-10-25

- **fix(deps): moby/go-archive v0.3.0, moby/sys/user v0.4.1** in the
  testcontainers helper modules (`infra/sqldb/dbtest`,
  `infra/redis/redistest`, `infra/storage/storagetest`, `testing/kittest`,
  `testing/integrationtest`) and `auth/oauth2/redis`'s tests:
  GHSA-hfg8-hc9c-6c3h (tar extraction outside the target directory) and
  GHSA-mjcv-p78q-w5fw (unbounded user and group file parsing).

No breaking changes.

## v2.29.0 — 2026-10-25

- **feat(auth/oauth2): `WithHomePath`.** Failure pages and a recovered
  sign-in without a return path send the browser to this path instead of
  "/", for an application served under a base path on an origin it shares
  with others (such as `/accounts/` next to a product at the root).

No breaking changes.

## v2.28.0 — 2026-10-25

- **feat(security/netutil): `ValidateAllowedNetwork`.** Says why a network
  cannot be passed to `WithAllowedNetworks` (too wide, an IPv4 network
  written as IPv6, an IPv6 range carrying IPv4 addresses) as a log-safe
  error, so services report a configuration error instead of panicking.
- **feat(security/netutil): NAT64 (RFC 6052).** `NAT64Prefix`
  (`ParseNAT64Prefix`, `NewNAT64Prefix`, `WellKnownNAT64`) embeds and
  extracts IPv4 addresses at every prefix length (/32, /40, /48, /56, /64,
  /96, u octet zero). `WithNAT64(prefix)` makes the SSRF guard check an
  address in the prefix as the IPv4 address it carries.

No breaking changes.

## v2.27.0 — 2026-10-25

- **feat(codec/zstd): bounded zstd decoding.** A new module decodes zstd
  from untrusted senders within limits: `zstd.Limits{MaxSize, MaxRatio,
  RequireSize, MultiFrame, Concurrency}`. A frame declaring a larger size
  is refused before anything is allocated, the decoder itself stops at the
  bound (also across frames), data must be one frame with nothing after it
  unless `MultiFrame` allows more (`zstd.ErrFrames`), and at most
  `Concurrency` decodes hold memory at once, allocating only once they
  hold a slot; `zstd.ErrTooLarge` names a refusal. It owns the
  `klauspost/compress` dependency.
- **feat(crypto/envelope): Box.** `envelope.NewBox(kek, purpose)` seals
  values for one purpose, bound to what they belong to: the caller AAD is
  `purpose/binding...`, so a value copied to another record, tenant or
  purpose fails to open. `SealJSON` and `OpenJSON` seal typed values as
  JSON. Values sealed by an `Encryptor` with the same AAD open in a Box.

No breaking changes.

## v2.26.0 — 2026-10-25

- **feat(auth/oauth2): login_hint on GET /oauth/login.** An explicit
  `login_hint` (a login name or a domain such as `@example.com`, at most
  254 bytes, no spaces or control characters) is validated and forwarded
  to the authorization request. A step-up login (`prompt` or `max_age`)
  with a signed-in session names that person by their
  `preferred_username` claim, so the provider asks them to confirm rather
  than to choose again.

## v2.25.0 — 2026-10-24

- **feat(core/redact, app): safe error messages on startup failures.**
  `redact.Safe`, `redact.Safef` and `redact.WrapSafe` mark error messages
  that are safe to log (constant text and non-secret values such as
  environment variable names); `redact.SafeMessager` is the interface
  behind them. `redact.SafeMessages` / `redact.ErrorMessage` collect those
  messages from an error chain; every other frame stays redacted. The
  `app.Main` "application error" log and the gRPC listen-failure log now
  add `error_message`, so a service that refuses to start says why
  ("rate limiting must be declared explicitly: …", "config: required
  environment variable NATS_URL is not set").
- `core/config` loading and validation errors, `netutil.TLSConfig.Validate`
  and the `app.Builder` gates and wrappers are marked safe. A secret-file
  failure names the `_FILE` variable and the fs reason (for example
  "open failed: file does not exist"), never the path. The `WrapError`
  prefix counts as safe, because `Error()` already renders it verbatim.

No breaking changes; `Error()` texts are unchanged except that
`config.Load`'s secret-file error now names `<VAR>_FILE` instead of `<VAR>`.

## v2.24.1 — 2026-10-23

- **fix(runtime/lifecycle): a component stopped before it started ends
  cleanly.** A service told to stop while its components were still starting
  could fail with "FuncComponent already stopped": the Runner stopped a
  `FuncComponent` before its Start ran and reported Start's refusal as an
  error. Start now returns `lifecycle.ErrStoppedBeforeStart`, which the
  Runner takes as a clean end, like `http.ErrServerClosed`.

## v2.24.0 — 2026-10-23

- **feat(app/http, runtime/lifecycle): serve on a given listener.**
  `http.WithListener` and `http.WithInternalListener` serve the public and
  the internal server on a `net.Listener` the service made (a Unix socket, a
  socket inherited from the parent process) instead of binding the
  configured address; such a server needs no port, and the internal one no
  loopback host. `lifecycle.NewHTTPServerOn` serves an `*http.Server` on a
  listener. The app reads the listeners through the optional
  `app.ListenerProvider`, so other `HTTPConfigProvider` implementations are
  unaffected.

## v2.23.0 — 2026-10-23

- **feat(auth/oauth2): `__Host-` session cookie names.** With a session
  cookie name that starts with `__Host-`, the sign-in flow's cookies (pending
  sign-ins, the restart marker) use Path `/` so browsers accept the prefix,
  and `NewClient` refuses `WithCookieDomain` and `WithInsecureCookie`. Lets
  applications on one host but different ports keep cookies that no other
  host can set for them.

## v2.22.1 — 2026-10-23

- **fix(infra/redis): reconnect callbacks remain serialized after timeout.**
  Cancelling a callback's context no longer clears its running flag before
  the callback returns. This prevents overlapping callbacks when a callback
  ignores cancellation. The regression test uses virtual time and waits
  for goroutines to block, so it detects the overlap deterministically.
- Includes the configurable OAuth and web app mount paths from v2.22.0.

No breaking changes. v2.22.0's final CI exposed this pre-existing Redis bug;
v2.22.1 is the corrected release.

## v2.22.0 — 2026-10-23

- **feat(auth/oauth2, app/oidc): configurable OAuth route prefix.**
  `WithPathPrefix` mounts login, callback, logout and optional back-channel
  logout below a chosen path. Pending and retry cookies and recovery links
  use the same prefix; `app/oidc` respects it through `WithClientOption`.
  The default remains `/oauth`.
- **feat(httpx/webapp): runtime base path for an existing SPA build.**
  `WithBasePath` rewrites the index's `<base href="/">` once at startup.
  Build assets with relative URLs and strip the mount prefix before the
  handler. The rewritten index has its own ETag; precompressed assets
  remain unchanged.

No breaking changes.

## v2.21.0 — 2026-10-22

- **feat(auth/oauth2): sign-in no longer ends on "oauth2: state mismatch".**
  The CSRF state cookie is keyed by the state, so several tabs can sign in
  at once (at most five pending per browser, path `/oauth/`). A callback
  whose state is unbound, unknown or older than `WithStateTTL` exchanges no
  code: with a valid session it redirects to the return URL, otherwise it
  restarts the sign-in once with the same return URL (pending sign-ins are
  remembered an hour past `WithStateTTL` for that). Remaining failures
  render a translated page (en/de/es) with "Sign in again" instead of plain
  text; `WithErrorPageBrand` adds name, logo and accent color. State entries
  are now stored for `WithStateTTL` + 1h.

## v2.20.1 — 2026-10-22

- **fix(observability/auditlog/postgres): the search index finds `pg_trgm`
  in any schema.** Where an application created the extension `WITH SCHEMA`
  of its own, migration 20261022000003 failed with `operator class
  "gin_trgm_ops" does not exist`. It now adds the extension's schema to the
  search_path for the index build and resets it afterwards.

## v2.20.0 — 2026-10-22

- **fix(observability/auditlog/postgres): the search migration no longer
  stalls appends.** 20261022000001 now only adds `search_text` (no table
  rewrite); 20261022000002 fills existing rows in committed batches of 5000;
  20261022000003 runs outside a transaction and builds the trigram index with
  `CREATE INDEX CONCURRENTLY`. Databases that applied the v2.19.0 migration
  run the two new steps as no-ops. **Privilege:** 20261022000003 creates
  `pg_trgm` if missing, which needs CREATE on the database; for a migrating
  role without it, have the database owner run `CREATE EXTENSION pg_trgm`
  first. An interrupted concurrent build leaves an INVALID
  `idx_audit_log_events_search`: drop it and migrate again.
- **fix(observability/auditlog): `search_text` is checked by
  `VerifyChain`.** The Postgres `RangeChain` compares each row's
  `search_text` with the event's content (`auditlog.SearchTextConsistent`:
  the same lines in any order, numbers compared by exact decimal value) and returns `ErrChainBroken`
  for a row edited to hide from search.
- **fix(httpx/webapp): no dotfiles, no sniffing, no app shell for file
  paths.** Files under dot-named segments (`.env`, `.git/`) are not served,
  except `.well-known/` and paths allowed with the new `WithDotPaths`. A file
  whose extension has no known type is sent as `application/octet-stream`.
  A path that names a file (extension in the last segment or a dot segment)
  and is not in the build answers 404 instead of `index.html`.
- **docs(app): the public listener's IPv6 default** (since v2.16.2) needs
  ip6tables rules where hosts filter IPv4 with iptables.

## v2.19.0 — 2026-10-22

- **feat(observability/auditlog): free-text search.** `Filter.Search` keeps
  events whose actor, action, resource or metadata values (not keys) contain
  the term, ignoring case; `auditlog.SearchText` and `MatchesSearch` define
  the match for every store. `Logger.List` rejects terms over
  `MaxSearchBytes` (256) with `ErrSearchTooLong`. Keyset paging is unchanged:
  the term is one more condition beside the cursor.
- **feat(observability/auditlog/postgres): `search_text` with a trigram
  index.** Migration 20261022000001 creates `pg_trgm` if missing (a trusted
  extension: the migrating role needs CREATE on the database, or the
  extension must already be on the search_path), adds `search_text`, fills it
  for existing rows and indexes it with GIN `gin_trgm_ops`; `Query` matches
  it with `ILIKE`. The store writes the column on append, so apply the
  migration before deploying this version. `search_text` is derived for
  search and not part of the HMAC chain.

## v2.18.0 — 2026-10-21

- **feat(httpx/webapp): serve a built single-page web app.** `webapp.New`
  serves an `fs.FS` (usually `go:embed`): files by path and `index.html` for
  every other path; precompressed `.br`/`.gz` siblings by `Accept-Encoding`
  (br wins a tie) with `Content-Encoding` and `Vary`; a strong ETag per
  coding; `WithImmutable` prefixes cached for a year, where a missing file is
  404 instead of the app. GET and HEAD only.
- **feat(httpx/stack): `WithStaticPaths`.** GET and HEAD requests under the
  named path prefixes skip the timeout middleware, so large built files
  stream instead of going through its 1 MiB buffer (which answers 500 above
  it).
- **fix(httpx/compress): equal weights pick the registered encoder.** Among
  codings the client accepts with the same q, the encoder registered first
  wins, as `WithEncoder` documents; before, the client's order did, so
  `gzip, deflate, br` got gzip with brotli registered first. The negotiation
  moved to `httpx/internal/acceptencoding`, shared with `webapp`.

## v2.17.0 — 2026-10-21

- **feat(data/queue/riverqueue): scheduled jobs and a pending check.**
  `Publisher.EnqueueAt` and `EnqueueTxAt` insert a job that runs no earlier
  than the given time (River `ScheduledAt`), inside the caller's
  transaction for the Tx variant; dedupe by `Message.ID` covers scheduled
  jobs. `Publisher.Pending` and `PendingTx` report whether a job with a
  message ID still waits, is scheduled, runs or retries, so a caller can find
  work River discarded and enqueue it again.

## v2.16.3 — 2026-10-21

- **fix(httpx/timeout): a response replaced by 500 for exceeding the
  buffer is logged.** The timeout middleware answers 500 when a handler's
  response is larger than its buffer (1 MiB unless `WithMaxBufferSize`); it
  now logs that at error level with the limit, on the configured logger or
  `slog.Default`. Before, the 500 carried no cause in the logs.
- **build: Go 1.27.3** (GO-2026-6809, crypto/x509 distrusts compromised
  intermediates).
- **deps: github.com/rabbitmq/amqp091-go v1.14.0** (GO-2026-6700, frame
  limit before negotiation) in `app/amqp`, `infra/messaging/amqpbackend` and
  the test kits.

## v2.16.2 — 2026-10-21

- **fix(app): the public listener defaults to every interface with IPv6 and
  IPv4.** `SERVER_HOST` defaults to empty (`:PORT`, one dual-stack socket)
  instead of `0.0.0.0`. `ServerConfig.Addr` and `InternalConfig.Addr`
  bracket IPv6 literals (`::1` gives `[::1]:PORT`; bracketed hosts are taken
  as is); before, `SERVER_HOST=::1` produced an address that did not parse.

## v2.16.1 — 2026-10-21

- **fix(httpx, app/http): `WithReloadingTLS` no longer panics in the default
  HTTP client module.** The kit transport accepted no `InsecureSkipVerify`,
  also not the reloading client config from `netutil.ReloadingClientTLS`,
  which verifies chain and hostname against the live CA pool in
  `VerifyConnection`. Kit HTTP clients now accept that form, like the NATS
  and AMQP backends; `InsecureSkipVerify` without `VerifyConnection` still
  panics.

## v2.16.0 — 2026-10-19

- **feat(auth/oauth2): `WithSignInHook` and `Session.Attributes`.** An
  application resolves the person in its own directory once per sign-in with
  the fresh, verified ID token and keeps the result on the session; the hook
  can refuse the sign-in (`ErrSignInRefused`, 403). The memory and Redis
  session stores keep the attributes.
- **feat(app/oidc): `SessionAttributes`.** Reads the attributes of the
  request's session in handlers, like `SessionClaims`.

## v2.15.0 — 2026-10-19

- **feat(httpx/middleware/stack): `WithTrustedProxies`.** The access log
  records the client from X-Forwarded-For when the request comes from a
  trusted reverse proxy, instead of logging the proxy for every request.

## v2.14.0 — 2026-10-19

- **feat(httpx/middleware/stack): `WithLogAttrs`.** Adds per-request
  attributes to the access log and to the request logger, for example the id
  of the API key a request authenticated with.

## v2.13.1 — 2026-10-19

- **fix(security/netutil): `WithAllowedNetworks` accepts the IPv6 loopback**
  (`::1/128`); it lies inside the deprecated IPv4-compatible range but carries
  no IPv4 address.

## v2.13.0 — 2026-10-19

Not published as module tags: these changes first shipped in v2.13.1.

- **feat(infra/sqldb/pgx): `Config.PrepareConn`.** Runs whenever a connection
  is taken from the pool, with the caller's context, so per-request session
  state such as the tenant read by row-level security policies is set on
  every checkout without touching call sites.

## v2.12.1 — 2026-10-19

- **fix(security/netutil): narrower `WithAllowedNetworks`.** IPv6 networks
  must be /48 or narrower, and ranges that carry IPv4 addresses
  (IPv4-mapped and -compatible, NAT64, Teredo, 6to4) are refused; in v2.12.0
  a wide IPv6 network could reach arbitrary IPv4 hosts through them. Do not
  use `WithAllowedNetworks` from v2.12.0.

## v2.12.0 — 2026-10-19

- **feat(security/netutil): `WithAllowedNetworks`.** The SSRF guard can allow
  private or reserved addresses inside named networks (no wider than /8 or
  /16) while every other private range stays blocked; the narrow alternative
  to `WithAllowPrivateIPs` for internal targets such as an on-premise SIEM.

## v2.11.0 — 2026-10-19

- **feat(observability/auditlog): `Logger.Tail` for log shipping.** Reads
  events in append (chain) order after a [`Position`], optionally for one
  tenant, and returns the position of the last event, so a shipper can
  forward every event exactly once and resume after a crash. Implemented by
  the memory and Postgres stores (`seq` column); other stores return
  `ErrTailUnsupported`.

## v2.10.1 — 2026-10-19

- **feat(httpx/middleware/stack): `WithWebSocketPaths`.** The stack wraps
  every route in the buffering timeout middleware, so a WebSocket handler
  behind it (realtime/centrifuge) answered 500 because the connection could
  not be hijacked. WebSocket upgrades on the named exact paths now bypass
  the timeout; upgrades elsewhere and plain requests on those paths keep it.

## v2.10.0 — 2026-10-19

Supersedes the v2.9.0 tags of `security`, `realtime/centrifuge`, `infra`,
`httpx` and `infra/outbox/postgres`. Those tags were created from branches
that were never merged into `main`; do not depend on v2.9.0. All changes
are additive except the timeout overflow fix.

- **fix(observability/auditlog/postgres): append-only roles.** Appends and
  retention serialise on the chain advisory lock only; the tail read no longer
  uses `SELECT FOR UPDATE`, so the table can be granted to application roles
  as INSERT/SELECT. Retention now runs inside that lock as well.
- **fix(observability/auditlog/postgres): verify events with JSON metadata.**
  The store keeps the exact signed metadata bytes in a new `signed_metadata`
  column (migration 20261019000001) and returns them for verification and
  queries, because JSONB normalizes formatting and numbers. Previously the
  first event carrying metadata failed verification. New events are signed
  with `FormatExactMetadata`, which binds the exact metadata bytes and the
  format version into the HMAC, so moving a new event onto the legacy
  encoding is detected. Rows from before the migration verify as before.
- **fix(app/tracing, observability): OpenTelemetry OTLP exporters v1.45.0**
  (GO-2026-6505).
- **test(infra/storage/storagetest): MinIO conformance tests are opt-in.**
  The pinned MinIO images are no longer published, so they run only with
  `-tags "integration minio"` against an image you provide.
- **feat(security/jwtutil): `SigningProvider.PublicJWKS()`.** Exports the
  current public signing key as a JWKS document with the kid that `Sign`
  stamps, for in-process verifiers or a JWKS endpoint.
- **feat(infra/outbox): `Relay.Wake()`.** Nonblocking, coalescing poll hint
  for use after commit or from a LISTEN/NOTIFY listener. Periodic polling
  stays authoritative.
- **feat(infra/outbox/postgres): `NewWithOptions` + `WithClaimRoutes`.**
  Restricts claiming, pending counts, stale recovery and retention to exact
  (topic, routing key, message type, schema version) tuples. `New` is
  unchanged and still claims everything.
- **feat(security/jwtutil): `WithSigningStringClaims` +
  `SigningProvider.SignWithStringClaims`.** Issuer-side counterpart of
  `WithStringClaims`: a bounded allowlist of extra string claims. `Sign` and
  `SignContext` are unchanged.
- **feat(realtime/centrifuge): lifecycle hooks and limits.**
  `WithVerifiedConnectPolicy`, `WithVerifiedRefreshPolicy` (client-side
  refresh with re-verification), `WithConnectObserver`,
  `WithDisconnectObserver`, `WithSubscriptionReadyObserver`,
  `WithPublicationWritePolicy`, `WithClientQueueMaxSize`,
  `WithClientChannelLimit`, `WithMaxMessagesInFrame`, `Node.Ready`.
  `github.com/centrifugal/protocol` becomes a direct dependency.
- **feat(httpx): native HTTP/2 configuration.** `NewServer` sets
  `http.Server.HTTP2`/`Protocols` instead of the deprecated
  `x/net/http2.ConfigureServer`; the TLS stream and frame limits are
  unchanged and caller HTTP/2 settings are preserved.
- **fix(httpx/middleware): flush errors survive recorders.**
  `ResponseRecorder.FlushError` and `SupportsNativeFlush` let
  `http.ResponseController.Flush` report the underlying error.
- **fix(httpx/middleware/timeout): oversized buffered responses fail.**
  Behaviour change: a response over the buffer cap is now replaced by a
  JSON 500 instead of a truncated 200, even if the handler ignores
  `ErrResponseTooLarge`.
- **chore: `golang.org/x/net` v0.60.0 in httpx; workspace toolchain and CI
  `go-version` go1.27.2.** Minimum `go` directive stays 1.26.8.
- **feat(infra/sqldb/migrate): `Config.TableName`.** Selects the goose
  version table so several independently owned migration sets can share one
  database. Empty keeps `goose_db_version` (`migrate.DefaultTableName`).
  The name must be an unquoted, optionally schema-qualified identifier.
- **feat(app/postgres): `WithMigrationSet(table, fs)`.** Registers further
  migration sets, each tracked in its own version table, applied in
  registration order during `Init`. `WithMigrations` is unchanged; a table
  registered twice panics at `Module`.
- **feat(realtime/centrifuge): history recovery, shared backends, server
  publish.** `WithSubscriptionRecovery` sets native recovery/positioning per
  channel after authorization succeeded (denials and metrics unchanged).
  `WithBackend` + `RedisBackend` install a broker/presence manager in
  `Start` for multiple replicas and close it after `Stop`; non-loopback
  Redis needs TLS and a password unless `PlaintextUnsafe`. The Redis
  implementation is part of the existing centrifuge module, so no new direct
  dependency. `Node.Publish` wraps the native publish with redacted errors.
- **feat(auth/oauth2): token refresh and RP-initiated logout.**
  `WithTokenRefresh(leeway)` refreshes an expiring access token inside
  `SessionFromRequest` (single-flight per session, persisted, refreshed ID
  token verified for the same subject). A 4xx refusal or invalid ID token
  deletes the session and returns `ErrSessionNotFound`; transport/5xx
  failures keep an unexpired session. `WithRPInitiatedLogout(uri)` makes
  `POST /oauth/logout` answer 200 with `LogoutResponse{LogoutURL}` built from
  the discovered `end_session_endpoint`; without it logout stays 204.
  `Session.IDToken` records the raw verified ID token. `golang.org/x/sync`
  becomes a direct dependency.
- **feat(auth/oauth2/redis): `WithEncryption(keys...)`.** AES-256-GCM (via
  `crypto/encrypt`) for stored sessions and login state, bound to the Redis
  key; the first key encrypts, all keys decrypt. Off by default,
  recommended. Unencrypted or retired-key entries read as absent. The store
  also persists `Session.IDToken`.
- **feat(app/oidc): `SessionClaims` / `DecodeSessionClaims`.** Verified
  ID-token claims of the browser session, including object/array claims.
- **feat(security/identity): `MappingProfile.AllowMissingClaims`.** Absent
  selected claims stay empty instead of failing; malformed claims still
  fail. Default unchanged.
- **feat(app): `Builder.WithoutPublicServer()`.** Worker roles run without a
  public HTTP listener, router or public middleware; the internal
  health/readiness/metrics server, modules, background goroutines and
  runner-attached components still run. Rate-limit and public-TLS gates
  and `BaseConfig.Server` validation are skipped; `Router` and rate-limit
  modules are rejected. Default behaviour is unchanged.
- **fix(auth/oauth2): token refresh cannot undo a logout.** Refresh now
  writes through the optional `SessionUpdater.Update(ctx, id,
  expectedVersion, sess, ttl)` compare-and-set (new `Session.Version`). If
  the session was deleted or rewritten while the refresh was in flight, the
  refreshed tokens are discarded and the request is unauthenticated (a
  concurrent refresh's result is reused). `MemorySessionStore` implements it
  under its mutex, `auth/oauth2/redis` with WATCH/MULTI. Third-party stores
  without it fall back to re-checking existence before Put, which narrows
  but does not close the race.
- **feat(auth/oauth2): session security controls.** All opt-in; defaults
  unchanged.
  - `WithAbsoluteSessionLifetime(d)`: sessions end at `Session.CreatedAt+d`;
    refresh, sliding TTL and cookie expiry never go beyond it. Sessions
    without `CreatedAt` fail closed while it is set.
  - `WithIdleTimeout(d)`: sessions end after d without user-initiated
    requests. `Session.LastActivity` is written at most once per minute and
    only by compare-and-set (`NewClient` fails without a `SessionUpdater`
    store). `WithBackgroundRequest(ctx)` or the `X-Background-Request: 1`
    header (`WithBackgroundRequestHeader`) mark background traffic that
    does not extend the window.
  - `WithRefreshOutageGrace(d)`: transport/5xx refresh failures keep a
    session up to d past access-token expiry; 4xx still ends it.
  - `RefreshLocker` optional store interface + `WithRefreshLockWait(d)`:
    token refresh is serialized across replicas; a waiting replica reuses
    the other replica's tokens.
  - `WithBackChannelLogout()`: `POST /oauth/backchannel-logout` per OpenID
    Connect Back-Channel Logout 1.0 (signature, iss, aud, exp, iat window,
    jti replay, events, sid/sub, no nonce). New `SessionIndex` and
    `ReplayCache` store interfaces, `MemoryReplayCache`,
    `Client.DeleteSessionsBySubject`, `WithSessionRevocationHook`,
    `WithReplayCache`, `ErrSessionIndexUnsupported`, `Session.SID`.
  - Step-up: `Session.AMR`, `Session.AuthTime`; `/oauth/login` accepts
    allowlisted `prompt` and `max_age`, and the callback enforces max_age
    against auth_time (`ErrStaleAuthentication`, `StateEntry.MaxAge`).
- **feat(auth/oauth2/redis): session index, refresh lock, replay cache.**
  Hashed subject/sid index sets maintained with the session write,
  `TryLockRefresh` (SET NX PX, token-checked release), `Remember` (SET NX),
  and persistence of the new session fields.
- **feat(app/oidc): `WithBackChannelLogout` and `SessionAuthentication`.**
  Mounts the back-channel logout route; exposes amr/auth_time of the
  session for step-up checks.
- **feat(infra/sqldb/pgx): transaction in context.** `WithTx`,
  `TxFromContext`, `Querier` (sqlc pgx/v5 `DBTX` method set),
  `Pool.Querier(ctx)` and `Pool.InTx(ctx, fn)` (commit on nil, rollback on
  error or panic, nested calls join). `infra/outbox/postgres`
  `WithTx`/`TxFromContext`/`RequireTx` now delegate to it with the same
  context key (API unchanged), so outbox writes inside `InTx` join the
  transaction.

## v2.8.0 — 2026-09-29

Security maintenance: Go toolchain, gRPC and x/crypto, plus a localbackend
fix for Go ≥ 1.26.6. Minor release because the minimum Go version every
consumer must satisfy rises (1.26.2 → 1.26.8); no API changes. govulncheck
is clean in every workspace module.

- **fix(infra/storage/localbackend): escape detection broken on Go ≥ 1.26.6.**
  Go 1.26.6 changed how `os.Root.MkdirAll` reports a path component that is
  itself a symlink escaping the root. The rejection is now nested
  (`PathError{mkdirat, PathError{statat, "path escapes from parent"}}`), and
  `isEscapeError` only matched the outermost `PathError`. The write was
  **still refused** (os.Root held, and no bytes landed outside the root), but
  the refusal was misreported as a generic `create dirs failed` instead of the
  redacted `unsafe parent` error. As a result, `TestLocalBackend_Put/rejects_symlinked_parent`
  and both `TestTOCTOU_EscapingSymlinkComponentRefused` write cases failed on
  every patched toolchain. CI stayed green only because it ran Go 1.26.5.
  `isEscapeError` now walks the whole wrap chain. The new
  `TestIsEscapeError_ErrorShapes` pins both error shapes independently of the
  toolchain running the tests.
- **security(go): minimum Go 1.26.2 → 1.26.8 across all 111 modules;
  workspace toolchain go1.27.1; CI `go-version` 1.26.5 → 1.27.1.** govulncheck
  reported reachable standard-library advisories in every gRPC-using module:
  GO-2026-5026, -5037, -5039, -5856, -5972, -6090 and -6218 (`net/http`,
  `crypto/tls`, `net/url`, `encoding/asn1`, ...), all fixed in Go ≤ 1.26.6. The
  workspace pinned `toolchain go1.26.2` and CI ran 1.26.5, so builds, tests
  and vulncheck all ran on affected toolchains. Modules declare 1.26.8 (the
  lowest release clearing every advisory) rather than 1.27, so consumers are
  not forced onto a new major toolchain.
- **security(grpc): google.golang.org/grpc v1.83.0 → v1.83.2** in `grpcx`,
  `observability`, `app/tracing`, `app/grpc`, `crypto/envelope/gcpkms`,
  `infra/secrets/gcpsm`, `infra/leaderelection/etcd` and
  `infra/storage/gcsbackend`. Fixes GO-2026-6443 (server panic via a missing
  `:authority`/Host header; reachable from `app/grpc`) and GO-2026-6348.
  v1.83.2 is deliberately chosen over v1.84.0: the 1.84 line has no fixed
  stable release for GO-2026-6443 yet. Move to the first stable ≥ v1.85.0.
- **security(x/crypto): golang.org/x/crypto → v0.57.0** in the 30 modules that
  required an older version. Fixes GO-2026-6354 and GO-2026-6355 (fixed in
  v0.56.0), reachable from `infra/storage/sftpbackend`.
- **chore(tooling): golangci-lint v2.10.1 → v2.14.0, govulncheck v1.1.4 →
  v1.8.0.** Both older releases bundle an `x/tools` that cannot read Go 1.27
  export data (`export data version 4 is greater than maximum supported
  version 2`), so every lint run failed with typecheck errors on the new
  toolchain. v2.14.0's staticcheck flagged one new QF1001 in
  `riverqueue.validListenerSchema`; rewritten with De Morgan's law, same
  semantics (pinned by the existing `Public`/`1public` rejection cases).
  It also flagged SA1019 on `pyroscope.Config.AuthToken` (deprecated upstream
  in favour of `BasicAuthUser`/`BasicAuthPassword`). It is suppressed with a
  reason, because `observability/pyroscope.Config.AuthToken` is this kit's
  documented bearer-token API. **Follow-up:** add basic-auth fields before
  pyroscope-go removes `AuthToken`.
- **chore(riverqueue): tidy + allowlist `github.com/riverqueue/river/riverdriver`.**
  `dfe5ae9b` (listener schema) imports `riverdriver` directly but left it
  `// indirect`, so `check-tidy` failed on `main`. Tidying makes it a direct
  dependency; it is added to `docs/audit/dependency-allowlist.txt` next to the
  already-approved `river`, `riverpgxv5` and `rivertype` (same upstream
  project). **Needs reviewer sign-off per the allowlist policy.**

## v2.7.2 — 2026-09-04

Patch release for the HTTP middleware stack (module tag `httpx/v2.7.1`; no
other module changes).

- **fix(httpx/middleware/metrics).** The route-pattern slot that `CaptureRoute`
  fills for the metrics and tracing middleware was a plain string shared across
  goroutines. Under `timeout.Timeout` the inner chain runs on its own goroutine
  and the outer chain returns the moment the request context is cancelled
  (client disconnect, deadline), so `finishHTTPSpan` and the metrics `defer`
  could read the slot while `CaptureRoute` was still writing it: a data race,
  observed as a torn string read in a consumer's `-race` suite
  (sigma-tkgd `TestReplication_EndToEnd_Converges`, a replica long-poll
  cancelled at shutdown). The slot now holds the pattern behind an
  `atomic.Pointer[string]` with `set`/`get` accessors; the three call sites are
  unchanged in behaviour. No API change. Regression probe
  `TestCaptureRoute_ConcurrentOuterReadIsRaceFree` races an outer read against
  the capture 200 times and fails under `-race` on the previous code.

## v2.7.1 — 2026-08-06

Patch release for role-isolated River workers.

- **fix(riverqueue).** Add `DriverFromPoolWithListenerSchema` so workers can
  retain role-local leadership tables while subscribing to the shared
  LISTEN/NOTIFY namespace used by producers. The listener schema is an exact,
  validated unquoted PostgreSQL identifier and does not change executor,
  migration, or leadership schema selection.

## v2.7.0 — 2026-08-03

Object-storage exact-generation release (coordination tag `release/v2.7.0`).
Additive only; no v2 API or behavior changes for existing callers.

- **feat(storage).** Add paged exact-generation enumeration
  (`ExactVersionPageLister`, `ExactVersionCursor`, `ExactVersionPage`) as the
  recovery and export complement to the bounded legal-erasure listers. Cursors
  are opaque and bind key plus generation; delete markers and tombstones count
  against the page limit, and backends fail closed when a provider reports
  truncation without an advancing cursor. Implemented for the memory, local,
  and S3 backends and forwarded through the retry, circuit-breaker, and
  encryption decorators.
- **feat(storage).** Add `versionrelocation`, an opt-in decorator that resolves
  historical exact-generation identities to their current physical generation
  through a caller-owned resolver. Unversioned operations and physical
  enumeration remain unchanged; resolvers may move a generation but never
  rewrite an object key.
- **fix(storage/s3).** Use `WhenRequired` response checksum validation for
  explicitly configured S3-compatible endpoints, which commonly omit optional
  response checksum headers and otherwise produced one SDK warning per
  successful `GetObject`. Native AWS keeps its SDK/operator-selected policy.
- **chore(deps).** Refresh every direct external dependency to its latest
  minor/patch release, including the AWS SDK, smithy-go, gRPC, Prometheus
  client, jwx, goose, River, Kubernetes client, and the Google Cloud SDKs.

## v2.6.0 — 2026-07-22

Platform-foundations release (coordination tag `release/v2.6.0`).

- **feat(identity).** Add a canonical authenticated principal and consistent
  HTTP/gRPC, authorization, and audit-actor projection.
- **feat(auth).** Add standards-based OIDC relying-party wiring, hardened
  OAuth2 browser-flow state storage, and client-credentials lifecycle support.
- **feat(contracts).** Add versioned contract artifacts, compatibility checks,
  CI validation, and generated-service contract scaffolding.
- **feat(messaging).** Add a durable PostgreSQL transactional inbox paired
  with outbox schema-version handling and Docker-backed recovery coverage.
- **feat(tooling).** Add production scaffolding, contract and OIDC doctor
  rules, catalog reporting, ADRs, and release verification guidance.

## v2.5.1 — 2026-07-22

Patch release for S3-compatible object storage.

- **fix(storage/s3).** Keep large `PutObject` requests compatible with custom
  endpoints that reject optional AWS chunked checksums, while preserving the
  SDK/operator request and response checksum policies for native AWS S3.

## v2.5.0 — 2026-07-21

Repository-wide review-remediation and hardening release (coordination tag
`release/v2.5.0`). This release contains intentional v2 API and behavior
changes; downstreams should review the affected package documentation before
upgrading.

- **security and transport.** Harden JWT issuer/audience policy, HTTP and gRPC
  service identity and entitlement propagation, secret handling, KMS adapters,
  webhook SSRF protection, websocket liveness, and fail-closed middleware.
- **data and messaging.** Make tenant idempotency keys unforgeable, require
  atomic tenant approval mutations, correct budget refund windows, reject
  unknown message schemas by default, and return lifecycle errors from queue
  and stream consumers.
- **runtime and infrastructure.** Harden claim leases, leader callback drains,
  SQL pools, Redis locks, secrets caches, storage bounds, journal safety, saga
  recovery, retry redaction, audit chains, and readiness caching.
- **API cleanup.** Unify the redislock option export surface, make package-level
  websocket handling track connections by default, and retire dead storage
  capability APIs.
- **release engineering.** Synchronize all 107 workspace modules after the
  upstream dependency bump, enforce tidy-command failures, standardize Go
  1.26.5, and make the Redis queue double-process guard deterministic.
- **documentation.** Close completed review/backlog trackers while retaining
  durable operational runbooks and dashboard guidance.

## v2.4.0 — 2026-07-18

Additive storage and portability-fix release (coordination tag
`release/v2.4.0`). No breaking changes.

- **feat(storage).** Add portable, checksummed S3 multipart uploads with
  bounded part spooling, idempotent complete/abort, stale-upload pagination,
  retry/circuit-breaker capability preservation, and Docker MinIO plus
  opt-in AWS conformance tests.
- **ci.** Run release, CI, dashboard, and supply-chain workflows on the patched
  Go 1.26.5 toolchain.
- **fix(approval/postgres).** Normalize decision timestamps to PostgreSQL's
  microsecond precision before returning them, so idempotent reads reproduce
  the original decision exactly.
- **fix(auditlog).** Normalize event timestamps before chain signing so the
  PostgreSQL adapter can verify HMAC chains after a timestamp round trip.

## v2.3.1 — 2026-06-28

Patch release (coordination tag `release/v2.3.1`).

- **fix(auth).** Remove `looksLikePrefixedMachineToken` session skip heuristic that
  falsely rejected one-dot session bearer tokens with `usr_` prefixes or
  base64url underscores. Machine credentials still fall through via wire-shape
  (no dot) and prefix-specific chain strategies.

## v2.3.0 — 2026-06-28

Additive feature release across the `/v2` module set (coordination tag
`release/v2.3.0`). No breaking changes.

- **feat(auth).** Subject/Actor identity split for HTTP and gRPC; shared
  `security/identity` package; JWT service-actor mapping; gRPC metadata
  propagation; `FormatActorFromContext`; kit-doctor drift rule + autofix.
- **feat(auth).** OAuth access-token authenticator; unbound scoped API keys;
  `jwtutil.NormalizeSubjectID` for prefixed subject wire forms.

## v2.1.0 — 2026-06-10

Additive feature + fix release across the `/v2` module set (coordination tag
`release/v2.1.0`).

- **feat(apikey).** External / customer-facing API key support (issuance,
  hashing, lookup) with the `data/apikey/postgres` store and `app/apikey`
  Builder wiring.
- **fix(saga).** `runtime/saga` durable executor now resumes in-flight sagas
  concurrently with a bounded worker pool instead of serially.
- **chore(deps).** Workspace-wide minor/patch dependency bumps via Dependabot.

## v2.0.3 — 2026-06-08

Per-module patch. The `runtime` module is tagged at `runtime/v2.0.3` carrying
the saga concurrency fix ahead of the coordinated `v2.1.0` cut; not all modules
ship a `v2.0.3` tag.

## v2.0.2 — 2026-05-28

Patch release (coordination tag `release/v2.0.2`).

- **fix(resilience/bulkhead).** Decrement the in-flight counter before
  releasing the semaphore so concurrency accounting stays correct under load.
- **fix(data/cache).** `Delete` now calls `Wait()` like `Set` to drain the
  Ristretto buffer, so deletes are observable immediately.
- **chore(deps).** `golang.org/x/crypto` and `go-jose/v4` bumps; Dependabot
  enabled for version + security updates.
- **ci.** Dropped the CycloneDX SBOM workflow and `SUPPLY_CHAIN.md`; added a Go
  build cache.

## v2.0.1 — 2026-05-28

Release-engineering patch (coordination tag `release/v2.0.1`); no functional
code changes.

- Fixed stale `go.mod` pseudo-version pins so dependent modules resolve the
  versioned tags directly.
- Added a `check-tidy` gate to catch stale `go.mod` require lines.
- Allowlisted `go-jose/v4` (auth/oauth2 tests) and `gcpsm` / `gcpkms` for the
  `google.golang.org/api` boundary.

## v2.0.0 — 2026-05-12

The agentic-AI service backend release. Every `go.work` module is tagged at
`/v2` using Go semantic import versioning. Public API breaks vs. v1.x are
intentional; the migration is in `docs/ai/adoption.md`, "Upgrading from
v1.x".

### Themes

- **Multi-tenant substrate.** Tenant-aware cache, idempotency, rate-limiter,
  and label-cardinality guard land as first-class primitives.
- **Cost and audit.** Per-tenant cost budgets (memory + Redis backends, inbound
  middleware, outbound `RoundTripper`), append-only signed action log, and an
  approval workflow.
- **MCP helpers.** Typed handlers as JSON-RPC tools with schema
  auto-generation; reuse the kit's full middleware stack.
- **Supply-chain hardening.** `govulncheck` + `osv-scanner`
  CI, direct dependency allowlist, heavy-SDK boundary gate, and threat
  model in `docs/audit/`. See
  [`docs/audit/THREAT_MODEL.md`](docs/audit/THREAT_MODEL.md).
- **Operational primitives.** RED metrics, Grafana dashboards (HTTP, gRPC, DB,
  Redis, Outbox, AMQP, rate-limit, storage), runbooks, `promtool` CI, and an
  operational-readiness coverage gate for every workspace module.
- **Crypto.** AWS KMS, Azure Key Vault, GCP KMS, and HashiCorp Vault Transit
  envelope-KEK adapters; PASETO; Argon2id password hashing; field encryption.
- **Credential rotation.** Provider-backed rotation hooks across pgx, Redis,
  AMQP, NATS, S3, Azure Blob, GCS, SFTP, CSRF, and signed HTTP requests, with
  bounded provider contexts where the kit owns startup/reconnect calls.
- **Builder integrations.** Golden-path `app.Builder` exposes every new
  primitive without per-service middleware wiring.
- **Breaking changes.** Background components are one-shot; manual lifecycle
  HTTP servers reject zero-value `http.Server`; Redis health checks are
  critical by default; ASVS registries / RED-metric default buckets / retry
  default policies are now accessors; CORS requires explicit origins; auth
  middleware fails closed; development-mode escape hatches removed.

### Release engineering

- License finalized as **Apache 2.0**; `SECURITY.md` published at the repo
  root with the coordinated-disclosure policy.
- Release-candidate hardening: clarified release provenance, removed
  placeholder cryptographic material, added CODEOWNERS coverage for
  security-sensitive audit/release/workflow files, and trimmed completed
  audit artifacts from package docs.

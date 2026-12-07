# AGENTS.md — `realtime/centrifuge`

## When to use this package

- The service needs browser-facing real-time pub/sub with channels, presence, and message history.
- Clients can adopt the centrifuge JS / mobile SDK (centrifuge owns the wire protocol; native `WebSocket` is not enough).
- The service is OK with the centrifuge framework's opinions (channel naming, subscription model, history/presence schemas).

## When to use something else

- **Raw bidirectional WebSocket where the browser uses native `new WebSocket(...)`:** `httpx/websocket` — centrifuge would force the JS SDK on the client side.
- **Backend-to-backend pub/sub (no browser):** `infra/messaging/*` (AMQP / Kafka / NATS / Redis) — heavier on broker discipline, lighter on real-time semantics.
- **Server-sent events (one-way streaming):** stdlib `http.Flusher` with `httpx/middleware` is simpler; centrifuge is overkill.
- **Non-browser peers (Go CLI tools, server-to-server WS):** `httpx/websocket` — the Go centrifuge client exists but pulls a heavier dep closure.

## Key APIs

- `NewNode(opts...)` — constructs the kit-wrapped node. Implements `lifecycle.Component` so it composes with `lifecycle.Runner` alongside the HTTP server.
- `WithJWTAuth(*jwtutil.Provider)` — installs the connect-time bearer-token verification callback.
- `NewConnectionTokens(ctx, TokenConfig)` — the signer of a service's connection tokens and the verifier `WithJWTAuth` takes, from one PEM key, issuer, audience and claim set.
- `WithSubscribeAuthorizer` / `WithPublishAuthorizer` — channel-level authz (fail-closed without them). Prefer these over touching the underlying node.
- `WithVerifiedConnectPolicy` / `WithVerifiedRefreshPolicy` — additive session/resource policy after JWT verification; refresh requires the same subject. Without a refresh policy a connection closes at token expiry. An expired token gets token expired (109), on which SDKs fetch a new one; other token failures are terminal. Policy expiry can tighten token expiry, not extend it. Preserve incoming context/cancellation. A policy or authorizer error is a terminal permission denied; wrap `ErrUnavailable` around one that is no refusal (a store that did not answer), so the client gets the temporary internal error (100) and tries again.
- `WithConnectObserver` / `WithDisconnectObserver` — observe accepted client lifecycle through `Connection` (ID/UserID/Context/Send/Disconnect), which exposes no callback replacement methods. Application policy and current-scope checks still precede private sends.
- `WithOpenChannelsUnsafe` — deliberate allow-all for demos; name is grep-able like `httpx/websocket.WithAnyOriginUnsafe`.
- `WithChannelClassifier(fn)` — REQUIRED for production. Maps each channel to a short bounded set of class strings ("user", "room", "system"). Without it, the default classifier returns "default" for everything — no observability.
- `WithSubscriptionRecovery(fn)` — per-channel history recovery/positioning, applied after authorization succeeds. Publish with `cfg.WithHistory` (`Node.Publish`) so there is history to recover.
- `WithBackend(factory)` / `RedisBackend(cfg)` — shared broker + presence manager for multiple replicas, built in `Start`, closed after `Stop`. Non-loopback Redis needs TLS + password unless `WithoutTLS`.
- `Node.WebsocketHandler()` — returns `http.Handler` to mount at the centrifuge client's expected path (`/connection/websocket`). `WithAllowedOrigins(origins...)` sets the exact origins its upgrade accepts (default: Origin must match the request Host, which a reverse proxy breaks).
- `ConnectionPolicyReply.Subscriptions` — channels the server subscribes a connection to as it connects (a personal channel, the channels of large audiences); no authorizer is asked and the client makes no subscribe call.
- `Node.Subscribe` / `Node.Unsubscribe` / `Node.UnsubscribeAll`, `Connection.Subscribe` / `Unsubscribe` / `Channels` — change the subscriptions of open connections. The `Node` ones travel on the unacknowledged control channel: a hint, converged by the connect and refresh policies.
- `Node.PublishMany(ctx, channels, data)` — one payload to many channels with bounded concurrency; returns the channels that failed.
- `WithConnectRate(perSecond, burst)` — admits new connections on this node at a bounded rate and refuses the rest with too many requests (111), a temporary error on which SDKs reconnect after their backoff, so a deploy or an outage becomes a stream of reconnects. The check runs after the token is verified and before the connect policy: a client without a valid token spends no admission, and a refused one costs no policy call. An idle node holds at most `burst` admissions.
- `WithConnectRatePerUser(perSecond, burst)` — a bucket per subject (the token's `sub`) before `WithConnectRate`'s bucket for everyone, so one account or one reused token cannot take the admissions others need; refused with the same temporary 111. At most 100,000 subjects are kept in memory, swept.
- `Node.Drain(ctx, period)` — before `Stop`: stops admitting and ends the node's connections spread evenly over the period with the shutdown disconnect (3001), so they reconnect to other replicas as a stream; what is left when ctx ends goes at once.
- `NewCoalescer(publish, interval)` — at most one message per channel and interval, the latest: the first at once, what follows at the interval's end. For hints about how something stands now (a position, a counter) on a channel with a large audience; a waiting message is lost with the process, so `Close` on shutdown. Publishes of one channel never overlap or overtake each other.
- `WithChannelHistory(fn)` — broker history per channel for every server-side publish, so `WithSubscriptionRecovery` has something to recover.
- `WithClientSubscriptionLimit(n)` — bounds client-side subscriptions apart from the server's; keep `WithClientChannelLimit` above both together.
- `Node.Underlying()` — escape hatch for RPC handlers and history queries. DO NOT replace `OnConnecting` or `OnConnect`; channel authz is configured via the kit authorizer options.

## Common mistakes

- **Skipping `WithJWTAuth` on a public-facing node** — connections will be anonymous. The kit allows it (some services genuinely want unauthenticated channels) but the omission is a security decision that needs to be deliberate.
- **Skipping channel authorizers** — every client subscribe/publish is denied by default. Wire `WithSubscribeAuthorizer`/`WithPublishAuthorizer`, or intentionally opt into `WithOpenChannelsUnsafe` for public demos only.
- **`ChannelClassifier` that returns the raw channel name** — explodes Prometheus cardinality. The kit's `safeClass` helper validates against `promutil.ValidateStaticLabelValue` and falls back to `OpaqueLabelValue` if the classifier misbehaves, but a classifier returning 1000+ distinct values still hurts query performance.
- **One client subscription per conversation, room or document a user is in** — every connect repeats them all and each asks the authorizer. Subscribe the connection to one personal channel on the server side and publish to recipients with `PublishMany`; use a channel per audience only for large audiences.
- **Relying on `Node.Subscribe`/`Unsubscribe` alone for access** — they are hints on the control channel. Decide who receives where you publish or authorize, and let the connect and refresh policies converge subscriptions.
- **Calling `Stop` without prior `Start`** — previous bug, fixed: `Stop` is now a safe no-op when `Start` was never reached. `lifecycle.Runner` cleanup paths can call it freely.
- **Replacing `Node.Underlying().OnConnecting` / `OnConnect` with custom logic** — bypasses the kit's JWT auth chain and channel authz/metrics. Always use kit options rather than replace.

## Observability

- Metrics: `realtime_centrifuge_connects_total{outcome}` (accepted, rejected, refused: not admitted now, error), `realtime_centrifuge_disconnects_total{reason}`, `realtime_centrifuge_subscribes_total{class}`, `realtime_centrifuge_publishes_total{class}`.
- centrifuge's internal metrics are NOT auto-registered; register them via `node.Underlying().GetMetrics(...)` if needed.

## Wire-protocol caveat

Centrifuge owns the on-wire protocol. Browser clients MUST use a centrifuge SDK. If your app ships a small browser bundle that opens `new WebSocket(...)` and sends raw JSON, use `httpx/websocket` instead — the centrifuge JS SDK is a non-trivial dep on the client.

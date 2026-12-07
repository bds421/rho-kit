# Centrifuge application policy and lifecycle

Use realtime/centrifuge/v2 with the official Centrifuge client SDK. The framework
owns the wire protocol. Configure WithJWTAuth, bounded channel classification and
application channel authorizers. Default subscriptions/publication remain denied.
Mount through a WebSocket-compatible HTTP stack; buffering/ordinary request timeout
wrappers require a qualified bypass.

The WebSocket upgrade checks the Origin header. Without an option it must name the
request's Host (Centrifuge's default), which fails behind a reverse proxy that
forwards another Host. `WithAllowedOrigins("https://app.example.com", ...)` names
the accepted origins instead: exact `scheme://host[:port]` matches, case-insensitive,
a default port (443, 80) the same as none;
an upgrade without Origin or with `null` is refused; an invalid entry or an empty
list panics at construction.

WithVerifiedConnectPolicy runs after mandatory JWT verification and a nonempty
subject. It receives the ConnectEvent plus a value copy of verified jwtutil.Claims.
Configure jwtutil.WithStringClaims for application claims such as a session ID.
Recheck current session/account/resource authority and bind application connect data
to the verified session; connect data never verifies identity itself.

ConnectionPolicyReply.Context must derive from the incoming context, retaining
request metadata/cancellation. ExpireAt zero retains JWT expiry; a positive value
may tighten but not extend it. Parent/policy context deadlines also cap expiry;
cancelled/expired decisions fail closed. Info may be exposed through presence:
do not place credentials or private session data there.

WithVerifiedRefreshPolicy enables SDK client-side token refresh. Every refresh
verifies a fresh JWT and requires the same subject before application policy.
Recheck session/resource/permission state; reject stale/revoked bindings. Context
is not replaced on refresh. Expiry/cancellation bounds still apply. Without this
option the node closes a connection when its token expires (DisconnectExpired)
and the SDK reconnects; pass it whenever tokens are short-lived. A validly signed
but expired token gets token expired (code 109): on connect ErrorTokenExpired, on
refresh the same code marked temporary, and the SDK fetches a new token through
getToken and retries. Other invalid tokens get the terminal DisconnectInvalidToken,
unavailable key sets the temporary DisconnectServerError; raw callback errors are
not returned to clients.

A policy or authorizer error is a terminal permission denied, which SDKs never
retry. One that is no refusal (a store or service that did not answer) wraps
ErrUnavailable: fmt.Errorf("%w: %w", centrifuge.ErrUnavailable, err). The client
then gets the temporary internal error (100) and reconnects, refreshes or
subscribes again after its backoff, so one failed lookup does not end its realtime.

WithConnectObserver/WithDisconnectObserver run after kit authz/metrics wiring.
Their Connection view exposes ID/UserID/Context/Send/Disconnect, no callback
replacement methods. Callbacks must be concurrency-safe. Register/revoke clients
without replacing OnConnecting/OnConnect/OnSubscribe/OnPublish/OnRefresh. Check
current resource/recipient/feature authority before private sends. Send success
queues a framework push, not proof of browser receipt.

Durable recovery/private projection remain application/backend choices. Hooks do
not create a new broker or durable authorization. Contained native WebSocket tests
cover signed connect, identity preservation, default channel denial, valid refresh,
subject-change rejection, invalid JWT, expired tokens on connect and refresh and
expiry/context bounds.

`WithSubscriptionReadyObserver` observes a completed native subscribe callback
only when the channel is installed and the connection context is live. A native
ready signal alone is insufficient: upstream also closes it on failures. Denied,
duplicate and channel-limit failures do not start an application stream. The
observer must return promptly; launch application work with connection cancellation.
This is server installation, not acknowledgement that a browser received a reply.

`WithPublicationWritePolicy` gates native publication frames immediately before
transport writing. Its callback is `func(Connection, PublicationWriteEvent) bool`.
The event has `Channel`, `Data`, `FrameType`, `Protocol` and `Unidirectional`.
Native `Data` is exactly one bare encoded `protocol.Reply` for bidirectional
transports or `protocol.Push` for unidirectional transports, without WebSocket
framing or a protobuf length prefix. Protocol/direction come from the transport,
not byte guessing. Decode protobuf with the generated message's `UnmarshalVT`;
the length-prefixed `NewProtobufReplyDecoder` is not suitable for these bytes.

Data is read-only and borrowed for the synchronous callback only. Do not mutate,
retain or pass it to another goroutine; clone for an owned lifetime. Encodings may
be shared across clients. Go does not enforce this immutability contract. The
wrapper does not add metadata to client-visible publication Tags or Info.

The wrapper checks current subscription, connection context and shutdown both
before and after policy. Native close unsubscribes before acquiring its writer
lock for flushing; the subscription guard refuses all remaining publications
without another authority call. Native close releases its channel mutex before
writer flushing, so the guard can read subscription state without a lock
inversion. Refusal never synchronously closes from the writer. A false decision
or failed guard permanently latches
refusal and requests an asynchronous Slow disconnect (the upstream no-flush path).
Later improved rights or token refresh cannot revive queued frames. Control
replies are unchanged. `Connection.Send` and publications embedded in native
history/recovery replies are outside this publication-frame gate; do not enable
those paths for private data without their own current-authority policy.
Callbacks must be concurrency-safe, bounded, and must not synchronously disconnect
or stop the node from inside the writer. Applications remain responsible for
current authority and conservative admission/deadline bounds. There is a gap
between this callback and actual network writing: it does not establish network
completion, browser observation, or a hard guarantee that no bytes cross a deadline.
It cannot implement per-resource expiry without an application-owned decision.

`WithClientQueueMaxSize` bounds native queued bytes, `WithClientChannelLimit`
bounds client subscriptions, and `WithMaxMessagesInFrame` sets native aggregation.
All require positive values. Without a publication policy, omission preserves
upstream defaults. Setting aggregation to one does not bound queued message count.
With a publication policy,
omitted aggregation becomes one and explicit values above one fail construction:
an earlier allowed item must not wait behind later policy calls in a bulk write.
Native close flushing may still use WriteMany regardless of that limit; the
subscription guard above rejects its pending publications. These options neither
replace the writer nor introduce a parallel protocol/queue. Applications must
separately bound their own admission.

`Node.Ready` is true after native Run succeeds through Node.Start, while Start's
context is active and Stop has not begun. Calling Underlying.Run directly does
not set it. It establishes no provider/session authority. Lifecycle tests exercise
actual Start/cancellation; native-client tests exercise subscription failures and
publication encoding and metadata for JSON/protobuf, bidirectional/unidirectional
transports, refusal with queued frames, PermissionDenied/Shutdown close flushing,
and close/unsubscribe/cancellation/Node.Stop while a policy call is pending.
These are real native client/queue fixtures, not a replacement writer or provider
qualification.

Upstream v0.38 retains the queue-item channel only when its namespace metric
callback is configured. Enabling the publication policy supplies a fixed default
namespace label and disables namespace caching, so channel names reach the gate
without becoming metric labels or cached metric keys. Omitted policy retains
upstream metric configuration. No protocol bytes are decoded to recover channels.

## History recovery and multiple replicas

`WithSubscriptionRecovery(func(channel string) SubscriptionRecovery)` sets native
`EnableRecovery`/`EnablePositioning`/`RecoveryMode` on the subscribe reply. It runs
only after channel authorization succeeded; denied subscriptions never reach it
and metrics are unchanged. Recovery needs broker history: `WithChannelHistory(func(channel string) ChannelHistory)`
keeps it by channel for every server-side publish, and `cfg.WithHistory(size, ttl)`
on one call overrides it (`Node.Publish` is a thin redacted wrapper over the
native publish; it bypasses `WithPublishAuthorizer`, which governs client
publishes). Recovered publications are part of the subscribe reply and are not
seen by `WithPublicationWritePolicy`.

`WithBackend(BackendFactory)` installs a broker and/or presence manager before
native Run, inside `Node.Start`; `Backend.Close` runs after shutdown or a failed
Run. `RedisBackend(RedisBackendConfig{Shards, Prefix, PresenceTTL})` uses the
native Redis broker and presence manager from the centrifuge module itself (no
extra direct dependency). Non-loopback shards need TLS and a password unless
`WithoutTLS` is set. Give each application its own `Prefix` on a shared Redis.

```go
node, err := centrifuge.NewNode(
    centrifuge.WithJWTAuth(provider),
    centrifuge.WithSubscribeAuthorizer(authorize),
    centrifuge.WithSubscriptionRecovery(func(string) centrifuge.SubscriptionRecovery {
        return centrifuge.SubscriptionRecovery{Recovery: true}
    }),
    centrifuge.WithBackend(centrifuge.RedisBackend(centrifuge.RedisBackendConfig{
        Shards: []cfg.RedisShardConfig{{Address: addr, TLSConfig: tlsCfg, Password: pw}},
        Prefix: "my-service",
    })),
)
_, err = node.Publish("orders:42", payload, cfg.WithHistory(100, 10*time.Minute))
```

## Fan-out: personal channels and large audiences

A client that subscribes to every channel it cares about repeats them all
on each connect, and each asks the authorizer. Two server-side shapes avoid
that, and one application can use both, choosing by the size of an audience:

- **Many small audiences.** The connect policy returns
  `ConnectionPolicyReply.Subscriptions` with one personal channel; the server
  publishes to the recipients' channels with `Node.PublishMany(ctx, channels,
  data)`, which runs at most `WithPublishManyConcurrency` (64) publishes at
  once and returns the channels that failed, to retry.
- **One large audience.** Its members are subscribed on the server side to a
  channel of the audience: through `Subscriptions` when a connection opens,
  and through `Node.Subscribe(userID, channel)` or `Connection.Subscribe` for
  connections already open. One `Node.Publish` then reaches everyone.

Server-side subscriptions ask no authorizer: the policy that made them
vouches. `Node.Unsubscribe(userID, channel)` ends one user's subscription
and `Node.UnsubscribeAll(channel)` everyone's, with the code on which client
SDKs subscribe again, so each passes the authorizer anew. The `Node` calls
travel on centrifuge's control channel, which is not acknowledged and may
drop under load: treat them as hints, decide who receives a publication
where it is published or authorized, and let the connect policy and a
refresh policy (which gets the `Connection` and can compare
`Connection.Channels()` with what it should hold) converge the rest.

`Node.Subscribe` and `Node.Unsubscribe` act on every connection of a user ID,
whatever session, tenant or workspace a connection belongs to. Where one
user holds connections of different scopes, subscribe the one connection
with `Connection.Subscribe` from a policy or observer; it leaves a channel
the connection already holds alone, as upstream checks the channel limit
before it notices a repeat and would disconnect a client at the limit. The
policies of `WithChannelHistory` and `WithSubscriptionRecovery` run on many
goroutines at once and must be safe for concurrent use. `PublishMany`
publishes to a channel listed twice twice.

`WithClientSubscriptionLimit(n)` bounds the subscriptions a client opens
itself and refuses the next one without closing the connection. The
upstream `WithClientChannelLimit` counts server-side and client-side
subscriptions together, and a server-side subscription past it disconnects
the client: set it to the most the server subscribes plus `n`.

```go
node, err := centrifuge.NewNode(
    centrifuge.WithJWTAuth(provider),
    centrifuge.WithVerifiedConnectPolicy(func(ctx context.Context, _ cfg.ConnectEvent, claims jwtutil.Claims) (centrifuge.ConnectionPolicyReply, error) {
        return centrifuge.ConnectionPolicyReply{Subscriptions: []string{"personal:" + claims.Subject}}, nil
    }),
    centrifuge.WithSubscribeAuthorizer(authorize),
    centrifuge.WithSubscriptionRecovery(recoverPersonal),
    centrifuge.WithChannelHistory(keepPersonal),
    centrifuge.WithClientSubscriptionLimit(50),
)
failed, err := node.PublishMany(ctx, []string{"personal:u1", "personal:u2"}, payload)
```

### Coalescing a busy channel

One publish to a channel with a large audience costs a write to every
subscriber's connection. When subscribers only need to know how things
stand now, `NewCoalescer(node.Publish-like func, interval)` sends the first
message for a quiet channel at once and then at most one per interval, the
latest; a burst costs one publish per interval and its last message is
always sent. `WithCoalescerErrorHandler` hears of a publish that failed at
an interval's end, when no caller is left. A waiting message lives in the
process: call `Close` on shutdown, after which every message goes out at once, and use it only for hints that a later
message or a read of the source repairs. Each replica coalesces what it
publishes.

```go
heads := centrifuge.NewCoalescer(func(channel string, data []byte) error {
    _, err := node.Publish(channel, data)
    return err
}, 2*time.Second)
err := heads.Publish("audience:"+id, payload)
```

package centrifuge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cfg "github.com/centrifugal/centrifuge"

	"github.com/bds421/rho-kit/core/v2/clock"
	"github.com/bds421/rho-kit/core/v2/redact"
	"github.com/bds421/rho-kit/data/v2/ratelimit/tokenbucket"
	"github.com/bds421/rho-kit/runtime/v2/lifecycle"
	"github.com/bds421/rho-kit/security/v2/jwtutil"
)

// Node is the kit-grade centrifuge wrapper. It implements
// [github.com/bds421/rho-kit/runtime/v2/lifecycle.Component] via
// [Node.Start] / [Node.Stop] so it can be wired into the kit's
// app.Builder / lifecycle.Runner alongside the HTTP server.
//
// Concurrency: every public method is safe for concurrent use.
// [Node.Start] may be called at most once; a re-entry returns an
// error rather than racing the centrifuge node's internal state.
type Node struct {
	node                      *cfg.Node
	logger                    *slog.Logger
	verifier                  *jwtutil.Provider
	classifier                ChannelClassifier
	metrics                   *Metrics
	subscribeAuthorizer       ChannelAuthorizer
	publishAuthorizer         ChannelAuthorizer
	openChannelsUnsafe        bool
	anonymousUnsafe           bool
	wsMessageSizeLimit        int
	wsWriteTimeout            time.Duration
	allowedOrigins            map[string]struct{}
	connectPolicy             VerifiedConnectPolicy
	refreshPolicy             VerifiedRefreshPolicy
	connectObserver           func(Connection)
	disconnectObserver        func(Connection, cfg.DisconnectEvent)
	subscriptionReadyObserver func(Connection, string)
	publicationWritePolicy    func(Connection, PublicationWriteEvent) bool
	maxMessagesInFrame        int
	subscriptionRecovery      func(channel string) SubscriptionRecovery
	channelHistory            func(channel string) ChannelHistory
	publishManyConcurrency    int
	clientSubscriptionLimit   int
	// ownSubscriptions are the channels each connection subscribed to
	// itself, by client ID, for WithClientSubscriptionLimit.
	ownSubscriptions sync.Map
	backend          BackendFactory
	backendClose     func()

	// admission bounds new connections (WithConnectRate) and draining
	// refuses them all (Drain); now and wait are the clock, a test's own
	// in admission_test.go.
	admission *admission
	perUser   *tokenbucket.Limiter
	draining  atomic.Bool
	now       clock.Func
	wait      func(ctx context.Context, d time.Duration) error

	// lifecycleMu serialises Start/Stop so check-then-act across the
	// started/stopped atomics cannot leak a running node that Stop
	// will never shut down.
	lifecycleMu sync.Mutex
	started     atomic.Bool
	stopped     atomic.Bool
	ready       atomic.Bool
}

// NewNode constructs a kit-wrapped centrifuge node. Options are
// applied in order; later options override earlier ones for scalar
// fields. Returns a non-nil Node on success; on construction error
// (typically caused by centrifuge's internal config validation)
// returns nil + redacted error.
//
// Construction does NOT start the node — call [Node.Start] (or wire
// the Node into a lifecycle.Runner) to begin accepting connections.
func NewNode(opts ...Option) (*Node, error) {
	c := config{
		classifier: defaultChannelClassifier,
		logLevel:   logLevelInfo,
	}
	for _, opt := range opts {
		if opt == nil {
			return nil, errors.New("realtime/centrifuge: NewNode option must not be nil")
		}
		opt(&c)
	}
	logger := c.logger
	if logger == nil {
		logger = slog.Default()
	}
	if err := c.checkSafety(); err != nil {
		return nil, err
	}
	cnode, err := cfg.New(c.nativeConfig(logger))
	if err != nil {
		return nil, redact.WrapError("realtime/centrifuge: node construction", err)
	}

	// Metrics are opt-in: building the kit-side metric set only when a
	// caller supplied a registerer via WithMetricsRegisterer mirrors
	// infra/redis.WithMetricsRegisterer. When metrics stays nil, the
	// observe* calls early-return so emission is a no-op.
	metrics := c.metrics
	if metrics == nil && c.registerer != nil {
		metrics = NewMetrics(WithRegisterer(c.registerer))
	}

	n := &Node{
		node:                      cnode,
		logger:                    logger,
		verifier:                  c.verifier,
		classifier:                c.classifier,
		metrics:                   metrics,
		subscribeAuthorizer:       c.subscribeAuthorizer,
		publishAuthorizer:         c.publishAuthorizer,
		openChannelsUnsafe:        c.openChannelsUnsafe,
		anonymousUnsafe:           c.anonymousUnsafe,
		wsMessageSizeLimit:        c.wsMessageSizeLimit,
		wsWriteTimeout:            c.wsWriteTimeout,
		allowedOrigins:            c.allowedOrigins,
		connectPolicy:             c.connectPolicy,
		refreshPolicy:             c.refreshPolicy,
		connectObserver:           c.connectObserver,
		disconnectObserver:        c.disconnectObserver,
		subscriptionReadyObserver: c.subscriptionReadyObserver,
		publicationWritePolicy:    c.publicationWritePolicy,
		maxMessagesInFrame:        c.maxMessagesInFrame,
		subscriptionRecovery:      c.subscriptionRecovery,
		channelHistory:            c.channelHistory,
		publishManyConcurrency:    c.publishManyConcurrency,
		clientSubscriptionLimit:   c.clientSubscriptionLimit,
		backend:                   c.backend,
		admission:                 c.admission,
		now:                       clock.System(),
		wait:                      waitContext,
	}
	// The subjects' buckets read the node's clock when they are asked, so a
	// test's clock set after NewNode holds.
	n.perUser = c.perUser.limiter(func() time.Time { return n.now() })

	// Install kit-side callback wiring (connect auth, channel authz,
	// metrics). Channel-level authz is configured via
	// WithSubscribeAuthorizer / WithPublishAuthorizer /
	// WithOpenChannelsUnsafe — not by replacing handlers on the
	// underlying node (centrifuge.Node has no OnSubscribe/OnPublish;
	// those are per-client hooks installed here in OnConnect).
	n.installCallbacks()
	return n, nil
}

// Underlying returns the wrapped [centrifuge.Node] for advanced
// users who need access to surfaces the kit does not (yet) expose
// — server-side subscriptions, RPC handlers, history/presence APIs.
//
// Channel-level authorization MUST be configured via
// [WithSubscribeAuthorizer] / [WithPublishAuthorizer] (or deliberately
// [WithOpenChannelsUnsafe]). Do not call client.OnSubscribe /
// client.OnPublish yourself: those hooks are installed per connection
// inside the kit's OnConnect, and replacing OnConnect wholesale drops
// kit metrics and authz. Callers MAY register additional node-level
// callbacks (OnSurvey, …) but MUST NOT replace OnConnecting with
// logic that bypasses the kit's auth chain.
func (n *Node) Underlying() *cfg.Node {
	return n.node
}

// Ready reports successful native Run while Start's context is active and Stop
// has not begun. It establishes no application/session or provider authority.
func (n *Node) Ready() bool {
	return n != nil && n.ready.Load() && !n.stopped.Load()
}

// Start runs the centrifuge node. It starts the node's internal
// goroutines and then blocks until the passed-in ctx is cancelled,
// satisfying the [runtime/lifecycle.Component] "Start blocks" contract.
//
// Cancellation contract: Start returns ONLY when ctx is cancelled.
// [Node.Stop] shuts the centrifuge node down but does NOT unblock a
// concurrent Start — callers MUST cancel the context they passed to
// Start (lifecycle.Runner does this automatically on shutdown) or the
// Start goroutine leaks. Stop alone is not sufficient to return Start.
//
// Safe to call at most once per Node — a second Start returns an
// error rather than racing the centrifuge internals.
func (n *Node) Start(ctx context.Context) error {
	if ctx == nil {
		return errors.New("realtime/centrifuge: Start requires a non-nil context")
	}
	n.lifecycleMu.Lock()
	if n.stopped.Load() {
		n.lifecycleMu.Unlock()
		if !n.started.Load() {
			return fmt.Errorf("realtime/centrifuge: Node.Start after Stop: %w", lifecycle.ErrStoppedBeforeStart)
		}
		return errors.New("realtime/centrifuge: Node.Start after Stop")
	}
	if n.started.Load() {
		n.lifecycleMu.Unlock()
		return errors.New("realtime/centrifuge: Node.Start already invoked")
	}
	if err := n.installBackend(); err != nil {
		n.lifecycleMu.Unlock()
		return err
	}
	if err := n.node.Run(); err != nil {
		n.closeBackend()
		n.lifecycleMu.Unlock()
		return redact.WrapError("realtime/centrifuge: node run", err)
	}
	// Mark started only after Run succeeds so a failed Start can be
	// retried and Stop's never-ran guard stays accurate.
	n.started.Store(true)
	n.ready.Store(true)
	n.lifecycleMu.Unlock()
	defer n.ready.Store(false)
	// Block until ctx cancels — Run() returns immediately after
	// starting internal goroutines; lifecycle.Component contract
	// requires Start to block.
	<-ctx.Done()
	return nil
}

// Stop gracefully shuts down the centrifuge node. Implements
// [runtime/lifecycle.Component].
//
// Idempotent: a second Stop is a no-op. Stop is a safe no-op when
// Start was never reached too — centrifuge's Shutdown nil-derefs an
// unstarted node, so the kit guards against that to keep the
// lifecycle.Runner happy in failure-cleanup paths. A Stop that races
// a concurrent Start waits for Start to finish transitioning so a
// successfully started node is always shut down.
func (n *Node) Stop(ctx context.Context) error {
	if ctx == nil {
		return errors.New("realtime/centrifuge: Stop requires a non-nil context")
	}
	n.lifecycleMu.Lock()
	defer n.lifecycleMu.Unlock()
	if n.stopped.Load() {
		return nil
	}
	n.stopped.Store(true)
	if !n.started.Load() {
		// Never ran — nothing to shut down. stopped is set so a later
		// Start is refused rather than leaving a node with no
		// shutdown path.
		return nil
	}
	err := n.node.Shutdown(ctx)
	// Release backend connections after the native broker stopped using them.
	n.closeBackend()
	if n.perUser != nil {
		_ = n.perUser.Close()
	}
	if err != nil {
		return redact.WrapError("realtime/centrifuge: node shutdown", err)
	}
	return nil
}

// installBackend builds and installs the configured [Backend]. Callers hold
// lifecycleMu.
func (n *Node) installBackend() error {
	if n.backend == nil {
		return nil
	}
	b, err := n.backend(n.node)
	if err != nil {
		return redact.WrapError("realtime/centrifuge: backend", err)
	}
	if b.Broker == nil && b.PresenceManager == nil {
		if b.Close != nil {
			b.Close()
		}
		return errors.New("realtime/centrifuge: backend factory returned neither broker nor presence manager")
	}
	if b.Broker != nil {
		n.node.SetBroker(b.Broker)
	}
	if b.PresenceManager != nil {
		n.node.SetPresenceManager(b.PresenceManager)
	}
	n.backendClose = b.Close
	return nil
}

// closeBackend releases backend resources once. Callers hold lifecycleMu.
func (n *Node) closeBackend() {
	if n.backendClose != nil {
		release := n.backendClose
		n.backendClose = nil
		release()
	}
}

// Publish publishes data to channel through the node's broker (the shared
// [Backend] when configured, so every replica's subscribers receive it).
// [WithChannelHistory], or a [cfg.WithHistory] option here, keeps the
// publication in channel history for subscribers with
// [WithSubscriptionRecovery]. Server-side publishes bypass
// [WithPublishAuthorizer], which governs client publishes only; the caller
// owns the decision to publish. Errors are redacted.
func (n *Node) Publish(channel string, data []byte, opts ...cfg.PublishOption) (cfg.PublishResult, error) {
	if channel == "" {
		return cfg.PublishResult{}, errors.New("realtime/centrifuge: Publish requires a non-empty channel")
	}
	res, err := n.node.Publish(channel, data, n.publishOptions(channel, opts)...)
	if err != nil {
		return res, redact.WrapError("realtime/centrifuge: publish", err)
	}
	return res, nil
}

// WebsocketHandler returns an http.Handler that upgrades incoming
// connections via centrifuge's WebSocket protocol. Mount under
// whatever path your centrifuge client expects (typical:
// `/connection/websocket`).
//
// The handler composes naturally with the kit's httpx middleware
// stack — wrap with auth, rate limiting, request IDs, panic
// recovery exactly like any other http.Handler. Behind httpx
// middleware/stack, name its path with stack.WithWebSocketPaths: the
// stack's buffering timeout cannot hand the connection over.
//
// The upgrade checks the Origin header against [WithAllowedOrigins], or,
// without that option, against the request's Host (centrifuge's default).
func (n *Node) WebsocketHandler() http.Handler {
	wscfg := cfg.WebsocketConfig{}
	if n.wsMessageSizeLimit > 0 {
		wscfg.MessageSizeLimit = n.wsMessageSizeLimit
	}
	if n.wsWriteTimeout > 0 {
		wscfg.WriteTimeout = n.wsWriteTimeout
	}
	wscfg.CheckOrigin = originCheck(n.allowedOrigins)
	return cfg.NewWebsocketHandler(n.node, wscfg)
}

// installCallbacks wires the kit-side OnConnecting handler (JWT
// auth + connect metrics) and per-client subscribe/publish handlers
// that enforce channel authorization (fail-closed by default) while
// still emitting channel-class metrics.
func (n *Node) installCallbacks() {
	n.node.OnConnecting(n.connecting)
	if n.publicationWritePolicy != nil {
		n.installPublicationWritePolicy()
	}
	n.node.OnConnect(n.connected)
}

// connecting authenticates a connection: anonymously when the operator
// opted in, otherwise from a verified bearer token and the connect policy.
func (n *Node) connecting(ctx context.Context, e cfg.ConnectEvent) (cfg.ConnectReply, error) {
	if n.verifier == nil {
		// Only reachable with WithAnonymousConnectionsUnsafe (NewNode
		// refuses bare nodes). Count as accepted: the operator opted in.
		n.metrics.observeConnect(connectOutcomeAccepted)
		var policyContext context.Context
		if n.publicationWritePolicy != nil {
			policyContext = n.writeContext(ctx)
		}
		return cfg.ConnectReply{
			Context:            policyContext,
			MaxMessagesInFrame: n.maxMessagesInFrame,
			Credentials:        &cfg.Credentials{UserID: ""},
		}, nil
	}
	claims, err := n.verifyConnectToken(ctx, e.Token)
	if err != nil {
		return cfg.ConnectReply{}, err
	}
	// Admission after the token, before the policy: a client without a valid
	// token spends no admission, so it cannot lock out those who have one,
	// and verifying costs CPU only, while the policy may read a database.
	if !n.admitted(ctx, claims.Subject) {
		n.metrics.observeConnect(connectOutcomeRefused)
		return cfg.ConnectReply{}, errConnectLater
	}
	policy := ConnectionPolicyReply{}
	// Without a connect policy the token expiry is used unchanged; the
	// connect request's own deadline must not shorten the connection.
	expiry := claims.ExpiresAt
	if n.connectPolicy != nil {
		policy, expiry, err = n.applyConnectPolicy(ctx, e, claims)
		if err != nil {
			n.metrics.observeConnect(connectOutcomeRejected)
			return cfg.ConnectReply{}, err
		}
	}
	n.metrics.observeConnect(connectOutcomeAccepted)
	policyContext := policy.Context
	if n.publicationWritePolicy != nil && policyContext == nil {
		policyContext = ctx
	}
	return cfg.ConnectReply{
		Context:            n.writeContext(policyContext),
		MaxMessagesInFrame: n.maxMessagesInFrame,
		ClientSideRefresh:  n.refreshPolicy != nil,
		Subscriptions:      n.connectSubscriptions(policy.Subscriptions),
		Credentials: &cfg.Credentials{
			UserID:   claims.Subject,
			ExpireAt: expiry,
			Info:     slices.Clone(policy.Info),
		},
	}, nil
}

// verifyConnectToken verifies the connect token. A failure is counted and
// returned as the reply to send.
func (n *Node) verifyConnectToken(ctx context.Context, rawToken string) (*jwtutil.Claims, error) {
	token := extractBearer(rawToken)
	if token == "" {
		n.metrics.observeConnect(connectOutcomeRejected)
		return nil, cfg.DisconnectInvalidToken
	}
	now := time.Now()
	claims, err := n.verifier.VerifyContext(ctx, token, now)
	if err == nil && pastExpiry(claims, now) {
		err = jwtutil.ErrTokenExpired
	}
	if err != nil {
		outcome, reply := connectVerifyFailure(err)
		n.metrics.observeConnect(outcome)
		switch {
		case outcome == connectOutcomeError:
			n.logger.ErrorContext(ctx, "centrifuge: connect token verification failed (key set unavailable)",
				redact.Error(err),
			)
		case errors.Is(err, jwtutil.ErrTokenExpired):
			// Routine after sleep, a network break or a restart: the client
			// fetches a new token on this reply.
			n.logger.DebugContext(ctx, "centrifuge: connect token expired")
		default:
			n.logger.WarnContext(ctx, "centrifuge: connect token verification failed",
				redact.Error(err),
			)
		}
		return nil, reply
	}
	if claims.Subject == "" {
		n.metrics.observeConnect(connectOutcomeRejected)
		n.logger.WarnContext(ctx, "centrifuge: connect token missing subject")
		return nil, cfg.DisconnectInvalidToken
	}
	return claims, nil
}

// pastExpiry reports a verified token whose exp has passed but lies within the
// verifier's clock skew. It is valid, but a connection cannot start or
// continue on it: centrifuge would answer the non-retryable ErrorExpired
// instead of asking the client for a new token.
func pastExpiry(claims *jwtutil.Claims, now time.Time) bool {
	return claims.ExpiresAt <= now.Unix()
}

// applyConnectPolicy asks the connect policy about verified claims and
// bounds the connection's expiry by it. It returns the disconnect to send
// when the policy refuses.
func (n *Node) applyConnectPolicy(ctx context.Context, e cfg.ConnectEvent, claims *jwtutil.Claims) (ConnectionPolicyReply, int64, error) {
	claimsCopy := *claims
	claimsCopy.Permissions = slices.Clone(claims.Permissions)
	policy, err := n.connectPolicy(ctx, e, claimsCopy)
	if err != nil {
		return ConnectionPolicyReply{}, 0, n.refusal(ctx, "connect", err, cfg.DisconnectPermissionDenied)
	}
	expiry, err := boundedPolicyExpiry(ctx, claims.ExpiresAt, policy, time.Now())
	if err != nil {
		return ConnectionPolicyReply{}, 0, cfg.DisconnectExpired
	}
	return policy, expiry, nil
}

// connected wires a connected client's subscribe, publish, disconnect and
// refresh handling.
func (n *Node) connected(client *cfg.Client) {
	n.trackOwnSubscriptions(client.ID())
	client.OnSubscribe(func(e cfg.SubscribeEvent, cb cfg.SubscribeCallback) {
		n.subscribe(client, e, cb)
	})
	client.OnPublish(func(e cfg.PublishEvent, cb cfg.PublishCallback) {
		n.metrics.observePublish(n.classifier(e.Channel))
		if err := n.authorizeChannel(client, e.Channel, n.publishAuthorizer); err != nil {
			cb(cfg.PublishReply{}, err)
			return
		}
		cb(cfg.PublishReply{}, nil)
	})
	if n.clientSubscriptionLimit > 0 {
		client.OnUnsubscribe(func(e cfg.UnsubscribeEvent) { n.unsubscribed(client.ID(), e) })
	}
	client.OnDisconnect(func(e cfg.DisconnectEvent) {
		n.forgetOwnSubscriptions(client.ID())
		n.metrics.observeDisconnect(disconnectReason(e.Disconnect))
		if n.disconnectObserver != nil {
			n.disconnectObserver(Connection{client: client}, e)
		}
	})
	if n.refreshPolicy != nil {
		client.OnRefresh(func(e cfg.RefreshEvent, cb cfg.RefreshCallback) {
			n.refresh(client, e, cb)
		})
	}
	if n.connectObserver != nil {
		n.connectObserver(Connection{client: client})
	}
}

// subscribe authorizes a subscription and, with a ready observer, reports
// when a new subscription is ready.
func (n *Node) subscribe(client *cfg.Client, e cfg.SubscribeEvent, cb cfg.SubscribeCallback) {
	n.metrics.observeSubscribe(n.classifier(e.Channel))
	if err := n.authorizeChannel(client, e.Channel, n.subscribeAuthorizer); err != nil {
		cb(cfg.SubscribeReply{}, err)
		return
	}
	attempt, admitted := n.admitOwnSubscription(client, e.Channel)
	if !admitted {
		cb(cfg.SubscribeReply{}, cfg.ErrorLimitExceeded)
		return
	}
	reply := cfg.SubscribeReply{Options: n.subscribeOptions(e.Channel)}
	if n.subscriptionReadyObserver == nil && n.clientSubscriptionLimit <= 0 {
		cb(reply, nil)
		return
	}
	ready := make(chan struct{})
	alreadySubscribed := slices.Contains(client.Channels(), e.Channel)
	reply.SubscriptionReady = ready
	cb(reply, nil)
	if n.clientSubscriptionLimit > 0 {
		n.settleOwnSubscription(client, e.Channel, attempt, ready)
	}
	if n.subscriptionReadyObserver != nil && !alreadySubscribed {
		n.observeSubscriptionReady(client, e.Channel, ready)
	}
}

// subscribeOptions maps the [WithSubscriptionRecovery] decision for an
// already-authorized channel onto native subscribe options.
func (n *Node) subscribeOptions(channel string) cfg.SubscribeOptions {
	if n.subscriptionRecovery == nil {
		return cfg.SubscribeOptions{}
	}
	r := n.subscriptionRecovery(channel)
	return cfg.SubscribeOptions{
		EnableRecovery:    r.Recovery,
		EnablePositioning: r.Recovery || r.Positioning,
		RecoveryMode:      r.Mode,
	}
}

// authorizeChannel applies fail-closed channel authorization.
// Order: open-channels opt-in → explicit authorizer → default deny.
func (n *Node) authorizeChannel(client *cfg.Client, channel string, authorizer ChannelAuthorizer) error {
	if n.openChannelsUnsafe {
		return nil
	}
	if authorizer == nil {
		return cfg.ErrorPermissionDenied
	}
	ctx := context.Background()
	if client != nil {
		if cctx := client.Context(); cctx != nil {
			ctx = cctx
		}
	}
	ev := ChannelAuthEvent{Channel: channel}
	if client != nil {
		ev.ClientID = client.ID()
		ev.UserID = client.UserID()
	}
	if err := authorizer(ctx, ev); err != nil {
		// Clients never see raw internal error text; operators get the
		// detail in the log.
		if errors.Is(err, ErrUnavailable) {
			return n.refusal(ctx, "channel authorization", err, cfg.ErrorPermissionDenied)
		}
		n.logger.WarnContext(ctx, "centrifuge: channel authorization denied",
			redact.String("channel", channel),
			redact.String("user_id", ev.UserID),
			redact.Error(err),
		)
		return cfg.ErrorPermissionDenied
	}
	return nil
}

// extractBearer extracts a bearer token from the centrifuge connect
// event. Centrifuge clients send the token via either the dedicated
// Token field (JWT-style auth) or the freeform Data blob (older
// clients). The kit accepts either with the Token field taking
// precedence.

// connectVerifyFailure maps a verifier error to the connects_total outcome
// label and the centrifuge reply. Infrastructure failures (JWKS not ready /
// stale) are temporary. An expired token gets ErrorTokenExpired, the one
// error on which centrifuge SDKs fetch a new token and retry; other token
// failures are terminal.
func connectVerifyFailure(err error) (outcome string, reply error) {
	if errors.Is(err, jwtutil.ErrKeySetUnavailable) {
		return connectOutcomeError, cfg.DisconnectServerError
	}
	if errors.Is(err, jwtutil.ErrTokenExpired) {
		return connectOutcomeRejected, cfg.ErrorTokenExpired
	}
	return connectOutcomeRejected, cfg.DisconnectInvalidToken
}

func extractBearer(token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	// Accept an optional "Bearer " prefix on the dedicated Token field only.
	// Connect Data is an application payload and is never treated as a token.
	const prefix = "Bearer "
	if len(token) > len(prefix) && strings.EqualFold(token[:len(prefix)], prefix) {
		return strings.TrimSpace(token[len(prefix):])
	}
	return token
}

// disconnectReason classifies a centrifuge disconnect for the
// kit's disconnects_total metric. centrifuge sets the event's
// Disconnect to [centrifuge.DisconnectConnectionClosed] (code 3000)
// when the close was NOT server-initiated — i.e. the client closed
// the connection cleanly. Any other code means the server tore the
// connection down (shutdown, expired credentials, slow consumer,
// kicked, etc.), which the kit reports as "stale".
func disconnectReason(d cfg.Disconnect) string {
	if d.Code == cfg.DisconnectConnectionClosed.Code {
		return disconnectReasonClean
	}
	return disconnectReasonStale
}

// toCentrifugeLogLevel maps the kit's bounded log-level enum to
// centrifuge's. Centrifuge supports Trace/Debug/Info/Warn/Error;
// the kit only exposes Error/Info/Debug because the others rarely
// match operator intent.
func toCentrifugeLogLevel(l logLevel) cfg.LogLevel {
	switch l {
	case logLevelError:
		return cfg.LogLevelError
	case logLevelDebug:
		return cfg.LogLevelDebug
	default:
		return cfg.LogLevelInfo
	}
}

// makeLogHandler bridges centrifuge log lines into the kit's
// [*slog.Logger]. centrifuge emits structured records with
// arbitrary key/value fields; the kit copies them through
// [redact.String] so PII in log fields does not bypass the kit's
// redaction conventions.
func makeLogHandler(logger *slog.Logger) cfg.LogHandler {
	return func(entry cfg.LogEntry) {
		attrs := make([]any, 0, 2*len(entry.Fields))
		for k, v := range entry.Fields {
			attrs = append(attrs, redact.String(k, valueToString(v)))
		}
		switch entry.Level {
		case cfg.LogLevelError:
			logger.Error(entry.Message, attrs...)
		case cfg.LogLevelWarn:
			logger.Warn(entry.Message, attrs...)
		case cfg.LogLevelInfo:
			logger.Info(entry.Message, attrs...)
		case cfg.LogLevelDebug, cfg.LogLevelTrace:
			logger.Debug(entry.Message, attrs...)
		default:
			logger.Info(entry.Message, attrs...)
		}
	}
}

// valueToString renders an arbitrary log-field value for
// [redact.String]. centrifuge LogEntry.Fields commonly carry
// scalars (client/user counts, durations, flags) alongside strings,
// so the common scalar types are handled explicitly and anything
// else falls back to [fmt.Sprint] rather than being dropped to the
// empty string — silently discarding diagnostic context in bridged
// log lines.
func valueToString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case error:
		return t.Error()
	case bool:
		return strconv.FormatBool(t)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case uint64:
		return strconv.FormatUint(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'g', -1, 64)
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

// checkSafety rejects configurations the kit refuses to run: an open
// pub/sub bus without an explicit opt-in, verified-connection policies
// without verification, and a publication write policy over frames of
// more than one message (the default becomes one).
func (c *config) checkSafety() error {
	if c.verifier == nil && !c.anonymousUnsafe {
		return errors.New("realtime/centrifuge: NewNode requires WithJWTAuth or explicit WithAnonymousConnectionsUnsafe (bare nodes are not open pub/sub buses)")
	}
	if c.verifier == nil && (c.connectPolicy != nil || c.refreshPolicy != nil) {
		return errors.New("realtime/centrifuge: verified connection policies require WithJWTAuth")
	}
	if c.publicationWritePolicy != nil {
		if c.maxMessagesInFrame > 1 {
			return errors.New("realtime/centrifuge: publication write policy requires MaxMessagesInFrame of one")
		}
		c.maxMessagesInFrame = 1
	}
	return nil
}

// nativeConfig is the upstream node configuration.
func (c *config) nativeConfig(logger *slog.Logger) cfg.Config {
	nativeConfig := cfg.Config{
		LogLevel:           toCentrifugeLogLevel(c.logLevel),
		LogHandler:         makeLogHandler(logger),
		ClientQueueMaxSize: c.clientQueueMaxSize,
		ClientChannelLimit: c.clientChannelLimit,
	}
	if c.publicationWritePolicy != nil {
		// Upstream only retains queue-item channels when namespace metrics are
		// enabled. Use a fixed label and disable its channel cache: the writer
		// gets the real channel without retaining private names in metrics.
		nativeConfig.Metrics.GetChannelNamespaceLabel = func(string) string { return "default" }
		nativeConfig.Metrics.ChannelNamespaceCacheSize = -1
	}
	return nativeConfig
}

// refusal is the reply to a policy or authorizer error: denied for a
// refusal, the temporary internal error for a decision that could not be
// made ([ErrUnavailable]), on which the client tries again.
func (n *Node) refusal(ctx context.Context, decision string, err, denied error) error {
	if !errors.Is(err, ErrUnavailable) {
		return denied
	}
	n.logger.WarnContext(ctx, "centrifuge: "+decision+" undecided, the client tries again", redact.Error(err))
	return cfg.ErrorInternal
}

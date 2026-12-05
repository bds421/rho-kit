package centrifuge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/bds421/rho-kit/core/v2/redact"
	cfg "github.com/centrifugal/centrifuge"
)

// defaultPublishManyConcurrency bounds how many publishes of one
// [Node.PublishMany] call run at once. The Redis broker pipelines
// concurrent publishes onto its connection, so this is the batch size a
// burst reaches the broker in, not a connection count.
const defaultPublishManyConcurrency = 64

// ChannelHistory is how many publications of a channel the broker keeps
// and for how long. The zero value keeps none.
type ChannelHistory struct {
	Size int
	TTL  time.Duration
}

// WithChannelHistory keeps server-side publications in broker history by
// channel, so subscribers with [WithSubscriptionRecovery] recover what
// they missed while disconnected. The policy runs on every [Node.Publish]
// and [Node.PublishMany], from several goroutines at once, so it must be
// safe for concurrent use; a channel it returns the zero value for keeps
// none. A [centrifuge.WithHistory] option passed to the publish call wins.
// History lives in the broker: with [RedisBackend] it is shared by every
// replica and lost with Redis, so recovery is an optimisation and the
// application still loads state on an unrecovered subscription.
func WithChannelHistory(fn func(channel string) ChannelHistory) Option {
	if fn == nil {
		panic("realtime/centrifuge: WithChannelHistory requires a non-nil policy")
	}
	return func(c *config) { c.channelHistory = fn }
}

// WithPublishManyConcurrency bounds how many publishes of one
// [Node.PublishMany] call run at once. Default 64.
func WithPublishManyConcurrency(n int) Option {
	if n <= 0 {
		panic("realtime/centrifuge: WithPublishManyConcurrency requires n > 0")
	}
	return func(c *config) { c.publishManyConcurrency = n }
}

// WithClientSubscriptionLimit bounds the subscriptions a connection may
// open itself, apart from the ones the server made for it
// ([ConnectionPolicyReply.Subscriptions], [Node.Subscribe],
// [Connection.Subscribe]). A subscribe past the limit is refused with
// centrifuge's limit-exceeded error and the connection stays open.
//
// The upstream [WithClientChannelLimit] counts both kinds together and a
// server-side subscription past it disconnects the client, so set that
// limit to at least the server-side subscriptions a connection can hold
// plus this limit.
func WithClientSubscriptionLimit(n int) Option {
	if n <= 0 {
		panic("realtime/centrifuge: WithClientSubscriptionLimit requires n > 0")
	}
	return func(c *config) { c.clientSubscriptionLimit = n }
}

// publishOptions prepends the channel's history policy to the caller's
// options, which therefore win.
func (n *Node) publishOptions(channel string, opts []cfg.PublishOption) []cfg.PublishOption {
	if n.channelHistory == nil {
		return opts
	}
	h := n.channelHistory(channel)
	if h.Size <= 0 || h.TTL <= 0 {
		return opts
	}
	return append([]cfg.PublishOption{cfg.WithHistory(h.Size, h.TTL)}, opts...)
}

// PublishMany publishes the same data to every channel, at most
// [WithPublishManyConcurrency] at once, and returns the channels whose
// publish failed, in the order given, with the joined, redacted errors.
// It stops starting publishes once ctx is done; the channels not started
// are returned as failed with ctx's error. A caller that must reach every
// channel retries the returned ones; publishing again to a channel that
// succeeded is not needed. Empty channel names are refused before
// anything is published. A channel listed twice is published to twice.
// The returned slice is the caller's to keep: it is never channels
// itself. The error joins each distinct failure once, however many
// channels share it.
//
// The policy of [WithChannelHistory] runs on the publishing goroutines
// and must be safe for concurrent use.
//
// Use it for a fan-out to many small audiences, such as one personal
// channel per recipient. For one large audience publish once to a channel
// its members are subscribed to instead.
func (n *Node) PublishMany(ctx context.Context, channels []string, data []byte, opts ...cfg.PublishOption) ([]string, error) {
	if ctx == nil {
		return slices.Clone(channels), errors.New("realtime/centrifuge: PublishMany requires a non-nil context")
	}
	for _, channel := range channels {
		if channel == "" {
			return slices.Clone(channels), errors.New("realtime/centrifuge: PublishMany requires non-empty channels")
		}
	}
	limit := n.publishManyConcurrency
	if limit <= 0 {
		limit = defaultPublishManyConcurrency
	}
	errs := make([]error, len(channels))
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i, channel := range channels {
		if err := ctx.Err(); err != nil {
			errs[i] = err
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			errs[i] = ctx.Err()
			continue
		}
		wg.Go(func() {
			defer func() { <-sem }()
			if _, err := n.node.Publish(channel, data, n.publishOptions(channel, opts)...); err != nil {
				errs[i] = redact.WrapError("realtime/centrifuge: publish", err)
			}
		})
	}
	wg.Wait()
	var failed []string
	var distinct []error
	seen := map[string]struct{}{}
	for i, err := range errs {
		if err == nil {
			continue
		}
		failed = append(failed, channels[i])
		if _, dup := seen[err.Error()]; !dup {
			seen[err.Error()] = struct{}{}
			distinct = append(distinct, err)
		}
	}
	if len(failed) == 0 {
		return nil, nil
	}
	return failed, fmt.Errorf("realtime/centrifuge: %d of %d publishes failed: %w", len(failed), len(channels), errors.Join(distinct...))
}

// Subscribe subscribes every connection of userID, on every node, to
// channel, with the recovery [WithSubscriptionRecovery] gives the channel.
// It is a server-side subscription: no authorizer is asked, the caller
// vouches, and it does not count against [WithClientSubscriptionLimit].
// It lasts for the connections open now; a connection that opens later
// gets its subscriptions from [ConnectionPolicyReply.Subscriptions].
//
// It acts on every connection of the user ID, whatever session, tenant or
// workspace a connection belongs to, and asks no authorizer: a caller
// whose users hold connections of different scopes subscribes one
// connection instead, with [Connection.Subscribe] from a connect or
// refresh policy or an observer, which knows the connection's scope.
//
// The request travels on the nodes' control channel, which is not
// acknowledged and may drop under load: treat it as a hint and let the
// connect policy, and a refresh policy that compares
// [Connection.Channels] with what the connection should hold, converge
// the rest.
func (n *Node) Subscribe(userID, channel string) error {
	if userID == "" || channel == "" {
		return errors.New("realtime/centrifuge: Subscribe requires a user and a channel")
	}
	if err := n.node.Subscribe(userID, channel, n.serverSubscribeOptions(channel)...); err != nil {
		return redact.WrapError("realtime/centrifuge: subscribe", err)
	}
	return nil
}

// Unsubscribe ends the subscription to channel of every connection of
// userID, on every node, whoever made it and whatever session, tenant or
// workspace the connection belongs to ([Connection.Unsubscribe] ends one
// connection's). Like [Node.Subscribe] it is a
// hint on the control channel; what must not reach a user any more is
// decided where it is published or authorized, not by this call alone.
func (n *Node) Unsubscribe(userID, channel string) error {
	if userID == "" || channel == "" {
		return errors.New("realtime/centrifuge: Unsubscribe requires a user and a channel")
	}
	if err := n.node.Unsubscribe(userID, channel); err != nil {
		return redact.WrapError("realtime/centrifuge: unsubscribe", err)
	}
	return nil
}

// UnsubscribeAll ends every connection's subscription to channel, on
// every node, with centrifuge's "insufficient state" code, on which
// client SDKs subscribe again: use it after the rule for who may follow
// the channel changed, so each subscriber passes [WithSubscribeAuthorizer]
// anew. Server-side subscriptions end without a retry.
func (n *Node) UnsubscribeAll(channel string) error {
	if channel == "" {
		return errors.New("realtime/centrifuge: UnsubscribeAll requires a channel")
	}
	err := n.node.Unsubscribe("", channel, cfg.WithUnsubscribeAllUsers(true),
		cfg.WithCustomUnsubscribe(cfg.Unsubscribe{Code: cfg.UnsubscribeCodeInsufficient, Reason: "access changed"}))
	if err != nil {
		return redact.WrapError("realtime/centrifuge: unsubscribe all", err)
	}
	return nil
}

// serverSubscribeOptions maps the channel's recovery policy onto the
// options of a server-side subscribe.
func (n *Node) serverSubscribeOptions(channel string) []cfg.SubscribeOption {
	o := n.subscribeOptions(channel)
	return []cfg.SubscribeOption{cfg.WithRecovery(o.EnableRecovery), cfg.WithPositioning(o.EnablePositioning), cfg.WithRecoveryMode(o.RecoveryMode)}
}

// connectSubscriptions maps the channels a connect policy named onto
// centrifuge's server-side subscriptions of the connect reply.
func (n *Node) connectSubscriptions(channels []string) map[string]cfg.SubscribeOptions {
	if len(channels) == 0 {
		return nil
	}
	out := make(map[string]cfg.SubscribeOptions, len(channels))
	for _, channel := range channels {
		if channel != "" {
			out[channel] = n.subscribeOptions(channel)
		}
	}
	return out
}

// Channels lists the channels the connection is subscribed to, whoever
// subscribed it.
func (c Connection) Channels() []string { return c.client.Channels() }

// Subscribe subscribes this connection to channel on the server side, as
// [Node.Subscribe] does for every connection of a user, but directly and
// without the control channel. A channel the connection already holds is
// left as it is: upstream checks the node's channel limit before it
// notices a repeated subscribe, so repeating one at the limit would
// disconnect the client. A new channel past the limit still does; keep
// [WithClientChannelLimit] above what the server subscribes, and let a
// policy that converges subscriptions compare with [Connection.Channels].
// A channel the client subscribed itself stays its own: the given recovery
// is not applied, the client may still drop it, and it keeps counting
// against [WithClientSubscriptionLimit].
func (c Connection) Subscribe(channel string, recovery SubscriptionRecovery) error {
	if channel == "" {
		return errors.New("realtime/centrifuge: Subscribe requires a channel")
	}
	if c.client.IsSubscribed(channel) {
		return nil
	}
	err := c.client.Subscribe(channel, cfg.WithRecovery(recovery.Recovery),
		cfg.WithPositioning(recovery.Recovery || recovery.Positioning), cfg.WithRecoveryMode(recovery.Mode))
	if err != nil {
		return redact.WrapError("realtime/centrifuge: client subscribe", err)
	}
	return nil
}

// Unsubscribe ends this connection's subscription to channel.
func (c Connection) Unsubscribe(channel string) {
	if channel != "" {
		c.client.Unsubscribe(channel)
	}
}

// ownSet is the channels one connection subscribed to itself, those whose
// subscribe is still in progress included, each with the token of the
// subscribe attempt that counted it. closed says the connection has gone:
// nothing is admitted to it any more.
type ownSet struct {
	mu       sync.Mutex
	closed   bool
	next     uint64
	channels map[string]uint64
}

// trackOwnSubscriptions starts counting a connection's own subscriptions;
// the connect handler calls it, before the client can subscribe.
func (n *Node) trackOwnSubscriptions(clientID string) {
	if n.clientSubscriptionLimit > 0 {
		n.ownSubscriptions.Store(clientID, &ownSet{channels: map[string]uint64{}})
	}
}

// forgetOwnSubscriptions ends the count of a connection that has gone. The
// set is closed under its lock before it leaves the map, so an admission
// that still holds it is refused instead of counting for nobody.
func (n *Node) forgetOwnSubscriptions(clientID string) {
	value, ok := n.ownSubscriptions.LoadAndDelete(clientID)
	if !ok {
		return
	}
	own, _ := value.(*ownSet)
	own.mu.Lock()
	own.closed = true
	own.channels = nil
	own.mu.Unlock()
}

// admitOwnSubscription counts a client-side subscription to channel and
// reports whether it fits [WithClientSubscriptionLimit]. A channel counts
// from here on, while its subscribe is still in progress too, until the
// subscription ends ([Node.forgetOwnSubscription]) or this attempt turns
// out to have failed ([Node.settleOwnSubscription]): subscribes at the
// same moment cannot pass the limit together.
//
// The token names this attempt as the one that counted the channel. A
// repeated subscribe to a counted channel is admitted, counts once and
// gets no token (zero): it does not own the count and cannot remove it.
// A connection that is not tracked, because it has gone, is refused; the
// set is only ever created by the connect handler, so a late admission
// leaves nothing behind.
func (n *Node) admitOwnSubscription(client *cfg.Client, channel string) (token uint64, admitted bool) {
	if n.clientSubscriptionLimit <= 0 {
		return 0, true
	}
	if client == nil {
		return 0, false
	}
	value, ok := n.ownSubscriptions.Load(client.ID())
	if !ok {
		return 0, false
	}
	own, _ := value.(*ownSet)
	own.mu.Lock()
	defer own.mu.Unlock()
	if own.closed {
		return 0, false
	}
	if _, held := own.channels[channel]; held {
		return 0, true
	}
	if len(own.channels) >= n.clientSubscriptionLimit {
		return 0, false
	}
	own.next++
	own.channels[channel] = own.next
	return own.next, true
}

// unsubscribed stops counting a client-side subscription that ended. An
// event that ends an attempt which never became a subscription
// (Subscribed false) is left to that attempt's own settle, which knows
// its token: upstream may report it late, after a newer attempt on the
// same channel was admitted, whose count it must not remove.
func (n *Node) unsubscribed(clientID string, e cfg.UnsubscribeEvent) {
	if !e.ServerSide && e.Subscribed {
		n.forgetOwnSubscription(clientID, e.Channel)
	}
}

// forgetOwnSubscription stops counting a client-side subscription that
// ended, whichever attempt had counted it.
func (n *Node) forgetOwnSubscription(clientID, channel string) {
	value, ok := n.ownSubscriptions.Load(clientID)
	if !ok {
		return
	}
	own, _ := value.(*ownSet)
	own.mu.Lock()
	defer own.mu.Unlock()
	delete(own.channels, channel)
}

// settleOwnSubscription stops counting channel once the subscribe attempt
// that counted it (token) has finished without a subscription. Upstream
// closes ready on success and on failure; until then the channel stays
// counted. Only the attempt that still owns the count removes it, and the
// check and the removal are one step under the set's lock: an attempt
// that failed cannot take away the count of a later one that is still in
// progress on the same channel.
func (n *Node) settleOwnSubscription(client *cfg.Client, channel string, token uint64, ready <-chan struct{}) {
	if token == 0 {
		return
	}
	settle := func() {
		value, ok := n.ownSubscriptions.Load(client.ID())
		if !ok {
			return
		}
		own, _ := value.(*ownSet)
		own.mu.Lock()
		defer own.mu.Unlock()
		if own.channels[channel] == token && !client.IsSubscribed(channel) {
			delete(own.channels, channel)
		}
	}
	select {
	case <-ready:
		settle()
	default:
		go func() {
			select {
			case <-ready:
				settle()
			case <-client.Context().Done():
			}
		}()
	}
}

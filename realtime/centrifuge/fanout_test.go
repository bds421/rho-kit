package centrifuge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bds421/rho-kit/security/v2/jwtutil"
	cfg "github.com/centrifugal/centrifuge"
	"github.com/coder/websocket"
)

// frame is the part of a server frame the fan-out tests read: a reply to
// a command, or a push on a channel.
type frame struct {
	ID    int `json:"id"`
	Error *struct {
		Code int `json:"code"`
	} `json:"error"`
	Connect *struct {
		Subs map[string]struct {
			Recoverable bool `json:"recoverable"`
		} `json:"subs"`
	} `json:"connect"`
	Push *struct {
		Channel string `json:"channel"`
		Pub     *struct {
			Data json.RawMessage `json:"data"`
		} `json:"pub"`
		Subscribe   *struct{} `json:"subscribe"`
		Unsubscribe *struct {
			Code int `json:"code"`
		} `json:"unsubscribe"`
	} `json:"push"`
}

// readFrame reads frames until match accepts one.
func readFrame(t *testing.T, ctx context.Context, conn *websocket.Conn, match func(frame) bool) frame {
	t.Helper()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		for {
			var f frame
			if err = decoder.Decode(&f); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if match(f) {
				return f
			}
		}
	}
}

func reply(id int) func(frame) bool { return func(f frame) bool { return f.ID == id } }

func publication(channel string) func(frame) bool {
	return func(f frame) bool { return f.Push != nil && f.Push.Channel == channel && f.Push.Pub != nil }
}

// fanoutNode is a node whose connect policy subscribes each connection to
// its user's personal channel, with recovery there, and whose clients may
// subscribe to "room:" channels themselves.
func fanoutNode(t *testing.T, opts ...Option) (*Node, func(string) string) {
	t.Helper()
	provider, sign := fixtureTokenProvider(t)
	base := []Option{
		WithJWTAuth(provider),
		WithVerifiedConnectPolicy(func(_ context.Context, _ cfg.ConnectEvent, claims jwtutil.Claims) (ConnectionPolicyReply, error) {
			return ConnectionPolicyReply{Subscriptions: []string{"personal:" + claims.Subject}}, nil
		}),
		WithSubscribeAuthorizer(func(_ context.Context, e ChannelAuthEvent) error {
			if len(e.Channel) < 5 || e.Channel[:5] != "room:" {
				return cfg.ErrorPermissionDenied
			}
			return nil
		}),
		WithSubscriptionRecovery(func(channel string) SubscriptionRecovery {
			return SubscriptionRecovery{Recovery: len(channel) > 9 && channel[:9] == "personal:"}
		}),
	}
	n, err := NewNode(append(base, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return n, sign
}

func connectFixture(t *testing.T, ctx context.Context, conn *websocket.Conn, token string) frame {
	t.Helper()
	socketCommand(t, ctx, conn, map[string]any{"id": 1, "connect": map[string]any{"token": token}})
	f := readFrame(t, ctx, conn, reply(1))
	if f.Error != nil {
		t.Fatalf("connect: %+v", f.Error)
	}
	return f
}

func TestConnectPolicySubscribesTheConnectionOnTheServerSide(t *testing.T) {
	n, sign := fanoutNode(t)
	conn, ctx := fixtureSocket(t, n)
	personal := "personal:" + fixtureSubject
	connected := connectFixture(t, ctx, conn, sign(fixtureSubject))
	if connected.Connect == nil || len(connected.Connect.Subs) != 1 || !connected.Connect.Subs[personal].Recoverable {
		t.Fatalf("connect reply subscriptions = %+v, want the personal channel, recoverable", connected.Connect)
	}
	// The authorizer refuses the channel to a client; the server's own
	// subscription was never asked.
	socketCommand(t, ctx, conn, map[string]any{"id": 2, "subscribe": map[string]any{"channel": "personal:someone-else"}})
	if f := readFrame(t, ctx, conn, reply(2)); f.Error == nil {
		t.Fatal("a client subscribed to another user's personal channel")
	}
	if _, err := n.Publish(personal, []byte(`{"v":1}`)); err != nil {
		t.Fatal(err)
	}
	if f := readFrame(t, ctx, conn, publication(personal)); string(f.Push.Pub.Data) != `{"v":1}` {
		t.Fatalf("publication = %s", f.Push.Pub.Data)
	}
}

func TestNodeSubscribeAndUnsubscribeReachAUsersConnections(t *testing.T) {
	n, sign := fanoutNode(t)
	conn, ctx := fixtureSocket(t, n)
	connectFixture(t, ctx, conn, sign(fixtureSubject))
	if err := n.Subscribe(fixtureSubject, "large:1"); err != nil {
		t.Fatal(err)
	}
	readFrame(t, ctx, conn, func(f frame) bool { return f.Push != nil && f.Push.Channel == "large:1" && f.Push.Subscribe != nil })
	if _, err := n.Publish("large:1", []byte(`{"v":2}`)); err != nil {
		t.Fatal(err)
	}
	readFrame(t, ctx, conn, publication("large:1"))
	if err := n.Unsubscribe(fixtureSubject, "large:1"); err != nil {
		t.Fatal(err)
	}
	readFrame(t, ctx, conn, func(f frame) bool { return f.Push != nil && f.Push.Channel == "large:1" && f.Push.Unsubscribe != nil })
	for _, call := range []func() error{
		func() error { return n.Subscribe("", "large:1") }, func() error { return n.Subscribe(fixtureSubject, "") },
		func() error { return n.Unsubscribe("", "large:1") }, func() error { return n.UnsubscribeAll("") },
	} {
		if call() == nil {
			t.Error("an empty user or channel was accepted")
		}
	}
}

func TestUnsubscribeAllMakesClientsSubscribeAgain(t *testing.T) {
	n, sign := fanoutNode(t)
	conn, ctx := fixtureSocket(t, n)
	connectFixture(t, ctx, conn, sign(fixtureSubject))
	socketCommand(t, ctx, conn, map[string]any{"id": 2, "subscribe": map[string]any{"channel": "room:1"}})
	if f := readFrame(t, ctx, conn, reply(2)); f.Error != nil {
		t.Fatalf("subscribe: %+v", f.Error)
	}
	if err := n.UnsubscribeAll("room:1"); err != nil {
		t.Fatal(err)
	}
	f := readFrame(t, ctx, conn, func(f frame) bool { return f.Push != nil && f.Push.Channel == "room:1" && f.Push.Unsubscribe != nil })
	if f.Push.Unsubscribe.Code != int(cfg.UnsubscribeCodeInsufficient) {
		t.Fatalf("unsubscribe code = %d, want the one clients subscribe again on", f.Push.Unsubscribe.Code)
	}
}

func TestPublishManyReachesEveryChannelAndNamesTheFailed(t *testing.T) {
	n, sign := fanoutNode(t, WithPublishManyConcurrency(2))
	conn, ctx := fixtureSocket(t, n)
	connectFixture(t, ctx, conn, sign(fixtureSubject))
	personal := "personal:" + fixtureSubject
	channels := []string{"personal:a", "personal:b", personal, "personal:c", "personal:d"}
	failed, err := n.PublishMany(ctx, channels, []byte(`{"v":3}`))
	if err != nil || failed != nil {
		t.Fatalf("PublishMany = %v, %v", failed, err)
	}
	readFrame(t, ctx, conn, publication(personal))

	if failed, err := n.PublishMany(ctx, []string{"personal:a", ""}, []byte(`{}`)); err == nil || len(failed) != 2 {
		t.Errorf("an empty channel: %v, %v, want everything refused", failed, err)
	}
	done, cancel := context.WithCancel(ctx)
	cancel()
	failed, err = n.PublishMany(done, channels, []byte(`{}`))
	if !errors.Is(err, context.Canceled) || !slices.Equal(failed, channels) {
		t.Errorf("a done context: %v, %v, want every channel failed with the context's error", failed, err)
	}
	if failed, err := n.PublishMany(ctx, nil, []byte(`{}`)); err != nil || failed != nil {
		t.Errorf("no channels: %v, %v", failed, err)
	}
}

func TestChannelHistoryKeepsPublicationsForRecovery(t *testing.T) {
	n, sign := fanoutNode(t, WithChannelHistory(func(channel string) ChannelHistory {
		if channel == "personal:"+fixtureSubject {
			return ChannelHistory{Size: 10, TTL: time.Minute}
		}
		return ChannelHistory{}
	}))
	conn, ctx := fixtureSocket(t, n)
	personal := "personal:" + fixtureSubject
	for range 2 {
		if _, err := n.Publish(personal, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := n.PublishMany(ctx, []string{personal, "personal:other"}, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	connectFixture(t, ctx, conn, sign(fixtureSubject))
	kept, err := n.Underlying().History(personal, cfg.WithHistoryFilter(cfg.HistoryFilter{Limit: -1}))
	if err != nil || len(kept.Publications) != 3 {
		t.Fatalf("history of the channel with a policy: %d publications, %v, want 3", len(kept.Publications), err)
	}
	if other, err := n.Underlying().History("personal:other", cfg.WithHistoryFilter(cfg.HistoryFilter{Limit: -1})); err != nil || len(other.Publications) != 0 {
		t.Fatalf("history of a channel without: %d publications, %v, want none", len(other.Publications), err)
	}
}

func TestClientSubscriptionLimitCountsOnlyTheClientsOwn(t *testing.T) {
	n, sign := fanoutNode(t, WithClientSubscriptionLimit(2))
	conn, ctx := fixtureSocket(t, n)
	connectFixture(t, ctx, conn, sign(fixtureSubject))
	// The server's subscriptions do not count.
	if err := n.Subscribe(fixtureSubject, "large:1"); err != nil {
		t.Fatal(err)
	}
	subscribe := func(id int, channel string) frame {
		socketCommand(t, ctx, conn, map[string]any{"id": id, "subscribe": map[string]any{"channel": channel}})
		return readFrame(t, ctx, conn, reply(id))
	}
	for id, channel := range map[int]string{2: "room:1", 3: "room:2"} {
		if f := subscribe(id, channel); f.Error != nil {
			t.Fatalf("%s: %+v", channel, f.Error)
		}
	}
	if f := subscribe(4, "room:3"); f.Error == nil || f.Error.Code != int(cfg.ErrorLimitExceeded.Code) {
		t.Fatalf("a third subscription: %+v, want limit exceeded", f.Error)
	}
	// The connection stays open, and a channel given up makes room.
	socketCommand(t, ctx, conn, map[string]any{"id": 5, "unsubscribe": map[string]any{"channel": "room:1"}})
	readFrame(t, ctx, conn, reply(5))
	if f := subscribe(6, "room:3"); f.Error != nil {
		t.Fatalf("after giving one up: %+v", f.Error)
	}
}

func TestFanoutOptionPanics(t *testing.T) {
	for name, fn := range map[string]func(){
		"history":      func() { WithChannelHistory(nil) },
		"concurrency":  func() { WithPublishManyConcurrency(0) },
		"subscription": func() { WithClientSubscriptionLimit(0) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			fn()
		}()
	}
}

// ownSubscriptionSets counts the connections whose own subscriptions are
// tracked.
func ownSubscriptionSets(n *Node) int {
	count := 0
	n.ownSubscriptions.Range(func(any, any) bool { count++; return true })
	return count
}

// connectedFixture connects a client and returns its server-side handle
// and a channel closed once the node has seen it disconnect.
func connectedFixture(t *testing.T, opts ...Option) (*Node, Connection, *websocket.Conn, context.Context, <-chan struct{}) {
	t.Helper()
	seen := make(chan Connection, 1)
	gone := make(chan struct{})
	n, sign := fanoutNode(t, append(opts,
		WithConnectObserver(func(c Connection) { seen <- c }),
		WithDisconnectObserver(func(Connection, cfg.DisconnectEvent) { close(gone) }))...)
	conn, ctx := fixtureSocket(t, n)
	connectFixture(t, ctx, conn, sign(fixtureSubject))
	return n, <-seen, conn, ctx, gone
}

// admits reports whether the node admits the connection a subscription of
// its own to channel.
func admits(n *Node, c Connection, channel string) bool {
	_, ok := n.admitOwnSubscription(c.client, channel)
	return ok
}

func TestAnAdmissionAfterDisconnectLeavesNothingBehind(t *testing.T) {
	n, server, conn, ctx, gone := connectedFixture(t, WithClientSubscriptionLimit(2))
	if !admits(n, server, "room:1") {
		t.Fatal("an open connection's first subscription was refused")
	}
	if got := ownSubscriptionSets(n); got != 1 {
		t.Fatalf("%d tracked connections, want 1", got)
	}
	if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gone:
	case <-ctx.Done():
		t.Fatal("the node never saw the disconnect")
	}
	// A subscribe that was still on its way when the connection went.
	if admits(n, server, "room:2") {
		t.Error("a connection that has gone was admitted a subscription")
	}
	n.forgetOwnSubscription(server.ID(), "room:1")
	if got := ownSubscriptionSets(n); got != 0 {
		t.Errorf("%d tracked connections after the disconnect, want none", got)
	}
}

func TestSubscribesAtTheSameMomentCannotPassTheLimit(t *testing.T) {
	const limit = 3
	n, server, _, _, _ := connectedFixture(t, WithClientSubscriptionLimit(limit))
	// None of these has subscribed yet: each counts while it is in progress.
	admitted := make(chan bool, 32)
	for i := range cap(admitted) {
		go func() { admitted <- admits(n, server, "room:"+string(rune('a'+i))) }()
	}
	count := 0
	for range cap(admitted) {
		if <-admitted {
			count++
		}
	}
	if count != limit {
		t.Fatalf("%d subscriptions admitted at once, want %d", count, limit)
	}
	// Still none is subscribed, and the next is refused all the same.
	if admits(n, server, "room:next") {
		t.Error("a subscription past the limit was admitted while the others were in progress")
	}
}

func TestAFailedSubscribeMakesRoomAgain(t *testing.T) {
	n, server, _, _, _ := connectedFixture(t, WithClientSubscriptionLimit(1))
	done := make(chan struct{})
	close(done)
	first, ok := n.admitOwnSubscription(server.client, "room:1")
	if !ok || first == 0 {
		t.Fatalf("the first subscription: token %d, admitted %v", first, ok)
	}
	// Its subscribe finished without a subscription.
	n.settleOwnSubscription(server.client, "room:1", first, done)
	second, ok := n.admitOwnSubscription(server.client, "room:2")
	if !ok {
		t.Fatal("a failed subscribe kept its place")
	}
	// One still in progress keeps it.
	n.settleOwnSubscription(server.client, "room:2", second, make(chan struct{}))
	if admits(n, server, "room:3") {
		t.Error("a subscribe in progress gave up its place")
	}
}

// A subscribe that failed settles late, after another subscribe to the
// same channel was admitted and is still in progress: the late one must
// not take the other's place away.
func TestALateSettleDoesNotRemoveALaterAttemptsCount(t *testing.T) {
	n, server, _, _, _ := connectedFixture(t, WithClientSubscriptionLimit(1))
	done := make(chan struct{})
	close(done)
	a, ok := n.admitOwnSubscription(server.client, "room:1")
	if !ok {
		t.Fatal("attempt A was refused")
	}
	// A failed and its place was given up; B is admitted to the same
	// channel and is still subscribing.
	n.forgetOwnSubscription(server.ID(), "room:1")
	b, ok := n.admitOwnSubscription(server.client, "room:1")
	if !ok || b == a {
		t.Fatalf("attempt B: token %d (A had %d), admitted %v", b, a, ok)
	}
	// Now A's settle runs.
	n.settleOwnSubscription(server.client, "room:1", a, done)
	if admits(n, server, "room:2") {
		t.Fatal("A's late settle removed B's count: the limit was passed")
	}
	// A repeated subscribe to the counted channel owns nothing either.
	again, ok := n.admitOwnSubscription(server.client, "room:1")
	if !ok || again != 0 {
		t.Fatalf("a repeated subscribe: token %d, admitted %v, want no token", again, ok)
	}
	n.settleOwnSubscription(server.client, "room:1", again, done)
	if admits(n, server, "room:2") {
		t.Fatal("a repeated subscribe's settle removed the count")
	}
	// B's own settle, failed, does.
	n.settleOwnSubscription(server.client, "room:1", b, done)
	if !admits(n, server, "room:2") {
		t.Error("B's own failed subscribe kept its place")
	}
}

// Upstream reports an attempt that never became a subscription with an
// unsubscribe event too, possibly late: it must not remove the count of a
// newer attempt on the same channel. Only the end of a real subscription
// does.
func TestAnUnsubscribeOfAFailedAttemptLeavesTheCountToItsSettle(t *testing.T) {
	n, server, _, _, _ := connectedFixture(t, WithClientSubscriptionLimit(1))
	if !admits(n, server, "room:1") {
		t.Fatal("the subscription was refused")
	}
	n.unsubscribed(server.ID(), cfg.UnsubscribeEvent{Channel: "room:1", Subscribed: false})
	if admits(n, server, "room:2") {
		t.Fatal("the end of a failed attempt removed a count it does not own")
	}
	n.unsubscribed(server.ID(), cfg.UnsubscribeEvent{Channel: "room:1", ServerSide: true, Subscribed: true})
	if admits(n, server, "room:2") {
		t.Fatal("the end of a server-side subscription removed a client's count")
	}
	n.unsubscribed(server.ID(), cfg.UnsubscribeEvent{Channel: "room:1", Subscribed: true})
	if !admits(n, server, "room:2") {
		t.Error("the end of the subscription kept its place")
	}
}

func TestPublishManyReturnsItsOwnSliceAndEachFailureOnce(t *testing.T) {
	n, _ := fanoutNode(t)
	_, ctx := fixtureSocket(t, n)
	channels := []string{"personal:a", "", "personal:b"}
	failed, err := n.PublishMany(ctx, channels, []byte(`{}`))
	if err == nil || len(failed) != len(channels) {
		t.Fatalf("an empty channel: %v, %v", failed, err)
	}
	failed[0] = "changed"
	if channels[0] != "personal:a" {
		t.Error("the failed channels are the caller's own slice")
	}
	done, cancel := context.WithCancel(ctx)
	cancel()
	many := make([]string, 200)
	for i := range many {
		many[i] = "personal:x"
	}
	failed, err = n.PublishMany(done, many, []byte(`{}`))
	if len(failed) != len(many) || err == nil {
		t.Fatalf("a done context: %d failed, %v", len(failed), err)
	}
	if got := strings.Count(err.Error(), context.Canceled.Error()); got != 1 {
		t.Errorf("the error names the same failure %d times, want once: %v", got, err)
	}
}

func TestConnectionSubscribeLeavesAHeldChannelAlone(t *testing.T) {
	n, server, conn, ctx, _ := connectedFixture(t)
	for range 2 {
		if err := server.Subscribe("large:1", SubscriptionRecovery{}); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Contains(server.Channels(), "large:1") {
		t.Fatalf("channels = %v", server.Channels())
	}
	if _, err := n.Publish("large:1", []byte(`{"v":1}`)); err != nil {
		t.Fatal(err)
	}
	readFrame(t, ctx, conn, publication("large:1"))
	server.Unsubscribe("large:1")
	readFrame(t, ctx, conn, func(f frame) bool { return f.Push != nil && f.Push.Channel == "large:1" && f.Push.Unsubscribe != nil })
	if err := server.Subscribe("", SubscriptionRecovery{}); err == nil {
		t.Error("an empty channel was accepted")
	}
}

// Upstream checks the channel limit before a repeated subscribe; held,
// the channel is not asked for again.
func TestConnectionSubscribeRepeatedAtTheChannelLimitKeepsTheClient(t *testing.T) {
	n, server, conn, ctx, gone := connectedFixture(t, WithClientChannelLimit(2)) // the personal channel and large:1
	for range 2 {
		if err := server.Subscribe("large:1", SubscriptionRecovery{}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-gone:
		t.Fatal("a repeated subscribe at the channel limit disconnected the client")
	default:
	}
	if _, err := n.Publish("large:1", []byte(`{"v":1}`)); err != nil {
		t.Fatal(err)
	}
	readFrame(t, ctx, conn, publication("large:1"))
}

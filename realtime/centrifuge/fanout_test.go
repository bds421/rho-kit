package centrifuge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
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

package centrifuge

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	cfg "github.com/centrifugal/centrifuge"
	"github.com/coder/websocket"

	"github.com/bds421/rho-kit/core/v2/clock"
)

// admissionNode is a running node whose clock is now and which records
// the waits of Drain instead of waiting; dial connects one client to it
// and returns its socket and connect reply.
func admissionNode(t *testing.T, now *clock.Stub, opts ...Option) (*Node, *[]time.Duration, func() (*websocket.Conn, socketReply), func() websocket.StatusCode) {
	t.Helper()
	provider, sign := fixtureTokenProvider(t)
	_, signOther := fixtureTokenProvider(t)
	node, err := NewNode(append([]Option{WithJWTAuth(provider), WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	node.now = now.Func()
	var waits []time.Duration
	node.wait = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		return ctx.Err()
	}
	if err := node.Underlying().Run(); err != nil {
		t.Fatal(err)
	}
	node.started.Store(true)
	t.Cleanup(func() { _ = node.Underlying().Shutdown(context.Background()) })
	server := httptest.NewServer(node.WebsocketHandler())
	t.Cleanup(server.Close)
	id := 0
	open := func(token string) (*websocket.Conn, context.Context) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		id++
		socketCommand(t, ctx, conn, map[string]any{"id": id, "connect": map[string]any{"token": token}})
		return conn, ctx
	}
	dial := func() (*websocket.Conn, socketReply) {
		conn, ctx := open(sign(fixtureSubject))
		return conn, readSocketReply(t, ctx, conn, id)
	}
	// forged connects with a token of another key and returns its close code.
	forged := func() websocket.StatusCode {
		conn, _ := open(signOther(fixtureSubject))
		return closedWith(t, conn)
	}
	return node, &waits, dial, forged
}

func refused(r socketReply) bool {
	return r.Error != nil && r.Error.Code == int(cfg.ErrorTooManyRequests.Code) && r.Error.Temporary
}

func TestConnectRateRefusesPastItsBurstUntilTokensComeBack(t *testing.T) {
	now := clock.NewStub(time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC))
	_, _, dial, _ := admissionNode(t, now, WithConnectRate(2, 2))
	for i := range 2 {
		if _, r := dial(); r.Error != nil {
			t.Fatalf("connection %d within the burst: %+v", i, r.Error)
		}
	}
	if _, r := dial(); !refused(r) {
		t.Fatalf("connection past the burst: %+v, want temporary %d", r.Error, cfg.ErrorTooManyRequests.Code)
	}
	now.Advance(500 * time.Millisecond) // one token at two a second
	if _, r := dial(); r.Error != nil {
		t.Fatalf("connection after a token came back: %+v", r.Error)
	}
	if _, r := dial(); !refused(r) {
		t.Fatalf("second connection on one token: %+v", r.Error)
	}
}

func TestConnectRateOfZeroAdmitsEveryone(t *testing.T) {
	now := clock.NewStub(time.Now())
	_, _, dial, _ := admissionNode(t, now, WithConnectRate(0, 0))
	for i := range 5 {
		if _, r := dial(); r.Error != nil {
			t.Fatalf("connection %d: %+v", i, r.Error)
		}
	}
}

// closedWith reads conn until it closes and returns the close code.
func closedWith(t *testing.T, conn *websocket.Conn) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

func TestDrainEndsConnectionsSpreadOverThePeriodAndRefusesNewOnes(t *testing.T) {
	now := clock.NewStub(time.Now())
	node, waits, dial, _ := admissionNode(t, now)
	var conns []*websocket.Conn
	for range 4 {
		conn, r := dial()
		if r.Error != nil {
			t.Fatal(r.Error)
		}
		conns = append(conns, conn)
	}
	if err := node.Drain(t.Context(), 40*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	// Four connections in four steps of 10ms: a wait between each.
	if want := []time.Duration{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond}; !slices.Equal(*waits, want) {
		t.Fatalf("waits %v, want %v", *waits, want)
	}
	for i, conn := range conns {
		if code := closedWith(t, conn); code != websocket.StatusCode(cfg.DisconnectShutdown.Code) {
			t.Fatalf("connection %d closed with %d, want %d", i, code, cfg.DisconnectShutdown.Code)
		}
	}
	if _, r := dial(); !refused(r) {
		t.Fatalf("connection while draining: %+v, want temporary %d", r.Error, cfg.ErrorTooManyRequests.Code)
	}
}

func TestDrainBatchesWhenConnectionsOutnumberSteps(t *testing.T) {
	node, waits, dial, _ := admissionNode(t, clock.NewStub(time.Now()))
	for range 5 {
		dial()
	}
	if err := node.Drain(t.Context(), 20*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{10 * time.Millisecond}; !slices.Equal(*waits, want) {
		t.Fatalf("waits %v, want %v: two steps for five connections", *waits, want)
	}
}

func TestDrainEndsTheRestAtOnceWhenItsContextEnds(t *testing.T) {
	node, _, dial, _ := admissionNode(t, clock.NewStub(time.Now()))
	var conns []*websocket.Conn
	for range 3 {
		conn, _ := dial()
		conns = append(conns, conn)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := node.Drain(ctx, time.Minute); err == nil {
		t.Fatal("Drain with an ended context: no error")
	}
	for i, conn := range conns {
		if code := closedWith(t, conn); code != websocket.StatusCode(cfg.DisconnectShutdown.Code) {
			t.Fatalf("connection %d closed with %d", i, code)
		}
	}
}

func TestDrainOfANodeNotStartedDoesNothing(t *testing.T) {
	provider, _ := fixtureTokenProvider(t)
	node, err := NewNode(WithJWTAuth(provider))
	if err != nil {
		t.Fatal(err)
	}
	if err := node.Drain(t.Context(), time.Second); err != nil {
		t.Fatal(err)
	}
	if node.draining.Load() {
		t.Fatal("a node never started drains")
	}
}

func TestConnectsWithInvalidTokensSpendNoAdmission(t *testing.T) {
	_, _, dial, forged := admissionNode(t, clock.NewStub(time.Now()), WithConnectRate(1, 2))
	for i := range 10 {
		if code := forged(); code != websocket.StatusCode(cfg.DisconnectInvalidToken.Code) {
			t.Fatalf("forged connect %d closed with %d, want invalid token %d", i, code, cfg.DisconnectInvalidToken.Code)
		}
	}
	for i := range 2 {
		if _, r := dial(); r.Error != nil {
			t.Fatalf("valid connection %d after forged ones: %+v, want admitted", i, r.Error)
		}
	}
	if _, r := dial(); !refused(r) {
		t.Fatalf("valid connection past the burst: %+v, want refused", r.Error)
	}
}

// A node idle for long holds no more than its burst: what it saved does
// not add up into a surge larger than the burst after a quiet night.
func TestConnectRateRefillsOnlyUpToTheBurstAfterALongIdle(t *testing.T) {
	now := clock.NewStub(time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC))
	_, _, dial, _ := admissionNode(t, now, WithConnectRate(2, 3))
	now.Advance(10 * time.Hour)
	for i := range 3 {
		if _, r := dial(); r.Error != nil {
			t.Fatalf("connection %d within the burst: %+v", i, r.Error)
		}
	}
	if _, r := dial(); !refused(r) {
		t.Fatalf("a fourth connection after ten idle hours: %+v, want temporary %d", r.Error, cfg.ErrorTooManyRequests.Code)
	}
}

// withConnectSubjects lowers the subjects WithConnectRatePerUser tracks,
// so a test sees the cap without a hundred thousand of them.
func withConnectSubjects(n int) Option {
	return func(c *config) { c.perUser.subjects = n }
}

// One subject cannot take more than its share of the node's admissions,
// while others still get theirs; its share comes back at its own rate.
func TestConnectRatePerUserGivesEachSubjectItsShare(t *testing.T) {
	now := clock.NewStub(time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC))
	node, _, _, _ := admissionNode(t, now, WithConnectRatePerUser(1, 2), WithConnectRate(100, 100))
	for i := range 2 {
		if !node.admitted(t.Context(), "ada") {
			t.Fatalf("ada's connection %d within her burst was refused", i)
		}
	}
	if node.admitted(t.Context(), "ada") {
		t.Fatal("ada's third connection at once was admitted past her share")
	}
	for i := range 2 {
		if !node.admitted(t.Context(), "bob") {
			t.Fatalf("bob's connection %d was refused while ada was at her share", i)
		}
	}
	now.Advance(time.Second)
	if !node.admitted(t.Context(), "ada") {
		t.Error("ada's share did not come back after a second")
	}
	// A subject the limiter refuses as a key is limited all the same.
	for range 2 {
		node.admitted(t.Context(), "")
	}
	if node.admitted(t.Context(), "") {
		t.Error("an empty subject was admitted past its share")
	}
}

// A subject past its share spends nothing of the node's bucket: the
// connections it is refused leave the admissions to everyone else.
func TestASubjectPastItsShareSpendsNothingOfTheNodes(t *testing.T) {
	now := clock.NewStub(time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC))
	node, _, _, _ := admissionNode(t, now, WithConnectRatePerUser(1, 1), WithConnectRate(1, 2))
	if !node.admitted(t.Context(), "ada") {
		t.Fatal("ada's first connection was refused")
	}
	for range 10 {
		node.admitted(t.Context(), "ada")
	}
	if !node.admitted(t.Context(), "bob") {
		t.Error("bob was refused: ada's refused connections spent the node's admissions")
	}
}

// A client refused for its subject's share hears the same temporary too
// many requests, and comes back after its backoff.
func TestConnectRatePerUserRefusesWithATemporaryError(t *testing.T) {
	now := clock.NewStub(time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC))
	_, _, dial, _ := admissionNode(t, now, WithConnectRatePerUser(1, 1))
	if _, r := dial(); r.Error != nil {
		t.Fatalf("the first connection: %+v", r.Error)
	}
	if _, r := dial(); !refused(r) {
		t.Fatalf("a second connection of the subject at once: %+v, want temporary %d", r.Error, cfg.ErrorTooManyRequests.Code)
	}
}

// However many subjects connect, the node keeps buckets for no more than
// its cap of them.
func TestConnectRatePerUserKeepsItsMemoryBounded(t *testing.T) {
	now := clock.NewStub(time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC))
	node, _, _, _ := admissionNode(t, now, WithConnectRatePerUser(1, 1), withConnectSubjects(10))
	for i := range 1000 {
		node.admitted(t.Context(), "subject-"+strconv.Itoa(i))
	}
	if n := node.perUser.Len(); n > 10 {
		t.Errorf("%d subjects kept, want at most 10", n)
	}
}

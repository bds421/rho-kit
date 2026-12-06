package auditlog

import (
	"context"
	"errors"
	"testing"
)

// A refusal joins no transaction; once the joined one holds the chain lock,
// a refusal from its ctx fails at once with ErrChainHeld, and a success
// event still goes through.
func TestJoinedRefusalsBeforeAndAfterTheChainLock(t *testing.T) {
	store := NewMemoryStore()
	logger := newTestLogger(store)
	ctx := Join(context.Background(), "tx")
	refusal := Event{Actor: "a", Action: "x", Resource: "r", Status: StatusDenied}

	if err := logger.LogE(ctx, refusal); err != nil {
		t.Fatalf("a refusal before the lock: %v", err)
	}
	MarkChainHeld(ctx)
	if err := logger.LogE(ctx, refusal); !errors.Is(err, ErrChainHeld) {
		t.Fatalf("a refusal after the lock: %v, want ErrChainHeld", err)
	}
	if err := logger.LogE(ctx, Event{Actor: "a", Action: "x", Resource: "r", Status: StatusSuccess}); err != nil {
		t.Fatalf("a success after the lock: %v", err)
	}
	if tx, ok := Joined(ctx); !ok || tx != "tx" {
		t.Fatalf("Joined = %v, %v", tx, ok)
	}
}

// afterEndStore queues what LogE hands it while inTx is set.
type afterEndStore struct {
	*MemoryStore
	inTx   bool
	queued []func(context.Context) error
}

func (s *afterEndStore) AfterEnd(_ context.Context, fn func(context.Context) error) bool {
	if !s.inTx {
		return false
	}
	s.queued = append(s.queued, fn)
	return true
}

// Inside a transaction a refusal waits for its end and then chains onto
// the head as it is then, keeping the time it was logged; a success is
// not queued.
func TestRefusalsWaitForTheTransactionToEnd(t *testing.T) {
	store := &afterEndStore{MemoryStore: NewMemoryStore(), inTx: true}
	logger := newTestLogger(store)
	ctx := context.Background()
	for _, e := range []Event{
		{Actor: "a", Action: "first", Resource: "r", Status: StatusDenied},
		{Actor: "a", Action: "ok", Resource: "r", Status: StatusSuccess},
		{Actor: "a", Action: "second", Resource: "r", Status: StatusFailure},
	} {
		if err := logger.LogE(ctx, e); err != nil {
			t.Fatalf("LogE %s: %v", e.Action, err)
		}
	}
	if len(store.queued) != 2 {
		t.Fatalf("queued %d, want the two refusals", len(store.queued))
	}
	store.inTx = false
	for _, fn := range store.queued {
		if err := fn(ctx); err != nil {
			t.Fatalf("queued append: %v", err)
		}
	}
	events, _, err := store.Query(ctx, Filter{}, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, e := range events {
		actions = append(actions, e.Action)
	}
	// Timestamps say when each was logged; the chain holds append order.
	if len(actions) != 3 || actions[0] != "second" || actions[1] != "ok" || actions[2] != "first" {
		t.Fatalf("actions newest first = %v, want [second ok first]", actions)
	}
	if err := logger.VerifyChain(ctx); err != nil {
		t.Fatalf("chain: %v", err)
	}
}

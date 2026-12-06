package auditlog

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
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

// hooksStore queues what LogE hands it while inTx is set, and runs the
// queues as a transaction would: before commit, then after the end.
type hooksStore struct {
	*MemoryStore
	inTx         bool
	beforeCommit []func(context.Context) error
	afterEnd     []func(context.Context, bool) error
}

func (s *hooksStore) BeforeCommit(_ context.Context, fn func(context.Context) error) bool {
	if !s.inTx {
		return false
	}
	s.beforeCommit = append(s.beforeCommit, fn)
	return true
}

func (s *hooksStore) AfterEnd(_ context.Context, fn func(context.Context, bool) error) bool {
	if !s.inTx {
		return false
	}
	s.afterEnd = append(s.afterEnd, fn)
	return true
}

// end runs the queues; a rolled-back transaction runs no before-commit work.
func (s *hooksStore) end(t *testing.T, committed bool) {
	t.Helper()
	ctx := context.Background()
	for committed && len(s.beforeCommit) > 0 {
		fn := s.beforeCommit[0]
		s.beforeCommit = s.beforeCommit[1:]
		if err := fn(ctx); err != nil {
			t.Fatalf("before commit: %v", err)
		}
	}
	s.inTx = false
	for _, fn := range s.afterEnd {
		if err := fn(ctx, committed); err != nil {
			t.Fatalf("after end: %v", err)
		}
	}
	s.beforeCommit, s.afterEnd = nil, nil
}

func actionsOf(t *testing.T, store Store) []string {
	t.Helper()
	events, _, err := store.Query(context.Background(), Filter{}, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, e := range events {
		actions = append(actions, e.Action)
	}
	return actions
}

// Inside a transaction a success waits for the commit and a refusal for
// the end; each chains onto the head as it is then, keeping the time it
// was logged. A rollback keeps only the refusal.
func TestEventsWaitForTheTransaction(t *testing.T) {
	store := &hooksStore{MemoryStore: NewMemoryStore(), inTx: true}
	logger := newTestLogger(store)
	ctx := context.Background()
	log := func(action, status string) {
		t.Helper()
		if err := logger.LogE(ctx, Event{Actor: "a", Action: action, Resource: "r", Status: status}); err != nil {
			t.Fatalf("LogE %s: %v", action, err)
		}
	}
	log("first", StatusDenied)
	log("ok", StatusSuccess)
	log("second", StatusFailure)
	if len(store.beforeCommit) != 1 || len(store.afterEnd) != 2 {
		t.Fatalf("queued %d before commit and %d after end", len(store.beforeCommit), len(store.afterEnd))
	}
	if got := actionsOf(t, store); len(got) != 0 {
		t.Fatalf("appended before the end: %v", got)
	}
	store.end(t, true)

	store.inTx = true
	log("rolled_back", StatusSuccess)
	log("refused", StatusDenied)
	store.end(t, false)

	// Newest first by the time each was logged.
	want := []string{"refused", "second", "ok", "first"}
	got := actionsOf(t, store)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("actions = %v, want %v", got, want)
	}
	if err := logger.VerifyChain(ctx); err != nil {
		t.Fatalf("chain: %v", err)
	}
}

// A success whose head is sealed by a key this replica lacks does not wait
// in the transaction: it is appended right after the commit, once another
// replica recorded the rotation, and not at all after a rollback.
func TestSuccessWithAnUnknownHeadWaitsForTheCommit(t *testing.T) {
	ctx := context.Background()
	memory := NewMemoryStore()
	logOne(t, keyed(memory, firstKey), "old")
	store := &hooksStore{MemoryStore: memory}
	work := New(store, WithChainKeys(secondKey), WithCursorKey(testCursorKey), WithUnknownHeadRetry(time.Hour))
	api := keyed(memory, secondKey, firstKey)

	for _, committed := range []bool{false, true} {
		store.inTx = true
		if err := work.LogE(ctx, Event{Actor: "a", Action: "change", Resource: "r", Status: StatusSuccess}); err != nil {
			t.Fatal(err)
		}
		for _, fn := range store.beforeCommit {
			if err := fn(ctx); err != nil {
				t.Fatalf("before commit: %v, want it re-queued after the commit", err)
			}
		}
		if len(store.afterEnd) != 1 {
			t.Fatalf("queued %d after the end", len(store.afterEnd))
		}
		if committed {
			if err := api.RecordRotation(ctx); err != nil {
				t.Fatal(err)
			}
		}
		store.inTx = false
		if err := store.afterEnd[0](ctx, committed); err != nil {
			t.Fatalf("after the end: %v", err)
		}
		store.beforeCommit, store.afterEnd = nil, nil
	}
	if got := actionsOf(t, memory); strings.Count(strings.Join(got, ","), "change") != 1 {
		t.Fatalf("actions = %v, want the committed change once", got)
	}
	if err := api.VerifyChain(ctx); err != nil {
		t.Fatalf("chain: %v", err)
	}
}

// An append after the end that fails is a drop, not an error of the
// transaction: the change it records has already committed.
func TestFailedAppendAfterTheEndIsADrop(t *testing.T) {
	store := &hooksStore{MemoryStore: NewMemoryStore(), inTx: true}
	logger := newTestLogger(store)
	if err := logger.LogE(context.Background(), Event{Actor: "a", Action: "refused", Resource: "r", Status: StatusDenied}); err != nil {
		t.Fatal(err)
	}
	_ = logger.Close() // the queued append now fails
	if len(store.afterEnd) != 1 {
		t.Fatalf("queued %d", len(store.afterEnd))
	}
	if err := store.afterEnd[0](context.Background(), true); err != nil {
		t.Fatalf("after the end: %v, want nil", err)
	}
	if got := logger.DroppedCount(); got != 1 {
		t.Fatalf("drops = %d, want 1", got)
	}
}

// WithOnDrop gets the dropped event and a ctx it can still use, also when
// the after-end append ran out of its deadline.
func TestAfterEndDropReachesOnDropWithALiveContext(t *testing.T) {
	store := &hooksStore{MemoryStore: NewMemoryStore(), inTx: true}
	var got Event
	var ctxErr error
	calls := 0
	logger := newTestLogger(store, WithOnDrop(func(ctx context.Context, event Event, _ error) {
		calls++
		got, ctxErr = event, ctx.Err()
	}))
	if err := logger.LogE(context.Background(), Event{ID: "evt-1", Actor: "a", Action: "refused", Resource: "r", Status: StatusDenied}); err != nil {
		t.Fatal(err)
	}
	_ = logger.Close() // the queued append now fails
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := store.afterEnd[0](expired, true); err != nil {
		t.Fatalf("after the end: %v, want nil", err)
	}
	if calls != 1 || got.ID != "evt-1" || got.Action != "refused" {
		t.Fatalf("WithOnDrop got %d calls, event %q %q", calls, got.ID, got.Action)
	}
	if ctxErr != nil {
		t.Fatalf("WithOnDrop ctx is done: %v", ctxErr)
	}
}

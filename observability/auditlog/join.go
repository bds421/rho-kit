package auditlog

import (
	"context"
	"errors"
	"sync/atomic"
)

// ErrChainHeld refuses an event that may not join (any but success) from a
// context whose joined transaction already holds the chain lock: appended
// on its own it would wait for that lock until its own transaction ends.
// Log such an event before the success entry, or outside the change.
var ErrChainHeld = errors.New("auditlog: the joined transaction holds the chain lock; log a refusal or failure before the success entry or outside the change")

// ErrCannotJoin is wrapped by a Store error that refuses to append inside
// the joined transaction because of what the transaction is, not the
// event, such as auditlog/postgres.ErrNotReadCommitted. A success queued
// before a commit that meets it is appended right after the commit
// instead, outside the transaction.
var ErrCannotJoin = errors.New("auditlog: the store cannot append inside this transaction")

type joinKey struct{}

type joined struct {
	tx   any
	held atomic.Bool
}

// Join returns ctx carrying tx, a transaction of the Store's own kind, so
// [Logger.LogE] appends a success event inside it: the entry commits or
// rolls back with the change it records. The returned ctx belongs to that
// transaction. A Store that supports this documents its transaction type
// and its own helper (for example auditlog/postgres.WithTx); other Stores
// ignore it.
func Join(ctx context.Context, tx any) context.Context {
	return context.WithValue(ctx, joinKey{}, &joined{tx: tx})
}

// Joined returns the transaction [Join] put into ctx, for a Store.
func Joined(ctx context.Context) (any, bool) {
	j := joinOf(ctx)
	if j == nil {
		return nil, false
	}
	return j.tx, true
}

// MarkChainHeld records that the joined transaction in ctx took the chain
// lock, which it holds until it ends; a Store calls it once it has.
func MarkChainHeld(ctx context.Context) {
	if j := joinOf(ctx); j != nil {
		j.held.Store(true)
	}
}

func joinOf(ctx context.Context) *joined {
	j, _ := ctx.Value(joinKey{}).(*joined)
	return j
}

// detached is ctx without a joined transaction for an event that is not a
// success, so a rolled-back change keeps its refusal or failure on record;
// once the joined transaction holds the chain lock it is ErrChainHeld.
func detached(ctx context.Context, event Event) (context.Context, error) {
	j := joinOf(ctx)
	if event.Status == StatusSuccess || j == nil {
		return ctx, nil
	}
	if j.held.Load() {
		return ctx, ErrChainHeld
	}
	return withoutJoin(ctx), nil
}

// withoutJoin is ctx without a joined transaction.
func withoutJoin(ctx context.Context) context.Context {
	return context.WithValue(ctx, joinKey{}, (*joined)(nil))
}

// TxHooks is implemented by a Store whose transactions travel in the
// context (auditlog/postgres over infra/sqldb/pgx). [Logger.LogE] queues
// an event logged inside such a transaction instead of appending it at
// once: a success right before the transaction commits, any other status
// right after it ends.
type TxHooks interface {
	// BeforeCommit queues fn to run in the transaction ctx carries, after
	// the change and all its other before-commit work, right before COMMIT,
	// with a ctx that joins it ([Join]); fn's error rolls the transaction
	// back. It returns false,
	// queuing nothing, when ctx carries no transaction it can wait for.
	BeforeCommit(ctx context.Context, fn func(context.Context) error) bool
	// AfterEnd queues fn to run right after the transaction ctx carries
	// ends, with a ctx outside it, telling fn whether it committed, and
	// reports fn's error to whoever ends the transaction. It returns false,
	// queuing nothing, when ctx carries no transaction it can wait for.
	AfterEnd(ctx context.Context, fn func(ctx context.Context, committed bool) error) bool
}

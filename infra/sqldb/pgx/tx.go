package pgx

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bds421/rho-kit/core/v2/redact"
)

// ErrTxDone is returned when ctx carries a transaction that has already
// ended: its [Pool.InTx] callback returned, so it is committed, rolled back
// or about to be. A goroutine that kept such a ctx gets it instead of
// writing into a finished transaction. errors.Is(err, pgx.ErrTxClosed) is
// true for it too, so callers handle both alike.
var ErrTxDone = fmt.Errorf("pgx: the transaction in ctx has ended: %w", pgx.ErrTxClosed)

// ErrTxConcurrentUse is returned by [Pool.InTx] when ctx's transaction
// already has a nested transaction open. Calls on one transaction run one
// after another, so this means two goroutines use the same transaction
// (pgx.Tx is not safe for concurrent use) or a ctx is used after a nested
// one took over.
var ErrTxConcurrentUse = errors.New("pgx: the transaction in ctx is already in use by a nested transaction; a transaction is not safe for concurrent use")

// Querier is the query surface shared by a pool and a transaction. Its
// method set is identical to the DBTX interface sqlc generates for pgx/v5,
// so generated query code accepts the value returned by [Pool.Querier].
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// txCtxKey is the context key under which the transaction travels.
// infra/outbox/postgres delegates to this package, so repositories and the
// outbox writer see the same transaction.
type txCtxKey struct{}

// txState is one transaction (or savepoint) carried by a context.
type txState struct {
	tx     pgx.Tx
	parent *txState
	// ended is set when the InTx callback that owns tx returns, before
	// its commit or rollback, so late users fail with ErrTxDone.
	ended atomic.Bool
	// nested is set while a nested InTx runs a savepoint on tx.
	nested atomic.Bool
	// owned marks a transaction InTx began and ends (not one from WithTx).
	owned bool

	mu       sync.Mutex
	afterEnd []func(context.Context) error // AfterEnd, on the outermost state
}

// root returns the outermost transaction s is nested in.
func (s *txState) root() *txState {
	for s.parent != nil {
		s = s.parent
	}
	return s
}

// AfterEnd queues fn to run right after the outermost transaction ctx
// carries ends, on commit and on rollback alike, once its connection is
// back in the pool. fn gets a ctx without the transaction that is not
// canceled with the caller's. Use it for work that must not join the
// transaction and must not take a second connection while it is open,
// such as an audit entry that has to survive a rollback. Queued functions
// run in order; their errors are returned by the outermost [Pool.InTx],
// joined with the transaction's own. A crash between the end of the
// transaction and fn loses fn's work.
//
// AfterEnd returns false, and queues nothing, when ctx carries no
// transaction begun by [Pool.InTx] (none, one from [WithTx], or one that
// has ended); the caller then does the work itself.
func AfterEnd(ctx context.Context, fn func(context.Context) error) bool {
	s, ok := stateFrom(ctx)
	if !ok || fn == nil || s.active() != nil {
		return false
	}
	r := s.root()
	if !r.owned {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.afterEnd = append(r.afterEnd, fn)
	return true
}

// runAfterEnd runs the functions AfterEnd queued on s.
func (s *txState) runAfterEnd(ctx context.Context) error {
	s.mu.Lock()
	fns := s.afterEnd
	s.afterEnd = nil
	s.mu.Unlock()
	var errs []error
	for _, fn := range fns {
		errs = append(errs, fn(context.WithoutCancel(ctx)))
	}
	return errors.Join(errs...)
}

// active returns ErrTxDone when s or a transaction it is nested in ended.
func (s *txState) active() error {
	for c := s; c != nil; c = c.parent {
		if c.ended.Load() {
			return ErrTxDone
		}
	}
	return nil
}

func stateFrom(ctx context.Context) (*txState, bool) {
	if ctx == nil {
		return nil, false
	}
	s, ok := ctx.Value(txCtxKey{}).(*txState)
	return s, ok && s != nil
}

// WithTx returns a child ctx carrying tx, a transaction the caller began
// and ends itself, so [Pool.InTx], [Pool.Querier] and kit stores (for
// example infra/outbox/postgres) run inside it. Returns ctx unchanged when
// tx is nil. Most callers use [Pool.InTx] instead.
func WithTx(ctx context.Context, tx pgx.Tx) context.Context {
	if tx == nil {
		return ctx
	}
	return context.WithValue(ctx, txCtxKey{}, &txState{tx: tx})
}

// TxFromContext returns the transaction ctx carries and whether it carries
// one: inside a nested [Pool.InTx] the savepoint, which is a pgx.Tx too.
// Pass it where an API takes a pgx.Tx, such as River's InsertTx. A
// transaction that has ended is still returned; pgx refuses every use of
// it with pgx.ErrTxClosed.
func TxFromContext(ctx context.Context) (pgx.Tx, bool) {
	s, ok := stateFrom(ctx)
	if !ok {
		return nil, false
	}
	return s.tx, true
}

// Querier returns the transaction ctx carries, or the pool when it carries
// none. Repositories call it per operation, for example
// gen.New(pool.Querier(ctx)), so the same code runs inside and outside
// [Pool.InTx] and never takes a second connection inside a transaction.
// When ctx's transaction has ended, every call on the result fails with
// [ErrTxDone].
func (p *Pool) Querier(ctx context.Context) Querier {
	if s, ok := stateFrom(ctx); ok {
		if err := s.active(); err != nil {
			return failedQuerier{err: err}
		}
		return s.tx
	}
	return p.pool
}

// InTx runs fn inside a transaction carried by the ctx passed to fn. It
// commits when fn returns nil and rolls back when fn returns an error or
// panics; a panic is re-raised after the rollback. Begin and commit errors
// are redacted; fn's error is returned unchanged.
//
// When ctx already carries a transaction, InTx runs fn in a savepoint of
// it, on the same connection: a service called inside another's
// transaction neither takes a second connection nor commits on its own.
// fn returning nil releases the savepoint, and its writes commit or roll
// back with the outermost transaction. fn returning an error (or
// panicking) rolls back to the savepoint, undoing only fn's writes, and
// returns the error; the caller decides whether its transaction goes on
// or fails. A failed SQL statement inside fn leaves the outer transaction
// usable after that rollback.
//
// A ctx whose transaction has ended fails with [ErrTxDone]; one whose
// transaction already runs a nested InTx fails with [ErrTxConcurrentUse].
// A goroutine started inside fn must not use fn's ctx for queries while fn
// still does, and not after fn returns.
func (p *Pool) InTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if _, nested := stateFrom(ctx); !nested && (p == nil || p.pool == nil) {
		return errors.New("pgx: InTx on a closed or uninitialised pool")
	}
	return RunInTx(ctx, func(ctx context.Context) (pgx.Tx, error) {
		return p.pool.Begin(ctx)
	}, fn)
}

// RunInTx is [Pool.InTx] for code that begins the outermost transaction
// itself, for example with pgx.TxOptions or through an interface over a
// pool: begin runs only when ctx carries no transaction, and everything
// else (savepoints, [ErrTxDone], [AfterEnd]) is the same.
func RunInTx(ctx context.Context, begin func(context.Context) (pgx.Tx, error), fn func(ctx context.Context) error) error {
	if fn == nil {
		return errors.New("pgx: InTx requires a non-nil function")
	}
	if outer, ok := stateFrom(ctx); ok {
		return runNested(ctx, outer, fn)
	}
	if begin == nil {
		return errors.New("pgx: RunInTx requires a begin function")
	}
	return runInTx(ctx, nil, begin, fn)
}

// runNested runs fn in a savepoint of outer.
func runNested(ctx context.Context, outer *txState, fn func(context.Context) error) error {
	if err := outer.active(); err != nil {
		return err
	}
	if !outer.nested.CompareAndSwap(false, true) {
		return ErrTxConcurrentUse
	}
	defer outer.nested.Store(false)
	return runInTx(ctx, outer, outer.tx.Begin, fn)
}

// runInTx owns one transaction or savepoint lifecycle; split from InTx for
// unit tests.
func runInTx(ctx context.Context, parent *txState, begin func(context.Context) (pgx.Tx, error), fn func(context.Context) error) (err error) {
	tx, err := begin(ctx)
	if err != nil {
		return redact.WrapError("pgx: begin transaction", err)
	}
	state := &txState{tx: tx, parent: parent, owned: parent == nil}
	committed := false
	defer func() {
		state.ended.Store(true)
		var rbErr error
		if !committed {
			// Roll back even when ctx was canceled, so the connection is
			// released in a clean state.
			rbErr = tx.Rollback(context.WithoutCancel(ctx))
		}
		// Queued work runs once the connection is back in the pool, also
		// before a panic is re-raised.
		afterErr := state.runAfterEnd(ctx)
		if r := recover(); r != nil {
			panic(r)
		}
		if rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			err = errors.Join(err, redact.WrapError("pgx: rollback transaction", rbErr))
		}
		if afterErr != nil {
			err = errors.Join(err, afterErr)
		}
	}()
	err = fn(context.WithValue(ctx, txCtxKey{}, state))
	state.ended.Store(true)
	if err != nil {
		return err
	}
	if cErr := tx.Commit(ctx); cErr != nil {
		// pgx closes the transaction on a failed commit; the deferred
		// Rollback reports ErrTxClosed and is ignored.
		return redact.WrapError("pgx: commit transaction", cErr)
	}
	committed = true
	return nil
}

// failedQuerier fails every call with err.
type failedQuerier struct{ err error }

func (f failedQuerier) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, f.err
}

func (f failedQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, f.err
}

func (f failedQuerier) QueryRow(context.Context, string, ...any) pgx.Row {
	return failedRow(f)
}

type failedRow struct{ err error }

func (f failedRow) Scan(...any) error { return f.err }

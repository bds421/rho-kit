package pgx

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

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

// DefaultAfterEndTimeout bounds each function [AfterEnd] queued when
// [Config.AfterEndTimeout] is zero or the transaction came from [RunInTx].
const DefaultAfterEndTimeout = 5 * time.Second

// txState is one transaction (or savepoint) carried by a context.
type txState struct {
	// tx is the outermost transaction; a savepoint's statements run on it.
	tx     pgx.Tx
	parent *txState
	// ended is set when the InTx callback that owns tx returns, before
	// its commit or rollback, so late users fail with ErrTxDone.
	ended atomic.Bool
	// nested is set while a nested InTx runs a savepoint on tx.
	nested atomic.Bool
	// owned marks a transaction InTx began and ends (not one from WithTx).
	owned bool

	// The fields below are used on the outermost state only.
	savepoints       atomic.Int64 // names the next savepoint
	afterEndTimeout  time.Duration
	mu               sync.Mutex
	beforeCommit     []func(context.Context) error       // queued by BeforeCommit
	beforeCommitLast []func(context.Context) error       // queued by BeforeCommitLast
	phase            int                                 // phaseOpen, phaseLast, phaseCommitting
	afterEnd         []func(context.Context, bool) error // queued by AfterEnd
	drained          bool                                // runAfterEnd took the queue
}

// root returns the outermost transaction s is nested in.
func (s *txState) root() *txState {
	for s.parent != nil {
		s = s.parent
	}
	return s
}

// ownedRoot returns the outermost transaction of ctx when [Pool.InTx]
// began it and it is still open.
func ownedRoot(ctx context.Context) (*txState, *txState, bool) {
	s, ok := stateFrom(ctx)
	if !ok {
		return nil, nil, false
	}
	r := s.root()
	return s, r, r.owned
}

// BeforeCommit queues fn to run in the outermost transaction ctx carries,
// after its [Pool.InTx] callback returned nil and right before COMMIT, in
// the order queued. fn gets the transaction's ctx and may run statements
// through [Pool.Querier]; it may queue more with BeforeCommit,
// [BeforeCommitLast] or [AfterEnd]. An error from fn rolls the transaction
// back and is returned by the outermost InTx; the functions after it do
// not run. A function queued inside a nested InTx whose savepoint rolls
// back is dropped with it.
//
// BeforeCommit returns false, and queues nothing, when ctx carries no open
// transaction begun by [Pool.InTx], or its last phase already began.
func BeforeCommit(ctx context.Context, fn func(context.Context) error) bool {
	return queueBeforeCommit(ctx, fn, false)
}

// BeforeCommitLast is [BeforeCommit] for the last phase: fn runs after
// every BeforeCommit function, including those queued while they ran, and
// once it began, BeforeCommit refuses more. Use it for work that must be
// the transaction's very last, such as an append that takes a lock to hold
// only until COMMIT: no other queued work takes locks after it.
func BeforeCommitLast(ctx context.Context, fn func(context.Context) error) bool {
	return queueBeforeCommit(ctx, fn, true)
}

func queueBeforeCommit(ctx context.Context, fn func(context.Context) error, last bool) bool {
	s, r, ok := ownedRoot(ctx)
	if !ok || fn == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.phase == phaseCommitting || (!last && r.phase == phaseLast) || s.active() != nil {
		return false
	}
	q := &r.beforeCommit
	if last {
		q = &r.beforeCommitLast
	}
	*q = append(*q, fn)
	return true
}

// Phases of the outermost transaction's end.
const (
	phaseOpen       = iota // BeforeCommit and BeforeCommitLast queue
	phaseLast              // only BeforeCommitLast queues
	phaseCommitting        // nothing queues before the commit any more
)

// runBeforeCommit runs the BeforeCommit functions until none is left, then
// the BeforeCommitLast ones, on ctx, the transaction's own.
func (s *txState) runBeforeCommit(ctx context.Context) error {
	defer func() {
		s.mu.Lock()
		s.phase = phaseCommitting
		s.mu.Unlock()
	}()
	for _, last := range []bool{false, true} {
		for {
			s.mu.Lock()
			q := &s.beforeCommit
			if last {
				q = &s.beforeCommitLast
			}
			fns := *q
			*q = nil
			if len(fns) == 0 && !last {
				s.phase = phaseLast
			}
			s.mu.Unlock()
			if len(fns) == 0 {
				break
			}
			for _, fn := range fns {
				if err := fn(ctx); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// beforeCommitMark and dropBeforeCommit drop what a rolled-back savepoint
// queued before the commit.
func (s *txState) beforeCommitMark() [2]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return [2]int{len(s.beforeCommit), len(s.beforeCommitLast)}
}

func (s *txState) dropBeforeCommit(mark [2]int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mark[0] < len(s.beforeCommit) {
		s.beforeCommit = s.beforeCommit[:mark[0]]
	}
	if mark[1] < len(s.beforeCommitLast) {
		s.beforeCommitLast = s.beforeCommitLast[:mark[1]]
	}
}

// AfterEnd queues fn to run right after the outermost transaction ctx
// carries ends, on commit and on rollback alike, once its connection is
// back in the pool; committed tells fn which. fn gets a ctx without the
// transaction that is not canceled with the caller's but expires after
// [Config.AfterEndTimeout] ([DefaultAfterEndTimeout] unless set). Use it
// for work that must not join the transaction and must not take a second
// connection while it is open, such as an audit entry that has to survive
// a rollback, or work that follows only a commit. Queued functions run in
// order; their errors are returned by the outermost [Pool.InTx], joined
// with the transaction's own. A crash between the end of the transaction
// and fn loses fn's work. A COMMIT that fails, also one whose outcome is
// unknown because the connection was lost, gives committed=false, though
// the change may have committed.
//
// AfterEnd returns false, and queues nothing, when ctx carries no
// transaction begun by [Pool.InTx] (none, one from [WithTx], or one that
// has ended or whose queue already ran); the caller then does the work
// itself.
func AfterEnd(ctx context.Context, fn func(ctx context.Context, committed bool) error) bool {
	s, r, ok := ownedRoot(ctx)
	if !ok || fn == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Checked under the lock runAfterEnd drains with, so fn is either
	// queued before the drain or refused. A before-commit function may
	// still queue: the transaction is marked ended only after them.
	if r.drained || s.active() != nil {
		return false
	}
	r.afterEnd = append(r.afterEnd, fn)
	return true
}

// runAfterEnd runs the functions AfterEnd queued on s, each with its own
// deadline.
func (s *txState) runAfterEnd(ctx context.Context, committed bool) error {
	s.mu.Lock()
	fns := s.afterEnd
	s.afterEnd = nil
	s.drained = true
	s.mu.Unlock()
	timeout := s.afterEndTimeout
	if timeout <= 0 {
		timeout = DefaultAfterEndTimeout
	}
	var errs []error
	for _, fn := range fns {
		fnCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		errs = append(errs, fn(fnCtx, committed))
		cancel()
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
// one. Pass it where an API takes a pgx.Tx, such as River's InsertTx;
// inside a nested [Pool.InTx] it is the outermost transaction, whose
// statements run inside the savepoint. Never commit or roll it back: the
// InTx (or WithTx caller) that began it ends it. A transaction that has
// ended is still returned; pgx refuses every use of it with
// pgx.ErrTxClosed.
func TxFromContext(ctx context.Context) (pgx.Tx, bool) {
	s, ok := stateFrom(ctx)
	if !ok {
		return nil, false
	}
	return s.tx, true
}

// poolCtxKey carries the redirects [WithPool] sets.
type poolCtxKey struct{}

// poolRedirect sends the queries of from to to; parent is the redirect set
// before it on the same ctx.
type poolRedirect struct {
	from, to *Pool
	parent   *poolRedirect
}

// WithPool returns a child ctx on which the queries and transactions of
// from run on to: [Pool.Querier], [Pool.InTx] and [Pool.Notify] of from use
// to when ctx carries no transaction. Other pools are untouched. Background
// work uses it to keep its own connections, apart from the requests' pool,
// through the services and stores that query through from with those three
// methods; code that holds from's *pgxpool.Pool ([Pool.Pool]) is not
// redirected. A transaction in ctx always wins, so a transaction never
// moves to another pool and nothing nested in it takes a second
// connection; [Config.RefuseNestedAcquire] still checks each pool.
//
// to must reach the same database as the same role as from (app/postgres
// Named with AlternateOf checks that at startup): every query through from
// runs on to with to's rights. Use the ctx for background work only and
// never let it reach request handling. Several calls on one ctx stack
// pairs, each looked up once and not passed on: with A to B and B to C, a
// query on A runs on B. Returns ctx unchanged when from or to is nil or
// they are the same pool.
func WithPool(ctx context.Context, from, to *Pool) context.Context {
	if from == nil || to == nil || from == to {
		return ctx
	}
	parent, _ := ctx.Value(poolCtxKey{}).(*poolRedirect)
	return context.WithValue(ctx, poolCtxKey{}, &poolRedirect{from: from, to: to, parent: parent})
}

// on returns the pool ctx sends p's queries to ([WithPool]), or p.
func (p *Pool) on(ctx context.Context) *Pool {
	if ctx == nil || p == nil {
		return p
	}
	r, _ := ctx.Value(poolCtxKey{}).(*poolRedirect)
	for ; r != nil; r = r.parent {
		if r.from == p {
			return r.to
		}
	}
	return p
}

// Querier returns the transaction ctx carries or, when it carries none, the
// pool ctx sends p's queries to ([WithPool]) or else p. Repositories call it per operation, for example
// gen.New(pool.Querier(ctx)), so the same code runs inside and outside
// [Pool.InTx] and never takes a second connection inside a transaction.
// When ctx's transaction or savepoint has ended, every call on the result
// fails with [ErrTxDone].
func (p *Pool) Querier(ctx context.Context) Querier {
	if s, ok := stateFrom(ctx); ok {
		if err := s.active(); err != nil {
			return failedQuerier{err: err}
		}
		return s.tx
	}
	p = p.on(ctx)
	if p == nil || p.pool == nil {
		return failedQuerier{err: errors.New("pgx: query on a closed or uninitialised pool")}
	}
	return p.pool
}

// InTx runs fn inside a transaction carried by the ctx passed to fn. The
// outermost transaction begins on the pool ctx sends p's queries to
// ([WithPool]), or else on p. It commits when fn returns nil and rolls
// back when fn returns an error or panics; a panic is re-raised after the
// rollback. Begin and commit errors are redacted; fn's error is returned
// unchanged.
//
// When ctx already carries a transaction, InTx runs fn in a savepoint of
// it, on the same connection: a service called inside another's
// transaction neither takes a second connection nor commits on its own.
// fn returning nil releases the savepoint, and its writes commit or roll
// back with the outermost transaction. fn returning an error (or
// panicking) rolls back to the savepoint, undoing only fn's writes, and
// returns the error (or re-raises the panic); the caller decides whether
// its transaction goes on or fails. When fn returns nil although a
// statement inside it failed (it swallowed the error), the release fails;
// InTx then rolls back to the savepoint, so fn's writes are undone and the
// outer transaction stays usable, and returns the release error, because
// fn's work did not happen. In every case the outer transaction stays
// usable.
//
// A ctx whose transaction has ended fails with [ErrTxDone]; one whose
// transaction already runs a nested InTx fails with [ErrTxConcurrentUse].
// A goroutine started inside fn must not use fn's ctx for queries while fn
// still does, and not after fn returns.
func (p *Pool) InTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if _, nested := stateFrom(ctx); nested {
		return runTx(ctx, nil, 0, fn)
	}
	p = p.on(ctx)
	if p == nil || p.pool == nil {
		return errors.New("pgx: InTx on a closed or uninitialised pool")
	}
	return runTx(ctx, func(ctx context.Context) (pgx.Tx, error) {
		return p.pool.Begin(ctx)
	}, p.afterEndTimeout, fn)
}

// RunInTx is [Pool.InTx] for code that begins the outermost transaction
// itself, for example with pgx.TxOptions or through an interface over a
// pool: begin runs only when ctx carries no transaction, and everything
// else (savepoints, [ErrTxDone], [AfterEnd] with
// [DefaultAfterEndTimeout]) is the same.
func RunInTx(ctx context.Context, begin func(context.Context) (pgx.Tx, error), fn func(ctx context.Context) error) error {
	return runTx(ctx, begin, DefaultAfterEndTimeout, fn)
}

func runTx(ctx context.Context, begin func(context.Context) (pgx.Tx, error), afterEndTimeout time.Duration, fn func(ctx context.Context) error) error {
	if fn == nil {
		return errors.New("pgx: InTx requires a non-nil function")
	}
	if outer, ok := stateFrom(ctx); ok {
		return runNested(ctx, outer, fn)
	}
	if begin == nil {
		return errors.New("pgx: RunInTx requires a begin function")
	}
	return runInTx(ctx, begin, afterEndTimeout, fn)
}

// runNested runs fn in a savepoint of outer. The kit names and ends the
// savepoint itself, so it can roll back to it whatever went wrong,
// including a failed release.
func runNested(ctx context.Context, outer *txState, fn func(context.Context) error) (err error) {
	if err := outer.active(); err != nil {
		return err
	}
	if !outer.nested.CompareAndSwap(false, true) {
		return ErrTxConcurrentUse
	}
	defer outer.nested.Store(false)
	root := outer.root()
	name := "rho_kit_sp_" + strconv.FormatInt(root.savepoints.Add(1), 10)
	mark := root.beforeCommitMark()
	if _, err := root.tx.Exec(ctx, "SAVEPOINT "+name); err != nil {
		return redact.WrapError("pgx: begin savepoint", err)
	}
	state := &txState{tx: root.tx, parent: outer}
	released := false
	defer func() {
		state.ended.Store(true)
		if released {
			return
		}
		root.dropBeforeCommit(mark)
		rbErr := rollbackToSavepoint(context.WithoutCancel(ctx), root.tx, name)
		if r := recover(); r != nil {
			panic(r)
		}
		if rbErr != nil {
			err = errors.Join(err, rbErr)
		}
	}()
	err = fn(context.WithValue(ctx, txCtxKey{}, state))
	state.ended.Store(true)
	if err != nil {
		return err
	}
	if _, relErr := root.tx.Exec(ctx, "RELEASE SAVEPOINT "+name); relErr != nil {
		// Most often a statement inside fn failed and fn went on; the
		// deferred rollback to the savepoint makes the outer usable again.
		return redact.WrapError("pgx: release savepoint (its writes are rolled back)", relErr)
	}
	released = true
	return nil
}

// rollbackToSavepoint undoes a savepoint's writes and drops it.
func rollbackToSavepoint(ctx context.Context, tx pgx.Tx, name string) error {
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+name); err != nil {
		if errors.Is(err, pgx.ErrTxClosed) {
			return nil
		}
		return redact.WrapError("pgx: roll back to savepoint", err)
	}
	if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT "+name); err != nil {
		return redact.WrapError("pgx: release rolled-back savepoint", err)
	}
	return nil
}

// runInTx owns one outermost transaction; split from InTx for unit tests.
func runInTx(ctx context.Context, begin func(context.Context) (pgx.Tx, error), afterEndTimeout time.Duration, fn func(context.Context) error) (err error) {
	tx, err := begin(ctx)
	if err != nil {
		return redact.WrapError("pgx: begin transaction", err)
	}
	state := &txState{tx: tx, owned: true, afterEndTimeout: afterEndTimeout}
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
		afterErr := state.runAfterEnd(ctx, committed)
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
	txCtx := context.WithValue(ctx, txCtxKey{}, state)
	err = fn(txCtx)
	if err == nil {
		err = state.runBeforeCommit(txCtx)
	}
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

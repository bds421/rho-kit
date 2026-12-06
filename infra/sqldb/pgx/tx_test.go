package pgx

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	jpgx "github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeTx records commit/rollback; unused pgx.Tx methods panic via the nil
// embedded interface.
type fakeTx struct {
	jpgx.Tx
	commits, rollbacks int
	commitErr          error
	closed             bool
	conn               *jpgx.Conn
	stmts              []string
	failRelease        bool
}

// Exec records the statement; a release fails when failRelease is set, as
// it does after a failed statement inside the savepoint.
func (f *fakeTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if f.closed {
		return pgconn.CommandTag{}, jpgx.ErrTxClosed
	}
	f.stmts = append(f.stmts, sql)
	if f.failRelease && strings.HasPrefix(sql, "RELEASE SAVEPOINT") && !strings.Contains(strings.Join(f.stmts, ";"), "ROLLBACK TO") {
		return pgconn.CommandTag{}, errors.New("current transaction is aborted")
	}
	return pgconn.CommandTag{}, nil
}

func (f *fakeTx) Conn() *jpgx.Conn { return f.conn }

func (f *fakeTx) Commit(context.Context) error {
	f.commits++
	f.closed = true
	return f.commitErr
}

func (f *fakeTx) Rollback(context.Context) error {
	if f.closed {
		return jpgx.ErrTxClosed
	}
	f.rollbacks++
	f.closed = true
	return nil
}

func beginWith(tx *fakeTx) func(context.Context) (jpgx.Tx, error) {
	return func(context.Context) (jpgx.Tx, error) { return tx, nil }
}

func TestTxContext(t *testing.T) {
	_, ok := TxFromContext(context.Background())
	assert.False(t, ok)
	_, ok = TxFromContext(nil) //nolint:staticcheck // nil-context guard
	assert.False(t, ok)
	ctx := context.Background()
	assert.Equal(t, ctx, WithTx(ctx, nil), "nil tx leaves ctx unchanged")
	tx := &fakeTx{}
	got, ok := TxFromContext(WithTx(ctx, tx))
	require.True(t, ok)
	assert.Same(t, tx, got)
}

func TestQuerier_PrefersContextTx(t *testing.T) {
	tx := &fakeTx{}
	p := &Pool{}
	assert.Same(t, tx, p.Querier(WithTx(context.Background(), tx)).(*fakeTx))
	_, isTx := p.Querier(context.Background()).(*fakeTx)
	assert.False(t, isTx, "without a tx the pool is used")
}

func TestRunInTx_CommitsOnSuccess(t *testing.T) {
	tx := &fakeTx{}
	err := runInTx(context.Background(), beginWith(tx), 0, func(ctx context.Context) error {
		got, ok := TxFromContext(ctx)
		require.True(t, ok)
		assert.Same(t, tx, got)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, tx.commits)
	assert.Zero(t, tx.rollbacks)
}

func TestRunInTx_RollsBackOnError(t *testing.T) {
	tx := &fakeTx{}
	boom := errors.New("boom")
	err := runInTx(context.Background(), beginWith(tx), 0, func(context.Context) error { return boom })
	require.ErrorIs(t, err, boom)
	assert.Zero(t, tx.commits)
	assert.Equal(t, 1, tx.rollbacks)
}

func TestRunInTx_RollsBackAndRepanics(t *testing.T) {
	tx := &fakeTx{}
	assert.PanicsWithValue(t, "kaboom", func() {
		_ = runInTx(context.Background(), beginWith(tx), 0, func(context.Context) error { panic("kaboom") })
	})
	assert.Zero(t, tx.commits)
	assert.Equal(t, 1, tx.rollbacks)
}

func TestRunInTx_CommitAndBeginErrors(t *testing.T) {
	tx := &fakeTx{commitErr: errors.New("secret driver detail")}
	err := runInTx(context.Background(), beginWith(tx), 0, func(context.Context) error { return nil })
	require.Error(t, err)
	assert.ErrorIs(t, err, tx.commitErr)
	assert.NotContains(t, err.Error(), "secret")

	called := false
	err = runInTx(context.Background(), func(context.Context) (jpgx.Tx, error) {
		return nil, errors.New("dial")
	}, 0, func(context.Context) error { called = true; return nil })
	require.Error(t, err)
	assert.False(t, called)
}

func TestInTx_NestedRunsInASavepoint(t *testing.T) {
	outer := &fakeTx{}
	ctx := WithTx(context.Background(), outer)
	p := &Pool{} // no pool: a nested InTx must not take a connection
	err := p.InTx(ctx, func(inner context.Context) error {
		got, ok := TxFromContext(inner)
		require.True(t, ok)
		assert.Same(t, outer, got, "statements run on the outer transaction, inside the savepoint")
		assert.Same(t, outer, p.Querier(inner).(*fakeTx))
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"SAVEPOINT rho_kit_sp_1", "RELEASE SAVEPOINT rho_kit_sp_1"}, outer.stmts)
	assert.Zero(t, outer.commits+outer.rollbacks, "the outer owner ends its transaction")

	outer.stmts = nil
	boom := errors.New("boom")
	require.ErrorIs(t, p.InTx(ctx, func(context.Context) error { return boom }), boom)
	assert.Equal(t, []string{"SAVEPOINT rho_kit_sp_2", "ROLLBACK TO SAVEPOINT rho_kit_sp_2", "RELEASE SAVEPOINT rho_kit_sp_2"}, outer.stmts,
		"a failure rolls back to the savepoint")
	assert.Zero(t, outer.rollbacks, "and leaves the outer transaction to its owner")

	outer.stmts = nil
	assert.PanicsWithValue(t, "kaboom", func() {
		_ = p.InTx(ctx, func(context.Context) error { panic("kaboom") })
	})
	assert.Contains(t, outer.stmts, "ROLLBACK TO SAVEPOINT rho_kit_sp_3", "a panic rolls back to the savepoint")
}

// fn returning nil after a failed statement: the release fails, InTx rolls
// back to the savepoint and returns the release error.
func TestInTx_NestedFailedReleaseRollsBack(t *testing.T) {
	outer := &fakeTx{failRelease: true}
	ctx := WithTx(context.Background(), outer)
	err := (&Pool{}).InTx(ctx, func(context.Context) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "release savepoint")
	assert.Equal(t, []string{
		"SAVEPOINT rho_kit_sp_1", "RELEASE SAVEPOINT rho_kit_sp_1",
		"ROLLBACK TO SAVEPOINT rho_kit_sp_1", "RELEASE SAVEPOINT rho_kit_sp_1",
	}, outer.stmts)
}

func TestInTx_RefusesAnEndedTransaction(t *testing.T) {
	var kept context.Context
	require.NoError(t, runInTx(context.Background(), beginWith(&fakeTx{}), 0, func(ctx context.Context) error {
		kept = ctx
		return nil
	}))
	p := &Pool{}
	err := p.InTx(kept, func(context.Context) error { t.Fatal("ran on an ended transaction"); return nil })
	require.ErrorIs(t, err, ErrTxDone)
	assert.ErrorIs(t, err, jpgx.ErrTxClosed)

	q := p.Querier(kept)
	_, err = q.Exec(kept, "SELECT 1")
	require.ErrorIs(t, err, ErrTxDone)
	_, err = q.Query(kept, "SELECT 1")
	require.ErrorIs(t, err, ErrTxDone)
	require.ErrorIs(t, q.QueryRow(kept, "SELECT 1").Scan(), ErrTxDone)
}

func TestInTx_RefusesANestedCtxWhoseParentEnded(t *testing.T) {
	var kept context.Context
	p := &Pool{}
	require.NoError(t, runInTx(context.Background(), beginWith(&fakeTx{}), 0, func(ctx context.Context) error {
		return p.InTx(ctx, func(inner context.Context) error { kept = inner; return nil })
	}))
	require.ErrorIs(t, p.InTx(kept, func(context.Context) error { return nil }), ErrTxDone)
}

func TestInTx_RefusesConcurrentNestedUse(t *testing.T) {
	outer := &fakeTx{}
	ctx := WithTx(context.Background(), outer)
	p := &Pool{}
	err := p.InTx(ctx, func(context.Context) error {
		// A second nested InTx on the outer ctx while this one runs is
		// what a goroutine sharing ctx would do.
		return p.InTx(ctx, func(context.Context) error { t.Fatal("ran concurrently"); return nil })
	})
	require.ErrorIs(t, err, ErrTxConcurrentUse)
	assert.Contains(t, outer.stmts, "ROLLBACK TO SAVEPOINT rho_kit_sp_1")
	require.NoError(t, p.InTx(ctx, func(context.Context) error { return nil }), "free again once the nested one ended")
}

func TestInTx_RejectsInvalidUse(t *testing.T) {
	require.Error(t, (&Pool{}).InTx(context.Background(), nil))
	require.Error(t, (&Pool{}).InTx(context.Background(), func(context.Context) error { return nil }))
}

func TestAfterEnd_RunsAfterTheOutermostTransactionEnds(t *testing.T) {
	tx := &fakeTx{}
	p := &Pool{}
	var ran []string
	queue := func(ctx context.Context, name string, err error) {
		require.True(t, AfterEnd(ctx, func(ctx context.Context, _ bool) error {
			_, inTx := TxFromContext(ctx)
			assert.False(t, inTx, "runs outside the transaction")
			assert.Equal(t, 1, tx.commits+tx.rollbacks, "after the transaction ended")
			ran = append(ran, name)
			return err
		}))
	}
	require.NoError(t, runInTx(context.Background(), beginWith(tx), 0, func(ctx context.Context) error {
		queue(ctx, "outer", nil)
		return p.InTx(ctx, func(ctx context.Context) error {
			queue(ctx, "nested", nil)
			assert.Empty(t, ran, "not when the savepoint is released")
			return nil
		})
	}))
	assert.Equal(t, []string{"outer", "nested"}, ran)
	assert.Equal(t, 1, tx.commits)
}

func TestAfterEnd_RunsOnRollbackAndReportsItsError(t *testing.T) {
	boom, late := errors.New("boom"), errors.New("late")
	tx := &fakeTx{}
	ran := false
	err := runInTx(context.Background(), beginWith(tx), 0, func(ctx context.Context) error {
		require.True(t, AfterEnd(ctx, func(context.Context, bool) error { ran = true; return late }))
		return boom
	})
	require.ErrorIs(t, err, boom)
	require.ErrorIs(t, err, late)
	assert.True(t, ran)
	assert.Equal(t, 1, tx.rollbacks)

	ran = false
	assert.Panics(t, func() {
		_ = runInTx(context.Background(), beginWith(&fakeTx{}), 0, func(ctx context.Context) error {
			AfterEnd(ctx, func(context.Context, bool) error { ran = true; return nil })
			panic("kaboom")
		})
	})
	assert.True(t, ran, "also before a panic is re-raised")
}

func TestAfterEnd_RefusesWithoutAnOwnedTransaction(t *testing.T) {
	fn := func(context.Context, bool) error { return nil }
	assert.False(t, AfterEnd(context.Background(), fn), "no transaction")
	ext := WithTx(context.Background(), &fakeTx{})
	assert.False(t, AfterEnd(ext, fn), "a transaction from WithTx has no owner here")
	require.NoError(t, (&Pool{}).InTx(ext, func(ctx context.Context) error {
		assert.False(t, AfterEnd(ctx, fn), "nor a savepoint of it")
		return nil
	}))
	var kept context.Context
	require.NoError(t, runInTx(context.Background(), beginWith(&fakeTx{}), 0, func(ctx context.Context) error {
		kept = ctx
		return nil
	}))
	assert.False(t, AfterEnd(kept, fn), "an ended transaction")
}

func TestAfterEnd_GivesEachFunctionADeadline(t *testing.T) {
	var deadline time.Time
	require.NoError(t, runInTx(context.Background(), beginWith(&fakeTx{}), time.Second, func(ctx context.Context) error {
		require.True(t, AfterEnd(ctx, func(ctx context.Context, _ bool) error {
			var ok bool
			deadline, ok = ctx.Deadline()
			assert.True(t, ok)
			return nil
		}))
		return nil
	}))
	assert.WithinDuration(t, time.Now().Add(time.Second), deadline, time.Second)
}

// A function queued after the queue was drained would never run, so
// AfterEnd refuses it and the caller does the work itself.
func TestAfterEnd_RefusesOnceTheQueueRan(t *testing.T) {
	s := &txState{tx: &fakeTx{}, owned: true}
	ctx := context.WithValue(context.Background(), txCtxKey{}, s)
	require.True(t, AfterEnd(ctx, func(context.Context, bool) error { return nil }))
	require.NoError(t, s.runAfterEnd(context.Background(), true))
	assert.False(t, AfterEnd(ctx, func(context.Context, bool) error { t.Fatal("lost"); return nil }),
		"the transaction is not marked ended yet, but its queue already ran")
}

func TestBeforeCommit_RunsInTheTransactionRightBeforeCommit(t *testing.T) {
	tx := &fakeTx{}
	p := &Pool{}
	var ran []string
	require.NoError(t, runInTx(context.Background(), beginWith(tx), 0, func(ctx context.Context) error {
		require.True(t, BeforeCommit(ctx, func(ctx context.Context) error {
			assert.Zero(t, tx.commits, "before COMMIT")
			_, err := p.Querier(ctx).Exec(ctx, "SELECT 'last'")
			require.NoError(t, err, "the transaction is still open")
			ran = append(ran, "first")
			require.True(t, BeforeCommit(ctx, func(context.Context) error { ran = append(ran, "queued by first"); return nil }))
			return nil
		}))
		require.NoError(t, p.InTx(ctx, func(ctx context.Context) error {
			require.True(t, BeforeCommit(ctx, func(context.Context) error { ran = append(ran, "nested"); return nil }))
			return nil
		}))
		boom := errors.New("boom")
		require.ErrorIs(t, p.InTx(ctx, func(ctx context.Context) error {
			require.True(t, BeforeCommit(ctx, func(context.Context) error { t.Fatal("its savepoint rolled back"); return nil }))
			return boom
		}), boom)
		assert.Empty(t, ran, "not before fn returns")
		return nil
	}))
	assert.Equal(t, []string{"first", "nested", "queued by first"}, ran)
	assert.Equal(t, 1, tx.commits)
}

func TestBeforeCommit_ErrorRollsBackAndSkipsTheRest(t *testing.T) {
	tx := &fakeTx{}
	boom := errors.New("boom")
	var committed []bool
	err := runInTx(context.Background(), beginWith(tx), 0, func(ctx context.Context) error {
		require.True(t, BeforeCommit(ctx, func(context.Context) error { return boom }))
		require.True(t, BeforeCommit(ctx, func(context.Context) error { t.Fatal("ran after an error"); return nil }))
		require.True(t, AfterEnd(ctx, func(_ context.Context, c bool) error { committed = append(committed, c); return nil }))
		return nil
	})
	require.ErrorIs(t, err, boom)
	assert.Equal(t, 1, tx.rollbacks)
	assert.Zero(t, tx.commits)
	assert.Equal(t, []bool{false}, committed, "AfterEnd learns the rollback")

	require.NoError(t, runInTx(context.Background(), beginWith(&fakeTx{}), 0, func(ctx context.Context) error {
		require.True(t, AfterEnd(ctx, func(_ context.Context, c bool) error { committed = append(committed, c); return nil }))
		return nil
	}))
	assert.Equal(t, []bool{false, true}, committed, "and the commit")
}

func TestBeforeCommit_RefusesWithoutAnOpenOwnedTransaction(t *testing.T) {
	fn := func(context.Context) error { return nil }
	assert.False(t, BeforeCommit(context.Background(), fn))
	assert.False(t, BeforeCommit(WithTx(context.Background(), &fakeTx{}), fn))
	var kept context.Context
	require.NoError(t, runInTx(context.Background(), beginWith(&fakeTx{}), 0, func(ctx context.Context) error {
		kept = ctx
		return nil
	}))
	assert.False(t, BeforeCommit(kept, fn), "commit began")
}

func TestBeforeCommitLast_RunsAfterAllOtherBeforeCommitWork(t *testing.T) {
	var ran []string
	require.NoError(t, runInTx(context.Background(), beginWith(&fakeTx{}), 0, func(ctx context.Context) error {
		require.True(t, BeforeCommitLast(ctx, func(ctx context.Context) error {
			ran = append(ran, "last")
			assert.False(t, BeforeCommit(ctx, func(context.Context) error { return nil }), "no work after the last phase began")
			return nil
		}))
		require.True(t, BeforeCommit(ctx, func(ctx context.Context) error {
			ran = append(ran, "work")
			require.True(t, BeforeCommit(ctx, func(context.Context) error { ran = append(ran, "work queued by work"); return nil }))
			return nil
		}))
		return nil
	}))
	assert.Equal(t, []string{"work", "work queued by work", "last"}, ran)
}

// A COMMIT that fails, as when the connection is lost and its outcome is
// unknown, counts as not committed.
func TestAfterEnd_FailedCommitIsNotCommitted(t *testing.T) {
	tx := &fakeTx{commitErr: errors.New("connection lost")}
	var committed []bool
	err := runInTx(context.Background(), beginWith(tx), 0, func(ctx context.Context) error {
		require.True(t, AfterEnd(ctx, func(_ context.Context, c bool) error { committed = append(committed, c); return nil }))
		return nil
	})
	require.ErrorIs(t, err, tx.commitErr)
	assert.Equal(t, []bool{false}, committed)
}

// A rolled-back savepoint drops what it queued for the last phase too,
// and keeps what was queued before it.
func TestBeforeCommitLast_DroppedWithARolledBackSavepoint(t *testing.T) {
	var ran []string
	p := &Pool{}
	boom := errors.New("boom")
	require.NoError(t, runInTx(context.Background(), beginWith(&fakeTx{}), 0, func(ctx context.Context) error {
		require.True(t, BeforeCommitLast(ctx, func(context.Context) error { ran = append(ran, "before the savepoint"); return nil }))
		require.ErrorIs(t, p.InTx(ctx, func(ctx context.Context) error {
			require.True(t, BeforeCommitLast(ctx, func(context.Context) error { ran = append(ran, "rolled back"); return nil }))
			return boom
		}), boom)
		require.True(t, BeforeCommitLast(ctx, func(context.Context) error { ran = append(ran, "after the savepoint"); return nil }))
		return nil
	}))
	assert.Equal(t, []string{"before the savepoint", "after the savepoint"}, ran)
}

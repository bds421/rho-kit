package pgx

import (
	"context"
	"errors"
	"testing"

	jpgx "github.com/jackc/pgx/v5"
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
	savepoints         []*fakeTx
}

// Begin opens a savepoint on the same connection.
func (f *fakeTx) Begin(context.Context) (jpgx.Tx, error) {
	if f.closed {
		return nil, jpgx.ErrTxClosed
	}
	sp := &fakeTx{conn: f.conn}
	f.savepoints = append(f.savepoints, sp)
	return sp, nil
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
	err := runInTx(context.Background(), nil, beginWith(tx), func(ctx context.Context) error {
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
	err := runInTx(context.Background(), nil, beginWith(tx), func(context.Context) error { return boom })
	require.ErrorIs(t, err, boom)
	assert.Zero(t, tx.commits)
	assert.Equal(t, 1, tx.rollbacks)
}

func TestRunInTx_RollsBackAndRepanics(t *testing.T) {
	tx := &fakeTx{}
	assert.PanicsWithValue(t, "kaboom", func() {
		_ = runInTx(context.Background(), nil, beginWith(tx), func(context.Context) error { panic("kaboom") })
	})
	assert.Zero(t, tx.commits)
	assert.Equal(t, 1, tx.rollbacks)
}

func TestRunInTx_CommitAndBeginErrors(t *testing.T) {
	tx := &fakeTx{commitErr: errors.New("secret driver detail")}
	err := runInTx(context.Background(), nil, beginWith(tx), func(context.Context) error { return nil })
	require.Error(t, err)
	assert.ErrorIs(t, err, tx.commitErr)
	assert.NotContains(t, err.Error(), "secret")

	called := false
	err = runInTx(context.Background(), nil, func(context.Context) (jpgx.Tx, error) {
		return nil, errors.New("dial")
	}, func(context.Context) error { called = true; return nil })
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
		require.Len(t, outer.savepoints, 1)
		assert.Same(t, outer.savepoints[0], got)
		assert.Same(t, outer.savepoints[0], p.Querier(inner).(*fakeTx))
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, outer.savepoints[0].commits, "success releases the savepoint")
	assert.Zero(t, outer.commits+outer.rollbacks, "the outer owner ends its transaction")

	boom := errors.New("boom")
	require.ErrorIs(t, p.InTx(ctx, func(context.Context) error { return boom }), boom)
	require.Len(t, outer.savepoints, 2)
	assert.Equal(t, 1, outer.savepoints[1].rollbacks, "a failure rolls back to the savepoint")
	assert.Zero(t, outer.rollbacks, "and leaves the outer transaction to its owner")
}

func TestInTx_RefusesAnEndedTransaction(t *testing.T) {
	var kept context.Context
	require.NoError(t, runInTx(context.Background(), nil, beginWith(&fakeTx{}), func(ctx context.Context) error {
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
	require.NoError(t, runInTx(context.Background(), nil, beginWith(&fakeTx{}), func(ctx context.Context) error {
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
	assert.Equal(t, 1, outer.savepoints[0].rollbacks)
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
		require.True(t, AfterEnd(ctx, func(ctx context.Context) error {
			_, inTx := TxFromContext(ctx)
			assert.False(t, inTx, "runs outside the transaction")
			assert.Equal(t, 1, tx.commits+tx.rollbacks, "after the transaction ended")
			ran = append(ran, name)
			return err
		}))
	}
	require.NoError(t, runInTx(context.Background(), nil, beginWith(tx), func(ctx context.Context) error {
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
	err := runInTx(context.Background(), nil, beginWith(tx), func(ctx context.Context) error {
		require.True(t, AfterEnd(ctx, func(context.Context) error { ran = true; return late }))
		return boom
	})
	require.ErrorIs(t, err, boom)
	require.ErrorIs(t, err, late)
	assert.True(t, ran)
	assert.Equal(t, 1, tx.rollbacks)

	ran = false
	assert.Panics(t, func() {
		_ = runInTx(context.Background(), nil, beginWith(&fakeTx{}), func(ctx context.Context) error {
			AfterEnd(ctx, func(context.Context) error { ran = true; return nil })
			panic("kaboom")
		})
	})
	assert.True(t, ran, "also before a panic is re-raised")
}

func TestAfterEnd_RefusesWithoutAnOwnedTransaction(t *testing.T) {
	fn := func(context.Context) error { return nil }
	assert.False(t, AfterEnd(context.Background(), fn), "no transaction")
	ext := WithTx(context.Background(), &fakeTx{})
	assert.False(t, AfterEnd(ext, fn), "a transaction from WithTx has no owner here")
	require.NoError(t, (&Pool{}).InTx(ext, func(ctx context.Context) error {
		assert.False(t, AfterEnd(ctx, fn), "nor a savepoint of it")
		return nil
	}))
	var kept context.Context
	require.NoError(t, runInTx(context.Background(), nil, beginWith(&fakeTx{}), func(ctx context.Context) error {
		kept = ctx
		return nil
	}))
	assert.False(t, AfterEnd(kept, fn), "an ended transaction")
}

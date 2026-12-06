//go:build integration

package sqldbpgx

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kitpgx "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
)

// txPool connects a pool that refuses nested acquires, with a table.
func txPool(t *testing.T) *kitpgx.Pool {
	t.Helper()
	pool, err := kitpgx.Connect(t.Context(), kitpgx.Config{
		DSN: startPostgres(t), AllowPlaintextLoopbackForTests: true, RefuseNestedAcquire: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	_, err = pool.Pool().Exec(t.Context(), "CREATE TABLE tx_items (name TEXT PRIMARY KEY)")
	require.NoError(t, err)
	return pool
}

func insertItem(ctx context.Context, pool *kitpgx.Pool, name string) error {
	_, err := pool.Querier(ctx).Exec(ctx, "INSERT INTO tx_items (name) VALUES ($1)", name)
	return err
}

func itemExists(t *testing.T, pool *kitpgx.Pool, name string) bool {
	t.Helper()
	var n int
	require.NoError(t, pool.Pool().QueryRow(t.Context(), "SELECT count(*) FROM tx_items WHERE name = $1", name).Scan(&n))
	return n == 1
}

// TestInTx_CommitRollbackPanic drives Pool.InTx against PostgreSQL.
func TestInTx_CommitRollbackPanic(t *testing.T) {
	pool := txPool(t)
	ctx := t.Context()

	require.NoError(t, pool.InTx(ctx, func(ctx context.Context) error { return insertItem(ctx, pool, "committed") }))
	assert.True(t, itemExists(t, pool, "committed"))

	boom := errors.New("boom")
	err := pool.InTx(ctx, func(ctx context.Context) error {
		require.NoError(t, insertItem(ctx, pool, "rolled-back"))
		return boom
	})
	require.ErrorIs(t, err, boom)
	assert.False(t, itemExists(t, pool, "rolled-back"))

	assert.Panics(t, func() {
		_ = pool.InTx(ctx, func(ctx context.Context) error {
			require.NoError(t, insertItem(ctx, pool, "panicked"))
			panic("kaboom")
		})
	})
	assert.False(t, itemExists(t, pool, "panicked"))
}

// TestInTx_NestedSavepoint shows a nested InTx: its writes commit with the
// outer transaction, a failure undoes only its own, and a failed statement
// in it leaves the outer transaction usable.
func TestInTx_NestedSavepoint(t *testing.T) {
	pool := txPool(t)
	ctx := t.Context()
	boom := errors.New("boom")

	require.NoError(t, pool.InTx(ctx, func(ctx context.Context) error {
		require.NoError(t, insertItem(ctx, pool, "outer"))
		require.NoError(t, pool.InTx(ctx, func(ctx context.Context) error { return insertItem(ctx, pool, "inner") }))
		require.ErrorIs(t, pool.InTx(ctx, func(ctx context.Context) error {
			require.NoError(t, insertItem(ctx, pool, "inner-failed"))
			return boom
		}), boom)
		// A duplicate key aborts the savepoint only.
		require.Error(t, pool.InTx(ctx, func(ctx context.Context) error { return insertItem(ctx, pool, "outer") }))
		return insertItem(ctx, pool, "after")
	}))
	for name, want := range map[string]bool{"outer": true, "inner": true, "inner-failed": false, "after": true} {
		assert.Equal(t, want, itemExists(t, pool, name), name)
	}

	// The outer rollback undoes a released savepoint.
	require.ErrorIs(t, pool.InTx(ctx, func(ctx context.Context) error {
		require.NoError(t, pool.InTx(ctx, func(ctx context.Context) error { return insertItem(ctx, pool, "joined") }))
		return boom
	}), boom)
	assert.False(t, itemExists(t, pool, "joined"))
}

// TestInTx_EndedTransaction refuses a ctx kept past its transaction.
func TestInTx_EndedTransaction(t *testing.T) {
	pool := txPool(t)
	var kept context.Context
	require.NoError(t, pool.InTx(t.Context(), func(ctx context.Context) error { kept = ctx; return nil }))
	require.ErrorIs(t, insertItem(kept, pool, "late"), kitpgx.ErrTxDone)
	require.ErrorIs(t, pool.InTx(kept, func(ctx context.Context) error { return insertItem(ctx, pool, "late") }), kitpgx.ErrTxDone)
	assert.False(t, itemExists(t, pool, "late"))
}

// TestRefuseNestedAcquire fails a second connection taken inside a
// transaction at once, and leaves acquires outside one alone.
func TestRefuseNestedAcquire(t *testing.T) {
	pool := txPool(t)
	ctx := t.Context()

	err := pool.InTx(ctx, func(ctx context.Context) error {
		_, err := pool.Pool().Exec(ctx, "INSERT INTO tx_items (name) VALUES ('nested')")
		return err
	})
	require.ErrorIs(t, err, kitpgx.ErrNestedAcquire)
	assert.Contains(t, err.Error(), "TestRefuseNestedAcquire", "names the caller")
	assert.False(t, itemExists(t, pool, "nested"))

	require.NoError(t, pool.Notify(ctx, "tx_items", ""), "outside a transaction")
	require.NoError(t, pool.InTx(ctx, func(ctx context.Context) error {
		return pool.Notify(ctx, "tx_items", "")
	}), "Notify runs in the transaction")
}

// A nested fn that swallows a failed statement and returns nil: the
// release fails, InTx rolls back to the savepoint and returns that error,
// and the outer transaction goes on and commits.
func TestInTx_NestedSwallowedFailureLeavesTheOuterUsable(t *testing.T) {
	pool := txPool(t)
	ctx := t.Context()
	require.NoError(t, insertItem(ctx, pool, "taken"))

	require.NoError(t, pool.InTx(ctx, func(ctx context.Context) error {
		err := pool.InTx(ctx, func(ctx context.Context) error {
			require.NoError(t, insertItem(ctx, pool, "inner"))
			_ = insertItem(ctx, pool, "taken") // a unique violation, ignored
			return nil
		})
		require.Error(t, err, "the inner work did not happen")
		return insertItem(ctx, pool, "outer-after")
	}))
	assert.True(t, itemExists(t, pool, "outer-after"))
	assert.False(t, itemExists(t, pool, "inner"), "rolled back with its savepoint")
}

// A panic inside a nested InTx rolls back its savepoint; the outer stays
// usable, then rolls back as the panic passes, which surfaces once.
func TestInTx_NestedPanic(t *testing.T) {
	pool := txPool(t)
	ctx := t.Context()
	assert.PanicsWithValue(t, "kaboom", func() {
		_ = pool.InTx(ctx, func(ctx context.Context) error {
			require.NoError(t, insertItem(ctx, pool, "outer"))
			defer func() {
				r := recover()
				require.NoError(t, insertItem(ctx, pool, "outer-after-panic"), "the outer is usable")
				panic(r)
			}()
			return pool.InTx(ctx, func(ctx context.Context) error {
				require.NoError(t, insertItem(ctx, pool, "inner"))
				panic("kaboom")
			})
		})
	})
	for _, name := range []string{"outer", "inner", "outer-after-panic"} {
		assert.False(t, itemExists(t, pool, name), name)
	}
}

//go:build integration

package sqldbpgx

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kitpgx "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
)

// twoPools connects a requests pool and a relay pool to one database with
// the tx_items table; both refuse nested acquires.
func twoPools(t *testing.T) (requests, relay *kitpgx.Pool) {
	t.Helper()
	dsn := startPostgres(t)
	connect := func() *kitpgx.Pool {
		pool, err := kitpgx.Connect(t.Context(), kitpgx.Config{
			DSN: dsn, AllowPlaintextLoopbackForTests: true, RefuseNestedAcquire: true,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pool.Close() })
		return pool
	}
	requests, relay = connect(), connect()
	_, err := requests.Pool().Exec(t.Context(), "CREATE TABLE tx_items (name TEXT PRIMARY KEY)")
	require.NoError(t, err)
	return requests, relay
}

// acquires returns how many connections each pool handed out so far.
func acquires(requests, relay *kitpgx.Pool) (int64, int64) {
	return requests.Pool().Stat().AcquireCount(), relay.Pool().Stat().AcquireCount()
}

// TestWithPool_TakesAnotherPoolsStore: a store built on the requests pool
// queries and begins its transactions on the pool ctx names.
func TestWithPool_TakesAnotherPoolsStore(t *testing.T) {
	requests, relay := twoPools(t)
	ctx := kitpgx.WithPool(t.Context(), requests, relay)
	reqBefore, relayBefore := acquires(requests, relay)

	require.NoError(t, insertItem(ctx, requests, "queried"))
	require.NoError(t, requests.InTx(ctx, func(ctx context.Context) error {
		return insertItem(ctx, requests, "in-tx")
	}))

	reqAfter, relayAfter := acquires(requests, relay)
	assert.Equal(t, reqBefore, reqAfter, "the requests pool handed out no connection")
	assert.Equal(t, relayBefore+2, relayAfter, "the relay pool served the query and the transaction")
	assert.True(t, itemExists(t, requests, "queried"))
	assert.True(t, itemExists(t, requests, "in-tx"))
}

// TestWithPool_TransactionInContextWins: inside a transaction, a ctx that
// names another pool still runs on the transaction, which neither moves
// nor takes a second connection.
func TestWithPool_TransactionInContextWins(t *testing.T) {
	requests, relay := twoPools(t)
	ctx := t.Context()
	_, relayBefore := acquires(requests, relay)

	err := requests.InTx(ctx, func(ctx context.Context) error {
		named := kitpgx.WithPool(ctx, requests, relay)
		require.NoError(t, insertItem(named, requests, "store"))
		require.NoError(t, relay.InTx(named, func(ctx context.Context) error {
			return insertItem(ctx, relay, "nested")
		}))
		return context.Canceled // roll back: both writes were in the transaction
	})
	require.ErrorIs(t, err, context.Canceled)

	_, relayAfter := acquires(requests, relay)
	assert.Equal(t, relayBefore, relayAfter, "the relay pool handed out no connection")
	assert.False(t, itemExists(t, requests, "store"))
	assert.False(t, itemExists(t, requests, "nested"))
}

// TestWithPool_NestedInTxStaysOnOneConnection: under WithPool a nested InTx
// runs on the outer transaction's connection, and a second connection of
// the relay pool taken inside it is refused.
func TestWithPool_NestedInTxStaysOnOneConnection(t *testing.T) {
	requests, relay := twoPools(t)
	ctx := kitpgx.WithPool(t.Context(), requests, relay)
	backend := func(ctx context.Context) int32 {
		var pid int32
		require.NoError(t, requests.Querier(ctx).QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))
		return pid
	}

	require.NoError(t, requests.InTx(ctx, func(ctx context.Context) error {
		outer := backend(ctx)
		require.NoError(t, requests.InTx(ctx, func(ctx context.Context) error {
			assert.Equal(t, outer, backend(ctx), "the nested InTx shares the connection")
			return nil
		}))
		_, err := relay.Pool().Exec(ctx, "SELECT 1")
		require.ErrorIs(t, err, kitpgx.ErrNestedAcquire, "the relay pool's guard refuses a second connection")
		return nil
	}))
}

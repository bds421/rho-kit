package pgx

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWithPool_RedirectsOnlyTheNamedPool(t *testing.T) {
	requests := &Pool{pool: &pgxpool.Pool{}}
	relay := &Pool{pool: &pgxpool.Pool{}}
	other := &Pool{pool: &pgxpool.Pool{}}
	ctx := t.Context()
	named := WithPool(ctx, requests, relay)

	assert.Same(t, requests.pool, requests.Querier(ctx))
	assert.Same(t, relay.pool, requests.Querier(named), "requests' queries run on relay")
	assert.Same(t, other.pool, other.Querier(named), "another pool is not redirected")
	assert.Same(t, relay.pool, relay.Querier(named))

	both := WithPool(named, other, relay)
	assert.Same(t, relay.pool, requests.Querier(both), "an earlier redirect still holds")
	assert.Same(t, relay.pool, other.Querier(both))

	assert.Same(t, ctx, WithPool(ctx, nil, relay))
	assert.Same(t, ctx, WithPool(ctx, requests, nil))
	assert.Same(t, ctx, WithPool(ctx, relay, relay))
}

func TestWithPool_TransactionInContextWins(t *testing.T) {
	requests := &Pool{pool: &pgxpool.Pool{}}
	relay := &Pool{pool: &pgxpool.Pool{}}
	tx := &fakeTx{}
	inTx := WithPool(WithTx(t.Context(), tx), requests, relay)
	assert.Same(t, tx, requests.Querier(inTx))
	assert.Same(t, tx, relay.Querier(inTx))
}

func TestWithPool_NestedInTxStaysInTheTransaction(t *testing.T) {
	requests := &Pool{}
	relay := &Pool{} // no pool: anything but a savepoint would fail
	tx := &fakeTx{}
	ctx := WithPool(WithTx(t.Context(), tx), requests, relay)
	require.NoError(t, requests.InTx(ctx, func(ctx context.Context) error {
		got, ok := TxFromContext(ctx)
		assert.True(t, ok)
		assert.Same(t, tx, got)
		return nil
	}))
	assert.Contains(t, tx.stmts[0], "SAVEPOINT", "the nested InTx runs in a savepoint of ctx's transaction")
}

func TestWithPool_InTxAndNotifyBeginOnTheTargetPool(t *testing.T) {
	requests := &Pool{pool: &pgxpool.Pool{}}
	closed := &Pool{}
	ctx := WithPool(t.Context(), requests, closed)
	require.ErrorContains(t, requests.InTx(ctx, func(context.Context) error { return nil }),
		"closed or uninitialised pool", "InTx begins on the target pool")
	require.ErrorContains(t, requests.Notify(ctx, "c", ""), "pool is closed", "Notify routes before its check")
}

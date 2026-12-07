package pgx

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWithPool_QuerierUsesTheContextsPool(t *testing.T) {
	requests := &Pool{pool: &pgxpool.Pool{}}
	relay := &Pool{pool: &pgxpool.Pool{}}
	ctx := t.Context()

	assert.Same(t, requests.pool, requests.Querier(ctx))
	assert.Same(t, relay.pool, requests.Querier(WithPool(ctx, relay)), "the ctx's pool")
	assert.Same(t, ctx, WithPool(ctx, nil), "a nil pool leaves ctx as it is")

	tx := &fakeTx{}
	inTx := WithPool(WithTx(ctx, tx), relay)
	assert.Same(t, tx, requests.Querier(inTx), "a transaction in ctx wins")
	assert.Same(t, tx, relay.Querier(inTx))
}

func TestWithPool_NestedInTxStaysInTheTransaction(t *testing.T) {
	relay := &Pool{} // no pool: anything but a savepoint would fail
	tx := &fakeTx{}
	ctx := WithPool(WithTx(t.Context(), tx), relay)
	require.NoError(t, (&Pool{}).InTx(ctx, func(ctx context.Context) error {
		got, ok := TxFromContext(ctx)
		assert.True(t, ok)
		assert.Same(t, tx, got)
		return nil
	}))
	assert.Contains(t, tx.stmts[0], "SAVEPOINT", "the nested InTx runs in a savepoint of ctx's transaction")
}

func TestWithPool_InTxOnAClosedContextPoolFails(t *testing.T) {
	requests := &Pool{pool: &pgxpool.Pool{}}
	err := requests.InTx(WithPool(t.Context(), &Pool{}), func(context.Context) error { return nil })
	require.ErrorContains(t, err, "closed or uninitialised pool", "InTx begins on the ctx's pool, not on requests")
}

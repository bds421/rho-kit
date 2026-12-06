package pgx

import (
	"context"
	"errors"
	"testing"

	jpgx "github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// guardedConfig returns hooks with the guard installed over a PrepareConn
// that counts its calls, and two connections the pool opened.
func guardedConfig(t *testing.T) (*pgxpool.Config, *int, *jpgx.Conn, *jpgx.Conn) {
	t.Helper()
	prepared := 0
	pcfg := &pgxpool.Config{PrepareConn: func(context.Context, *jpgx.Conn) (bool, error) {
		prepared++
		return true, nil
	}}
	(&nestedAcquireGuard{}).install(pcfg)
	held, free := new(jpgx.Conn), new(jpgx.Conn)
	require.NoError(t, pcfg.AfterConnect(context.Background(), held))
	require.NoError(t, pcfg.AfterConnect(context.Background(), free))
	return pcfg, &prepared, held, free
}

func TestNestedAcquireGuard_RefusesAnAcquireInsideATransaction(t *testing.T) {
	pcfg, prepared, held, free := guardedConfig(t)
	ctx := WithTx(context.Background(), &fakeTx{conn: held})

	ok, err := pcfg.PrepareConn(ctx, free)
	require.ErrorIs(t, err, ErrNestedAcquire)
	assert.True(t, ok, "the connection goes back to the pool")
	assert.Contains(t, err.Error(), "TestNestedAcquireGuard_RefusesAnAcquireInsideATransaction", "names the caller")
	assert.Zero(t, *prepared)

	// Inside a nested InTx the savepoint is on the same connection.
	require.NoError(t, (&Pool{}).InTx(ctx, func(inner context.Context) error {
		_, err := pcfg.PrepareConn(inner, free)
		assert.ErrorIs(t, err, ErrNestedAcquire)
		return nil
	}))
}

func TestNestedAcquireGuard_AllowsAcquiresOutsideAnOpenTransaction(t *testing.T) {
	pcfg, prepared, held, free := guardedConfig(t)

	cases := map[string]context.Context{
		"no transaction": context.Background(),
		"another pool's transaction": WithTx(context.Background(),
			&fakeTx{conn: new(jpgx.Conn)}),
	}
	var ended context.Context
	require.NoError(t, runInTx(context.Background(), nil, beginWith(&fakeTx{conn: held}), func(ctx context.Context) error {
		ended = ctx
		return nil
	}))
	cases["an ended transaction"] = ended
	for name, ctx := range cases {
		ok, err := pcfg.PrepareConn(ctx, free)
		require.NoError(t, err, name)
		assert.True(t, ok, name)
	}
	ok, err := pcfg.PrepareConn(WithTx(context.Background(), &fakeTx{conn: held}), held)
	require.NoError(t, err, "the transaction's own connection is back in the pool")
	assert.True(t, ok)
	assert.Equal(t, 4, *prepared, "the caller's PrepareConn still runs")

	pcfg.BeforeClose(held)
	_, err = pcfg.PrepareConn(WithTx(context.Background(), &fakeTx{conn: held}), free)
	require.NoError(t, err, "a closed connection is no longer the pool's")
}

func TestNestedAcquireGuard_KeepsHooksAlreadySet(t *testing.T) {
	boom := errors.New("boom")
	closed := 0
	pcfg := &pgxpool.Config{
		AfterConnect: func(context.Context, *jpgx.Conn) error { return boom },
		BeforeClose:  func(*jpgx.Conn) { closed++ },
	}
	(&nestedAcquireGuard{}).install(pcfg)
	require.ErrorIs(t, pcfg.AfterConnect(context.Background(), new(jpgx.Conn)), boom)
	pcfg.BeforeClose(new(jpgx.Conn))
	assert.Equal(t, 1, closed)
	ok, err := pcfg.PrepareConn(context.Background(), new(jpgx.Conn))
	require.NoError(t, err)
	assert.True(t, ok)
}

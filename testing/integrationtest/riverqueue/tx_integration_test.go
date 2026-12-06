//go:build integration

package riverqueue_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/data/queue/riverqueue/v2/periodic"
	kitpgx "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
)

// River inserts in the transaction ctx carries, also in a nested one's
// savepoint, without a second connection: the job exists once the
// outermost transaction commits and not after it rolls back.
func TestIntegration_InsertTxJoinsTheTransactionInContext(t *testing.T) {
	pool, err := kitpgx.Connect(t.Context(), kitpgx.Config{
		DSN: startPostgres(t), AllowPlaintextLoopbackForTests: true, RefuseNestedAcquire: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	migrateRiver(t, pool.Pool())
	inserter, err := periodic.New(periodic.Options{Schema: "public", MaxAttempts: 1}).InsertOnly(pool.Pool(), slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	enqueue := func(ctx context.Context, text string) error {
		return pool.InTx(ctx, func(ctx context.Context) error {
			tx, _ := kitpgx.TxFromContext(ctx)
			_, err := inserter.InsertTx(ctx, tx, answerArgs{Text: text}, nil)
			return err
		})
	}
	jobs := func() int {
		var n int
		require.NoError(t, pool.Pool().QueryRow(t.Context(), "SELECT count(*) FROM river_job").Scan(&n))
		return n
	}

	require.NoError(t, pool.InTx(t.Context(), func(ctx context.Context) error { return enqueue(ctx, "committed") }))
	require.Equal(t, 1, jobs())

	boom := errors.New("boom")
	require.ErrorIs(t, pool.InTx(t.Context(), func(ctx context.Context) error {
		require.NoError(t, enqueue(ctx, "rolled back"))
		return boom
	}), boom)
	require.Equal(t, 1, jobs())
}

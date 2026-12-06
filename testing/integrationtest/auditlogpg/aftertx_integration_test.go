//go:build integration

package auditlogpg

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kitpgx "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
	postgresstore "github.com/bds421/rho-kit/observability/auditlog/postgres/v2"
	"github.com/bds421/rho-kit/observability/v2/auditlog"
)

// Inside kit InTx a refusal or failure is appended right after the
// transaction ends, on commit and on rollback, without a second connection
// while it is open; the pool refuses nested acquires, so one would fail
// the transaction. A refusal logged after the joined success no longer
// meets the held chain lock. The chain verifies.
func TestPostgres_RefusalsAppendAfterTheTransactionEnds(t *testing.T) {
	ctx := context.Background()
	dsn := startPostgres(t)
	openAndMigrate(t, dsn)
	pool, err := kitpgx.Connect(ctx, kitpgx.Config{DSN: dsn, AllowPlaintextLoopbackForTests: true, RefuseNestedAcquire: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	logger := newLogger(t, pool.Pool())
	defer func() { _ = logger.Close() }()

	change := func(ctx context.Context, name string, fail error) error {
		return pool.InTx(ctx, func(ctx context.Context) error {
			tx, _ := kitpgx.TxFromContext(ctx)
			joined := postgresstore.WithTx(ctx, tx)
			require.NoError(t, logger.LogE(joined, event(name+".denied", auditlog.StatusDenied)))
			require.NoError(t, logger.LogE(joined, event(name+".done", auditlog.StatusSuccess)))
			require.NoError(t, logger.LogE(joined, event(name+".failed", auditlog.StatusFailure)), "queued, not ErrChainHeld")
			assert.NotContains(t, actions(t, logger), name+".denied", "not before the transaction ends")
			return fail
		})
	}

	boom := errors.New("boom")
	err = change(ctx, "rolled_back", boom)
	require.ErrorIs(t, err, boom)
	require.NotErrorIs(t, err, kitpgx.ErrNestedAcquire)
	require.NoError(t, change(ctx, "committed", nil))

	assert.ElementsMatch(t, []string{
		"rolled_back.denied", "rolled_back.failed",
		"committed.denied", "committed.done", "committed.failed",
	}, actions(t, logger))
	require.NoError(t, logger.VerifyChain(ctx))
}

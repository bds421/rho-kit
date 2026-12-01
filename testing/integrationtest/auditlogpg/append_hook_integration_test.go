//go:build integration

package auditlogpg

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	postgresstore "github.com/bds421/rho-kit/observability/auditlog/postgres/v2"
	"github.com/bds421/rho-kit/observability/v2/auditlog"
)

// The hook's write commits with the entry, in the Store's own transaction
// and in a joined one, and a failing hook rolls the entry back.
func TestPostgres_AppendHookCommitsWithTheEntry(t *testing.T) {
	ctx := context.Background()
	pool := openAndMigrate(t, startPostgres(t))
	_, err := pool.Exec(ctx, "CREATE TABLE told (event_id text PRIMARY KEY)")
	require.NoError(t, err)
	errRefused := errors.New("refused")
	logger := newLogger(t, pool, postgresstore.WithAppendHook(func(ctx context.Context, tx pgx.Tx, e auditlog.Event) error {
		if e.Action == "change.refused" {
			return errRefused
		}
		_, err := tx.Exec(ctx, "INSERT INTO told (event_id) VALUES ($1)", e.ID)
		return err
	}))
	defer func() { _ = logger.Close() }()

	require.NoError(t, logger.LogE(ctx, event("change.own", auditlog.StatusSuccess)))
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return logger.LogE(postgresstore.WithTx(ctx, tx), event("change.joined", auditlog.StatusSuccess))
	}))
	require.ErrorIs(t, logger.LogE(ctx, event("change.refused", auditlog.StatusSuccess)), errRefused)

	assert.Equal(t, []string{"change.joined", "change.own"}, actions(t, logger))
	var told int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM told t JOIN audit_log_events e ON e.id = t.event_id").Scan(&told))
	assert.Equal(t, 2, told)
	require.NoError(t, logger.VerifyChain(ctx))
}

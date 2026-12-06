//go:build integration

package outboxpg

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	outboxpg "github.com/bds421/rho-kit/infra/outbox/postgres/v2"
)

// autovacuumOptions are the storage parameters the kit's migration sets
// on outbox_entries: vacuum and analyze by a fixed count of dead rows,
// without a cost delay.
var autovacuumOptions = []string{
	"autovacuum_analyze_scale_factor=0",
	"autovacuum_analyze_threshold=1000",
	"autovacuum_vacuum_cost_delay=0",
	"autovacuum_vacuum_scale_factor=0",
	"autovacuum_vacuum_threshold=1000",
}

// reloptions returns the storage parameters of table, sorted.
func reloptions(t *testing.T, pool *pgxpool.Pool, table string) []string {
	t.Helper()
	var opts []string
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT coalesce(array_agg(o ORDER BY o), '{}') FROM pg_class c, unnest(c.reloptions) o WHERE c.oid = $1::regclass`,
		table).Scan(&opts))
	return opts
}

func TestMigration_OutboxAutovacuumByDeadRowCount(t *testing.T) {
	pool := openAndMigrate(t, startPostgres(t))
	assert.Equal(t, autovacuumOptions, reloptions(t, pool, "outbox_entries"))
}

// TestResetPending_NotBeforeDefersTheClaim: a held-back entry returned to
// pending with a not-before time is not claimed before it, and one returned
// without keeps when it was due.
func TestResetPending_NotBeforeDefersTheClaim(t *testing.T) {
	pool := openAndMigrate(t, startPostgres(t))
	store := outboxpg.New(pool)
	ctx := context.Background()

	first, second := mustEntry(), mustEntry()
	second.CreatedAt = first.CreatedAt.Add(time.Millisecond)
	require.NoError(t, store.Insert(ctx, first))
	require.NoError(t, store.Insert(ctx, second))
	claimed, err := store.FetchPending(ctx, 10)
	require.NoError(t, err)
	require.Len(t, claimed, 2)

	notBefore := time.Now().Add(10 * time.Minute).UTC().Truncate(time.Microsecond)
	require.NoError(t, store.ResetPending(ctx, []string{first.ID.String()}, notBefore))
	require.NoError(t, store.ResetPending(ctx, []string{second.ID.String()}, time.Time{}))

	var due time.Time
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT next_retry_at FROM outbox_entries WHERE id = $1`, first.ID).Scan(&due))
	assert.True(t, due.Equal(notBefore), "next_retry_at %v, want %v", due, notBefore)

	again, err := store.FetchPending(ctx, 10)
	require.NoError(t, err)
	require.Len(t, again, 1, "the held-back entry is not due yet")
	assert.Equal(t, second.ID, again[0].ID)
	assert.Nil(t, again[0].NextRetryAt, "a reset without a time keeps the entry due")
}

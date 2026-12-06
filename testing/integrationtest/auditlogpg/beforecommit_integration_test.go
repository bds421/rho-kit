//go:build integration

package auditlogpg

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kitpgx "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
	postgresstore "github.com/bds421/rho-kit/observability/auditlog/postgres/v2"
	"github.com/bds421/rho-kit/observability/v2/auditlog"
)

// guardedPool returns a kit pool that refuses nested acquires on a migrated
// database with a table of rows to lock.
func guardedPool(t *testing.T) *kitpgx.Pool {
	t.Helper()
	dsn := startPostgres(t)
	openAndMigrate(t, dsn)
	pool, err := kitpgx.Connect(t.Context(), kitpgx.Config{DSN: dsn, AllowPlaintextLoopbackForTests: true, RefuseNestedAcquire: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	_, err = pool.Pool().Exec(t.Context(), "CREATE TABLE rows (id INT PRIMARY KEY, n INT NOT NULL); INSERT INTO rows VALUES (1, 0)")
	require.NoError(t, err)
	return pool
}

func bump(ctx context.Context, pool *kitpgx.Pool) error {
	_, err := pool.Querier(ctx).Exec(ctx, "UPDATE rows SET n = n + 1 WHERE id = 1")
	return err
}

// chainLocks counts the advisory locks held, from a connection of its own.
func chainLocks(t *testing.T, pool *kitpgx.Pool) int {
	t.Helper()
	var n int
	require.NoError(t, pool.Pool().QueryRow(context.Background(),
		"SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND granted").Scan(&n))
	return n
}

// One transaction logs a success and then needs a row the other holds; the
// other then logs a success too. Appended mid-transaction, the first would
// hold the chain lock the second waits for while it waits for the row: a
// deadlock. Appended before COMMIT, both commit.
func TestPostgres_SuccessesAppendBeforeCommitWithoutDeadlock(t *testing.T) {
	pool := guardedPool(t)
	logger := newLogger(t, pool.Pool())
	defer func() { _ = logger.Close() }()
	rowLocked, firstLogged := make(chan struct{}), make(chan struct{})

	second := make(chan error, 1)
	go func() {
		second <- pool.InTx(context.Background(), func(ctx context.Context) error {
			if err := bump(ctx, pool); err != nil {
				return err
			}
			close(rowLocked)
			<-firstLogged
			return logger.LogE(ctx, event("second.done", auditlog.StatusSuccess))
		})
	}()
	err := pool.InTx(t.Context(), func(ctx context.Context) error {
		<-rowLocked
		require.NoError(t, logger.LogE(ctx, event("first.done", auditlog.StatusSuccess)))
		assert.Zero(t, chainLocks(t, pool), "no chain lock while the change runs")
		close(firstLogged)
		if err := bump(ctx, pool); err != nil { // waits for the second to commit
			return err
		}
		require.True(t, kitpgx.BeforeCommitLast(ctx, func(context.Context) error {
			assert.Equal(t, 1, chainLocks(t, pool), "the append queued before it holds the chain lock until COMMIT")
			return nil
		}))
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, <-second)
	assert.Equal(t, []string{"second.done", "first.done"}, actions(t, logger)[:2], "newest first by when each was logged")
	assert.Zero(t, chainLocks(t, pool))
	require.NoError(t, logger.VerifyChain(context.Background()))
}

// A success whose head is sealed by a key this replica lacks does not wait
// inside the transaction for its hour-long retry: it is appended right after
// the commit, here once the rotation is recorded, and not after a rollback.
// Each case starts on a database whose head the replica cannot chain onto.
func TestPostgres_SuccessWithAnUnknownHeadAppendsAfterTheCommit(t *testing.T) {
	ctx := context.Background()
	unknownHead := func(t *testing.T) (pool *kitpgx.Pool, work, api *auditlog.Logger) {
		pool = guardedPool(t)
		store := postgresstore.New(pool.Pool())
		old := auditlog.ChainKey{ID: "1", Key: testChainKey}
		next := auditlog.ChainKey{ID: "2", Key: bytes.Repeat([]byte("n"), auditlog.MinChainKeyLen)}
		require.NoError(t, auditlog.New(store, auditlog.WithChainKeys(old), auditlog.WithCursorKey(testCursorKey)).
			LogE(ctx, event("old", auditlog.StatusSuccess)))
		work = auditlog.New(store, auditlog.WithChainKeys(next), auditlog.WithCursorKey(testCursorKey),
			auditlog.WithUnknownHeadRetry(time.Hour))
		api = auditlog.New(store, auditlog.WithChainKeys(next, old), auditlog.WithCursorKey(testCursorKey))
		return pool, work, api
	}

	t.Run("rolled back", func(t *testing.T) {
		pool, work, api := unknownHead(t)
		boom := errors.New("a later step fails at the commit")
		err := pool.InTx(ctx, func(ctx context.Context) error {
			// Recorded after the end even on the rollback, before the
			// re-queued entry: if that entry ran despite the rollback, it
			// would now succeed.
			require.True(t, kitpgx.AfterEnd(ctx, func(ctx context.Context, committed bool) error {
				require.False(t, committed)
				return api.RecordRotation(ctx)
			}))
			require.NoError(t, work.LogE(ctx, event("rolled_back", auditlog.StatusSuccess)))
			require.True(t, kitpgx.BeforeCommitLast(ctx, func(context.Context) error { return boom }))
			return nil
		})
		require.ErrorIs(t, err, boom)
		require.NotErrorIs(t, err, auditlog.ErrChainHeadUnknown)
		assert.NotContains(t, actions(t, api), "rolled_back")
		require.NoError(t, api.VerifyChain(ctx))
	})

	t.Run("committed", func(t *testing.T) {
		pool, work, api := unknownHead(t)
		require.NoError(t, pool.InTx(ctx, func(ctx context.Context) error {
			require.NoError(t, bump(ctx, pool))
			require.NoError(t, work.LogE(ctx, event("committed", auditlog.StatusSuccess)))
			// Queued before the re-queued entry, so it runs first.
			require.True(t, kitpgx.AfterEnd(ctx, func(ctx context.Context, committed bool) error {
				require.True(t, committed)
				assert.NotContains(t, actions(t, api), "committed", "not with the change")
				return api.RecordRotation(ctx)
			}))
			return nil
		}))
		assert.Contains(t, actions(t, api), "committed")
		require.NoError(t, api.VerifyChain(ctx))
	})
}

// Work queued before the commit after an audited success still runs before
// the append: the append is the last statement, so nothing takes a lock
// while it holds the chain lock.
func TestPostgres_SuccessAppendsAfterOtherBeforeCommitWork(t *testing.T) {
	pool := guardedPool(t)
	logger := newLogger(t, pool.Pool())
	defer func() { _ = logger.Close() }()
	ran := false
	require.NoError(t, pool.InTx(t.Context(), func(ctx context.Context) error {
		require.NoError(t, logger.LogE(ctx, event("change.done", auditlog.StatusSuccess)))
		require.True(t, kitpgx.BeforeCommit(ctx, func(ctx context.Context) error {
			ran = true
			assert.Zero(t, chainLocks(t, pool), "the append has not run yet")
			assert.NotContains(t, actions(t, logger), "change.done")
			return bump(ctx, pool)
		}))
		return nil
	}))
	assert.True(t, ran)
	assert.Contains(t, actions(t, logger), "change.done")
	require.NoError(t, logger.VerifyChain(context.Background()))
}

// A transaction that is not READ COMMITTED cannot hold the append: the
// change commits, and its success is appended right after it, and not
// after a rollback.
func TestPostgres_SuccessInRepeatableReadAppendsAfterTheCommit(t *testing.T) {
	pool := guardedPool(t)
	logger := newLogger(t, pool.Pool())
	defer func() { _ = logger.Close() }()
	repeatable := func(ctx context.Context) (pgx.Tx, error) {
		return pool.Pool().BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	}
	// A failure at the commit, after the append met the transaction it
	// cannot join, so the re-queued entry sees the rollback.
	change := func(name string, fail error) error {
		return kitpgx.RunInTx(t.Context(), repeatable, func(ctx context.Context) error {
			if err := bump(ctx, pool); err != nil {
				return err
			}
			require.NoError(t, logger.LogE(ctx, event(name, auditlog.StatusSuccess)))
			require.True(t, kitpgx.BeforeCommitLast(ctx, func(context.Context) error { return fail }))
			return nil
		})
	}
	boom := errors.New("boom")
	require.ErrorIs(t, change("rolled_back", boom), boom)
	require.NoError(t, change("committed", nil))

	var n int
	require.NoError(t, pool.Pool().QueryRow(t.Context(), "SELECT n FROM rows WHERE id = 1").Scan(&n))
	assert.Equal(t, 1, n, "the change committed")
	got := actions(t, logger)
	assert.Contains(t, got, "committed")
	assert.NotContains(t, got, "rolled_back")
	require.NoError(t, logger.VerifyChain(context.Background()))
}

// A committed change whose deferred audit appends fail, here because the
// head stays sealed by a key this replica lacks, still succeeds: each
// failed append is a drop, and InTx returns the transaction's outcome.
func TestPostgres_FailedAppendAfterACommitIsADrop(t *testing.T) {
	ctx := context.Background()
	pool := guardedPool(t)
	store := postgresstore.New(pool.Pool())
	old := auditlog.ChainKey{ID: "1", Key: testChainKey}
	next := auditlog.ChainKey{ID: "2", Key: bytes.Repeat([]byte("n"), auditlog.MinChainKeyLen)}
	require.NoError(t, auditlog.New(store, auditlog.WithChainKeys(old), auditlog.WithCursorKey(testCursorKey)).
		LogE(ctx, event("old", auditlog.StatusSuccess)))
	work := auditlog.New(store, auditlog.WithChainKeys(next), auditlog.WithCursorKey(testCursorKey))

	require.NoError(t, pool.InTx(ctx, func(ctx context.Context) error {
		require.NoError(t, bump(ctx, pool))
		require.NoError(t, work.LogE(ctx, event("change.done", auditlog.StatusSuccess)))
		return work.LogE(ctx, event("change.denied", auditlog.StatusDenied))
	}))
	var n int
	require.NoError(t, pool.Pool().QueryRow(ctx, "SELECT n FROM rows WHERE id = 1").Scan(&n))
	assert.Equal(t, 1, n, "the change committed")
	assert.Equal(t, uint64(2), work.DroppedCount(), "the deferred success and the refusal")
}

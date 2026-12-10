//go:build integration

package sqldbpgx

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	kitpgx "github.com/bds421/rho-kit/infra/sqldb/pgx/v2"
)

// statementRecorder records the SQL of every query it traces.
type statementRecorder struct {
	mu  sync.Mutex
	sql []string
}

func (r *statementRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sql = append(r.sql, data.SQL)
	return ctx
}

func (*statementRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *statementRecorder) statements() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.sql)
}

// TestTracer_RecordsTheStatementsOfATransaction: Config.Tracer sees the
// statements a store sends through Pool.Querier inside Pool.InTx.
func TestTracer_RecordsTheStatementsOfATransaction(t *testing.T) {
	recorder := &statementRecorder{}
	pool, err := kitpgx.Connect(t.Context(), kitpgx.Config{
		DSN: startPostgres(t), AllowPlaintextLoopbackForTests: true, Tracer: recorder,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	_, err = pool.Pool().Exec(t.Context(), "CREATE TABLE traced_items (name TEXT PRIMARY KEY)")
	require.NoError(t, err)

	const insert = "INSERT INTO traced_items (name) VALUES ($1)"
	require.NoError(t, pool.InTx(t.Context(), func(ctx context.Context) error {
		_, err := pool.Querier(ctx).Exec(ctx, insert, "a")
		return err
	}))

	require.Contains(t, recorder.statements(), insert)
}

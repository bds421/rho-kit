//go:build integration

package riverqueue_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/data/queue/riverqueue/v2"
	kitqueue "github.com/bds421/rho-kit/data/v2/queue"
)

// TestIntegration_BacklogCollector_ReportsDueAndDiscardedJobs runs the
// collector's query against River's own schema: a job due for an hour, a
// job not yet due, a job River discarded, and retryable and scheduled jobs
// past their time that wait because no leader made them available.
func TestIntegration_BacklogCollector_ReportsDueAndDiscardedJobs(t *testing.T) {
	dsn := startPostgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	migrateRiver(t, pool)

	// Without queues and workers the client only inserts, so the jobs
	// stay as they are written.
	client, err := river.NewClient(riverqueue.DriverFromPool(pool), &river.Config{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	require.NoError(t, err)
	pub := riverqueue.NewPublisher(client)
	msg := func(id string) kitqueue.Message {
		return kitqueue.Message{ID: id, Type: "mail.send", Payload: json.RawMessage(`{}`)}
	}
	require.NoError(t, pub.EnqueueAt(ctx, "mail", msg("due"), time.Now().Add(-time.Hour)))
	require.NoError(t, pub.EnqueueAt(ctx, "mail", msg("later"), time.Now().Add(time.Hour)))
	require.NoError(t, pub.Enqueue(ctx, "reports", msg("gave-up")))
	_, err = pool.Exec(ctx, `UPDATE river_job SET state = 'discarded', finalized_at = now() WHERE queue = 'reports'`)
	require.NoError(t, err)
	require.NoError(t, pub.Enqueue(ctx, "retries", msg("retry-due")))
	require.NoError(t, pub.Enqueue(ctx, "retries", msg("retry-later")))
	require.NoError(t, pub.Enqueue(ctx, "stalled", msg("scheduled-due")))
	_, err = pool.Exec(ctx, `UPDATE river_job SET state = 'retryable', scheduled_at = CASE WHEN args->>'id' = 'retry-due' THEN now() - interval '2 hours' ELSE now() + interval '1 hour' END WHERE queue = 'retries'`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE river_job SET state = 'scheduled', scheduled_at = now() - interval '3 hours' WHERE queue = 'stalled'`)
	require.NoError(t, err)

	reg := prometheus.NewRegistry()
	_, err = riverqueue.NewBacklogCollector(pool, riverqueue.WithRegisterer(reg))
	require.NoError(t, err)
	families, err := reg.Gather()
	require.NoError(t, err)

	got := map[string]map[string]float64{}
	for _, f := range families {
		got[f.GetName()] = map[string]float64{}
		for _, m := range f.GetMetric() {
			got[f.GetName()][m.GetLabel()[0].GetValue()] = m.GetGauge().GetValue()
		}
	}
	assert.InDelta(t, time.Hour.Seconds(), got[riverqueue.OldestDueJobMetric]["mail"], 60)
	assert.Zero(t, got[riverqueue.DiscardedJobsMetric]["mail"])
	assert.Zero(t, got[riverqueue.OldestDueJobMetric]["reports"])
	assert.InDelta(t, 1, got[riverqueue.DiscardedJobsMetric]["reports"], 0)
	assert.InDelta(t, 2*time.Hour.Seconds(), got[riverqueue.OldestDueJobMetric]["retries"], 60)
	assert.InDelta(t, 3*time.Hour.Seconds(), got[riverqueue.OldestDueJobMetric]["stalled"], 60)
}

package riverqueue

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type backlogRow struct {
	queue          string
	age, discarded float64
}

// fakeQuerier answers the backlog query with rows, or fails with err.
type fakeQuerier struct {
	rows    []backlogRow
	err     error
	scanErr error
	sql     string
	args    []any
}

func (q *fakeQuerier) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	q.sql, q.args = sql, args
	if q.err != nil {
		return nil, q.err
	}
	return &fakeRows{rows: q.rows, scanErr: q.scanErr, at: -1}, nil
}

type fakeRows struct {
	pgx.Rows
	rows    []backlogRow
	scanErr error
	at      int
}

func (r *fakeRows) Close()                        {}
func (r *fakeRows) Err() error                    { return nil }
func (r *fakeRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *fakeRows) Next() bool                    { r.at++; return r.at < len(r.rows) }
func (r *fakeRows) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	row := r.rows[r.at]
	*dest[0].(*string) = row.queue
	*dest[1].(*float64) = row.age
	*dest[2].(*float64) = row.discarded
	return nil
}

func TestBacklogCollector_ReportsEveryQueue(t *testing.T) {
	db := &fakeQuerier{rows: []backlogRow{{"default", 42, 0}, {"mail", 0, 3}}}
	reg := prometheus.NewRegistry()
	_, err := NewBacklogCollector(db, WithRegisterer(reg), WithSchema("jobs"), WithDiscardWindow(30*time.Minute))
	require.NoError(t, err)

	want := `
# HELP riverqueue_discarded_jobs Jobs of the queue River discarded after their last attempt within the discard window.
# TYPE riverqueue_discarded_jobs gauge
riverqueue_discarded_jobs{queue="default"} 0
riverqueue_discarded_jobs{queue="mail"} 3
# HELP riverqueue_oldest_due_job_age_seconds Seconds the oldest job of the queue that is due has waited to start.
# TYPE riverqueue_oldest_due_job_age_seconds gauge
riverqueue_oldest_due_job_age_seconds{queue="default"} 42
riverqueue_oldest_due_job_age_seconds{queue="mail"} 0
`
	err = testutil.GatherAndCompare(reg, strings.NewReader(want), OldestDueJobMetric, DiscardedJobsMetric)
	require.NoError(t, err)
	assert.Contains(t, db.sql, `FROM "jobs"."river_job"`)
	assert.Equal(t, []any{1800.0}, db.args)
}

func TestBacklogCollector_WithoutSchemaUsesSearchPath(t *testing.T) {
	db := &fakeQuerier{}
	c, err := NewBacklogCollector(db, WithRegisterer(prometheus.NewRegistry()))
	require.NoError(t, err)

	got := testutil.CollectAndCount(c)
	assert.Zero(t, got)
	assert.Contains(t, db.sql, `FROM "river_job"`)
	assert.Equal(t, []any{DefaultDiscardWindow.Seconds()}, db.args)
}

func TestBacklogCollector_FailedQueryLeavesGaugesOutAndLogs(t *testing.T) {
	for name, db := range map[string]*fakeQuerier{
		"query": {err: errors.New("connection refused")},
		"scan":  {rows: []backlogRow{{"default", 1, 0}}, scanErr: errors.New("bad column")},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			reg := prometheus.NewRegistry()
			_, err := NewBacklogCollector(db, WithRegisterer(reg),
				WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
			require.NoError(t, err)

			families, err := reg.Gather()
			require.NoError(t, err)
			assert.Empty(t, families)
			assert.Contains(t, logs.String(), "read the jobs' backlog")
		})
	}
}

func TestNewBacklogCollector_ReusesTheRegisteredOne(t *testing.T) {
	reg := prometheus.NewRegistry()
	first, err := NewBacklogCollector(&fakeQuerier{}, WithRegisterer(reg))
	require.NoError(t, err)
	second, err := NewBacklogCollector(&fakeQuerier{}, WithRegisterer(reg))
	require.NoError(t, err)
	assert.Same(t, first, second)
}

func TestNewBacklogCollector_RejectsMisuse(t *testing.T) {
	_, err := NewBacklogCollector(nil)
	require.Error(t, err)
	_, err = NewBacklogCollector(&fakeQuerier{}, nil)
	require.Error(t, err)
	assert.Panics(t, func() { WithRegisterer(nil) })
	assert.Panics(t, func() { WithDiscardWindow(0) })
	assert.Panics(t, func() { WithScrapeTimeout(-time.Second) })
}

// A retryable or scheduled job whose time has come waits for River's
// leader to make it available; without a leader it waits there, so the
// age counts it in the rows it selects and in the minimum alike.
func TestBacklogCollector_DueJobWaitsInAvailableRetryableOrScheduled(t *testing.T) {
	db := &fakeQuerier{}
	c, err := NewBacklogCollector(db, WithRegisterer(prometheus.NewRegistry()))
	require.NoError(t, err)

	testutil.CollectAndCount(c)
	due := `state IN ('available', 'retryable', 'scheduled') AND scheduled_at <= now()`
	assert.Equal(t, 2, strings.Count(db.sql, due), db.sql)
	assert.Contains(t, db.sql, "FILTER (WHERE "+due+")")
	assert.Contains(t, db.sql, "WHERE ("+due+")")
}

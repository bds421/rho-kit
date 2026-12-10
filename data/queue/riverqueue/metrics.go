package riverqueue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bds421/rho-kit/core/v2/redact"
	"github.com/bds421/rho-kit/observability/v2/promutil"
)

// Metric names of [BacklogCollector].
const (
	OldestDueJobMetric  = "riverqueue_oldest_due_job_age_seconds"
	DiscardedJobsMetric = "riverqueue_discarded_jobs"
)

// Querier is what [BacklogCollector] reads River's jobs with;
// *pgxpool.Pool satisfies it. Its login needs SELECT on river_job.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Defaults of [NewBacklogCollector].
const (
	DefaultDiscardWindow = time.Hour
	DefaultScrapeTimeout = 5 * time.Second
)

// MetricsOption configures [NewBacklogCollector].
type MetricsOption func(*metricsConfig)

type metricsConfig struct {
	registerer    prometheus.Registerer
	schema        string
	discardWindow time.Duration
	timeout       time.Duration
	logger        *slog.Logger
}

// WithRegisterer registers the collector with reg instead of
// [prometheus.DefaultRegisterer]. A nil reg panics.
func WithRegisterer(reg prometheus.Registerer) MetricsOption {
	if reg == nil {
		panic("riverqueue: WithRegisterer requires a non-nil registerer (omit the option for DefaultRegisterer)")
	}
	return func(c *metricsConfig) { c.registerer = reg }
}

// WithSchema reads river_job in schema, the Schema of River's Config.
// Without it the table is found by the connection's search_path.
func WithSchema(schema string) MetricsOption {
	return func(c *metricsConfig) { c.schema = schema }
}

// WithDiscardWindow counts the jobs discarded within d before the scrape.
// Default: [DefaultDiscardWindow]. d must be positive.
func WithDiscardWindow(d time.Duration) MetricsOption {
	if d <= 0 {
		panic("riverqueue: WithDiscardWindow requires a positive duration")
	}
	return func(c *metricsConfig) { c.discardWindow = d }
}

// WithScrapeTimeout bounds the query of one scrape, so a slow database
// costs these gauges and not the scrape of every other metric. Default:
// [DefaultScrapeTimeout]. d must be positive.
func WithScrapeTimeout(d time.Duration) MetricsOption {
	if d <= 0 {
		panic("riverqueue: WithScrapeTimeout requires a positive duration")
	}
	return func(c *metricsConfig) { c.timeout = d }
}

// WithLogger logs a failed scrape query to l. Default: [slog.Default].
func WithLogger(l *slog.Logger) MetricsOption {
	return func(c *metricsConfig) {
		if l != nil {
			c.logger = l
		}
	}
}

// BacklogCollector reports per queue how long the oldest due job has
// waited to start and how many jobs River discarded (gave up on after
// their last attempt) within the discard window. A due job is one in
// state available, retryable or scheduled whose scheduled_at has passed:
// a retryable or scheduled one waits there until River's leader makes it
// available, so a missing leader shows as age. It queries river_job
// on every scrape, so it costs nothing while nobody scrapes; River's
// indexes on state keep the query to the due and the recently discarded
// rows. A queue with neither has no series.
type BacklogCollector struct {
	db            Querier
	query         string
	discardWindow time.Duration
	timeout       time.Duration
	logger        *slog.Logger

	oldestDue *prometheus.Desc
	discarded *prometheus.Desc
}

// dueJob matches a job whose scheduled_at has passed and that has not
// started. River's leader moves a due retryable or scheduled job to
// available; while no leader does, the job waits in those states, the
// outage the gauge must show.
const dueJob = `state IN ('available', 'retryable', 'scheduled') AND scheduled_at <= now()`

// backlogQuery selects the queues with a due job or a recent discard.
const backlogQuery = `
SELECT queue,
	coalesce(extract(epoch FROM now() - min(scheduled_at) FILTER (WHERE ` + dueJob + `)), 0)::float8,
	count(*) FILTER (WHERE state = 'discarded')::float8
FROM %s
WHERE (` + dueJob + `)
	OR (state = 'discarded' AND finalized_at > now() - make_interval(secs => $1))
GROUP BY queue`

// NewBacklogCollector builds the collector over db and registers it. If
// the registerer already holds one, that one is returned, so building it
// again in tests against [prometheus.DefaultRegisterer] does not panic.
func NewBacklogCollector(db Querier, opts ...MetricsOption) (*BacklogCollector, error) {
	if db == nil {
		return nil, errors.New("riverqueue: NewBacklogCollector requires a non-nil querier")
	}
	cfg := metricsConfig{
		registerer:    prometheus.DefaultRegisterer,
		discardWindow: DefaultDiscardWindow,
		timeout:       DefaultScrapeTimeout,
		logger:        slog.Default(),
	}
	for _, opt := range opts {
		if opt == nil {
			return nil, errors.New("riverqueue: NewBacklogCollector option must not be nil")
		}
		opt(&cfg)
	}
	table := pgx.Identifier{"river_job"}
	if cfg.schema != "" {
		table = pgx.Identifier{cfg.schema, "river_job"}
	}
	c := &BacklogCollector{
		db:            db,
		query:         fmt.Sprintf(backlogQuery, table.Sanitize()),
		discardWindow: cfg.discardWindow,
		timeout:       cfg.timeout,
		logger:        cfg.logger,
		oldestDue: prometheus.NewDesc(OldestDueJobMetric,
			"Seconds the oldest job of the queue that is due has waited to start.",
			[]string{"queue"}, nil),
		discarded: prometheus.NewDesc(DiscardedJobsMetric,
			"Jobs of the queue River discarded after their last attempt within the discard window.",
			[]string{"queue"}, nil),
	}
	live, err := promutil.Register(cfg.registerer, c)
	if err != nil {
		return nil, err
	}
	existing, ok := live.(*BacklogCollector)
	if !ok {
		return nil, errors.New("riverqueue: backlog collector already registered with a different type")
	}
	return existing, nil
}

// Describe implements [prometheus.Collector].
func (c *BacklogCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.oldestDue
	ch <- c.discarded
}

// Collect implements [prometheus.Collector]. A query that fails leaves
// the gauges out of this scrape and is logged; the scrape itself
// succeeds, so the other metrics of the process still arrive.
func (c *BacklogCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	if err := c.collect(ctx, ch); err != nil {
		c.logger.Warn("riverqueue: read the jobs' backlog", redact.Error(err))
	}
}

func (c *BacklogCollector) collect(ctx context.Context, ch chan<- prometheus.Metric) error {
	rows, err := c.db.Query(ctx, c.query, c.discardWindow.Seconds())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var queue string
		var age, discarded float64
		if err := rows.Scan(&queue, &age, &discarded); err != nil {
			return err
		}
		ch <- prometheus.MustNewConstMetric(c.oldestDue, prometheus.GaugeValue, age, queue)
		ch <- prometheus.MustNewConstMetric(c.discarded, prometheus.GaugeValue, discarded, queue)
	}
	return rows.Err()
}

package outbox

import (
	"sync/atomic"
	"time"

	"github.com/bds421/rho-kit/observability/v2/promutil"
	"github.com/prometheus/client_golang/prometheus"
)

// Metrics holds Prometheus collectors for the outbox relay.
type Metrics struct {
	pendingCount   prometheus.Gauge
	relayLatency   prometheus.Histogram
	publishedTotal prometheus.Counter
	errorsTotal    prometheus.Counter
	oldestPending  *oldestPendingAge
}

// MetricsOption configures Metrics.
type MetricsOption func(*metricsConfig)

type metricsConfig struct {
	registerer prometheus.Registerer
}

// WithRegisterer sets a custom Prometheus registerer. Default:
// prometheus.DefaultRegisterer.
func WithRegisterer(reg prometheus.Registerer) MetricsOption {
	return func(c *metricsConfig) {
		c.registerer = reg
	}
}

// NewMetrics creates and registers Prometheus metrics for the outbox relay.
// Uses promutil.RegisterCollector for safe idempotent registration.
func NewMetrics(opts ...MetricsOption) *Metrics {
	cfg := &metricsConfig{
		registerer: prometheus.DefaultRegisterer,
	}
	for _, o := range opts {
		if o == nil {
			panic("outbox: Metrics option must not be nil")
		}
		o(cfg)
	}

	m := &Metrics{
		pendingCount: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "outbox",
			Name:      "pending_count",
			Help:      "Number of outbox entries waiting to be published.",
		}),
		relayLatency: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: "outbox",
			Name:      "relay_latency_seconds",
			Help:      "Time to publish a single outbox entry to the broker.",
			Buckets:   prometheus.DefBuckets,
		}),
		publishedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "outbox",
			Name:      "published_total",
			Help:      "Total number of outbox entries successfully published.",
		}),
		errorsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "outbox",
			Name:      "errors_total",
			Help:      "Total number of outbox publish errors (includes retries).",
		}),
		oldestPending: newOldestPendingAge(),
	}

	m.pendingCount = promutil.MustRegisterOrGet(cfg.registerer, m.pendingCount)
	m.relayLatency = promutil.MustRegisterOrGet(cfg.registerer, m.relayLatency)
	m.publishedTotal = promutil.MustRegisterOrGet(cfg.registerer, m.publishedTotal)
	m.errorsTotal = promutil.MustRegisterOrGet(cfg.registerer, m.errorsTotal)
	m.oldestPending = promutil.MustRegisterOrGet(cfg.registerer, m.oldestPending)

	return m
}

// oldestPendingAge is the gauge outbox_oldest_pending_age_seconds. It
// keeps when the oldest pending entry was created, as the relay last read
// it, and turns that into an age at scrape time: a relay that stops
// refreshing it (wedged in a publish, the database gone) shows an age
// that keeps growing instead of one that freezes. It has no series until
// a store reported its oldest pending entry, so over a store without
// [OldestPendingObserver] it is absent instead of a 0 that never moves.
type oldestPendingAge struct {
	desc *prometheus.Desc
	// createdAt is the oldest pending entry's creation in Unix
	// nanoseconds; 0 when none is pending.
	createdAt atomic.Int64
	// reported is whether a store has reported its oldest pending entry.
	reported atomic.Bool
	now      func() time.Time
}

func newOldestPendingAge() *oldestPendingAge {
	return &oldestPendingAge{
		desc: prometheus.NewDesc("outbox_oldest_pending_age_seconds",
			"Seconds the oldest pending outbox entry has waited since it was written; 0 when none waits.",
			nil, nil),
		now: time.Now,
	}
}

// set records the oldest pending entry's creation; the zero time means
// none is pending.
func (g *oldestPendingAge) set(createdAt time.Time) {
	var at int64
	if !createdAt.IsZero() {
		at = createdAt.UnixNano()
	}
	g.createdAt.Store(at)
	g.reported.Store(true)
}

// Describe implements [prometheus.Collector].
func (g *oldestPendingAge) Describe(ch chan<- *prometheus.Desc) { ch <- g.desc }

// Collect implements [prometheus.Collector]. Before a store reported its
// oldest pending entry it sends nothing.
func (g *oldestPendingAge) Collect(ch chan<- prometheus.Metric) {
	if !g.reported.Load() {
		return
	}
	var age float64
	if at := g.createdAt.Load(); at != 0 {
		// A process clock behind the database's yields a negative age.
		age = max(g.now().Sub(time.Unix(0, at)).Seconds(), 0)
	}
	ch <- prometheus.MustNewConstMetric(g.desc, prometheus.GaugeValue, age)
}

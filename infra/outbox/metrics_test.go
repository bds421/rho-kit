package outbox_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/infra/v2/outbox"
)

func TestNewMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := outbox.NewMetrics(outbox.WithRegisterer(reg))
	require.NotNil(t, m)

	families, err := reg.Gather()
	require.NoError(t, err)

	names := make(map[string]bool)
	for _, f := range families {
		names[f.GetName()] = true
	}

	require.True(t, names["outbox_pending_count"], "missing outbox_pending_count")
	require.True(t, names["outbox_relay_latency_seconds"], "missing outbox_relay_latency_seconds")
	require.True(t, names["outbox_published_total"], "missing outbox_published_total")
	require.True(t, names["outbox_errors_total"], "missing outbox_errors_total")
	require.False(t, names["outbox_oldest_pending_age_seconds"], "no age before a store reported one")
}

func TestNewMetrics_DefaultRegisterer(t *testing.T) {
	m := outbox.NewMetrics()
	require.NotNil(t, m)
}

func TestNewMetrics_PanicsOnNilOption(t *testing.T) {
	require.Panics(t, func() {
		outbox.NewMetrics(nil)
	})
}

func TestNewMetrics_DoubleRegistration(t *testing.T) {
	reg := prometheus.NewRegistry()
	m1 := outbox.NewMetrics(outbox.WithRegisterer(reg))
	require.NotNil(t, m1)

	// Second registration should not panic (promutil.RegisterCollector handles it).
	m2 := outbox.NewMetrics(outbox.WithRegisterer(reg))
	require.NotNil(t, m2)
}

// oldestStore is a fakeStore that tells when its oldest pending entry was
// created, or fails to with err.
type oldestStore struct {
	*fakeStore
	err error
}

func (s *oldestStore) OldestPending(_ context.Context) (time.Time, error) {
	if s.err != nil {
		return time.Time{}, s.err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldest time.Time
	for _, e := range s.entries {
		if e.Status == outbox.StatusPending && (oldest.IsZero() || e.CreatedAt.Before(oldest)) {
			oldest = e.CreatedAt
		}
	}
	return oldest, nil
}

// publishAll marks every entry published, as another relay would.
func (s *oldestStore) publishAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.entries {
		s.entries[i].Status = outbox.StatusPublished
	}
}

// TestRelay_ReportsTheOldestPendingEntrysAge: the age grows between the
// relay's refreshes, so a relay that stops refreshing still shows the
// outbox falling behind, and drops to 0 once another relay has published
// what this one counted.
func TestRelay_ReportsTheOldestPendingEntrysAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &oldestStore{fakeStore: &fakeStore{}}
		seed(t, store, 2)
		reg := prometheus.NewRegistry()
		relay := outbox.NewRelay(store, &scriptedPublisher{fail: map[string]bool{"msg-0": true}}, quietLogger(),
			outbox.WithPollInterval(time.Minute),
			outbox.WithMetrics(outbox.NewMetrics(outbox.WithRegisterer(reg))),
		)
		stop := startRelay(t, relay)
		synctest.Wait()
		assert.InDelta(t, 1, gaugeValue(t, reg, "outbox_pending_count"), 0)

		time.Sleep(30 * time.Second)
		synctest.Wait()
		assert.InDelta(t, 30, gaugeValue(t, reg, "outbox_oldest_pending_age_seconds"), 0.001)

		store.publishAll()
		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Zero(t, gaugeValue(t, reg, "outbox_oldest_pending_age_seconds"))
		assert.Zero(t, gaugeValue(t, reg, "outbox_pending_count"))
		stop()
	})
}

// TestRelay_OldestPendingFailureIsLogged: a store that cannot tell its
// oldest entry leaves the age out and logs, while the count still
// updates.
func TestRelay_OldestPendingFailureIsLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &oldestStore{fakeStore: &fakeStore{}, err: errors.New("permission denied")}
		seed(t, store, 2)
		logs := &syncBuffer{}
		reg := prometheus.NewRegistry()
		relay := outbox.NewRelay(store, &scriptedPublisher{fail: map[string]bool{"msg-0": true}},
			slog.New(slog.NewTextHandler(logs, nil)),
			outbox.WithPollInterval(time.Minute),
			outbox.WithMetrics(outbox.NewMetrics(outbox.WithRegisterer(reg))),
		)
		stop := startRelay(t, relay)
		synctest.Wait()
		time.Sleep(30 * time.Second)
		synctest.Wait()

		assert.InDelta(t, 1, gaugeValue(t, reg, "outbox_pending_count"), 0)
		assert.False(t, hasMetric(t, reg, "outbox_oldest_pending_age_seconds"))
		assert.Contains(t, logs.String(), "oldest pending for metrics failed")
		stop()
	})
}

func gaugeValue(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() == name {
			return f.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatalf("metric %s not found", name)
	return 0
}

func hasMetric(t *testing.T, reg *prometheus.Registry, name string) bool {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() == name {
			return true
		}
	}
	return false
}

// TestRelay_FirstEmptyClaimFillsTheGauges: a relay that starts on an
// empty outbox reads the gauges once, so the age reads 0 instead of
// staying absent until the first entry arrives.
func TestRelay_FirstEmptyClaimFillsTheGauges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := prometheus.NewRegistry()
		relay := outbox.NewRelay(&oldestStore{fakeStore: &fakeStore{}}, &scriptedPublisher{}, quietLogger(),
			outbox.WithPollInterval(time.Minute),
			outbox.WithMetrics(outbox.NewMetrics(outbox.WithRegisterer(reg))),
		)
		stop := startRelay(t, relay)
		synctest.Wait()

		require.True(t, hasMetric(t, reg, "outbox_oldest_pending_age_seconds"))
		assert.Zero(t, gaugeValue(t, reg, "outbox_oldest_pending_age_seconds"))
		stop()
	})
}

// TestRelay_StoreWithoutOldestPendingHasNoAge: over a store that cannot
// tell its oldest entry the age is absent, not a 0 that never moves,
// while the count still updates.
func TestRelay_StoreWithoutOldestPendingHasNoAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{}
		seed(t, store, 2)
		reg := prometheus.NewRegistry()
		relay := outbox.NewRelay(store, &scriptedPublisher{fail: map[string]bool{"msg-0": true}}, quietLogger(),
			outbox.WithPollInterval(time.Minute),
			outbox.WithMetrics(outbox.NewMetrics(outbox.WithRegisterer(reg))),
		)
		stop := startRelay(t, relay)
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()

		assert.InDelta(t, 1, gaugeValue(t, reg, "outbox_pending_count"), 0)
		assert.False(t, hasMetric(t, reg, "outbox_oldest_pending_age_seconds"))
		stop()
	})
}

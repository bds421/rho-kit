package lifecycle

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A component with its own stop budget stops within that budget, past the
// shared stop timeout, and the components after it still get their share.
func TestRunner_StopBudgetOutlastsTheSharedTimeout(t *testing.T) {
	const shared = 100 * time.Millisecond
	const budget = 400 * time.Millisecond
	r := NewRunner(slog.Default(), WithStopTimeout(shared))

	after := &ctxAwareStopComponent{}
	draining := &ctxAwareStopComponent{}
	r.Add("after", after)
	r.Add("draining", draining, StopBudget(budget))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	require.Eventually(t, func() bool {
		return draining.started.Load() && after.started.Load()
	}, time.Second, 5*time.Millisecond)

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return within the stop ceiling")
	}

	drained := time.Duration(draining.stopElapsed.Load())
	assert.GreaterOrEqual(t, drained, budget-20*time.Millisecond, "the budgeted Stop must get its own budget")
	assert.Less(t, drained, budget+shared, "the budgeted Stop must end at its budget")
	assert.GreaterOrEqual(t, time.Duration(after.stopElapsed.Load()), shared/2,
		"the component after the budgeted one must keep its share")
}

func TestStopBudget_PanicsOnNonPositive(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		t.Run(d.String(), func(t *testing.T) {
			assert.Panics(t, func() { StopBudget(d) })
		})
	}
}

func TestRunner_AddPanicsOnNilOption(t *testing.T) {
	r := NewRunner(slog.Default())
	assert.Panics(t, func() { r.Add("c", newTestComponent(), nil) })
}

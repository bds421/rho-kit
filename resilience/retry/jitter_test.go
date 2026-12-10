package retry

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// halfRand draws half of what it may, so full jitter is deterministic.
func halfRand(n time.Duration) time.Duration { return n / 2 }

func fullJitterPolicy() Policy {
	return Policy{MaxRetries: 5, BaseDelay: 2 * time.Second, MaxDelay: 8 * time.Second, Factor: 2, FullJitter: true, Rand: halfRand}
}

func TestFullJitter_DrawsFromZeroUpToTheBackoff(t *testing.T) {
	p := fullJitterPolicy()
	var got []time.Duration
	for attempt := range 5 {
		got = append(got, p.Delay(attempt))
	}
	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second, 4 * time.Second}, got,
		"half of 2s, 4s, 8s, then the 8s cap")

	b := p.NewBackoff()
	assert.Equal(t, time.Second, b.Next())
	assert.Equal(t, 2*time.Second, b.Next())
	b.Reset()
	assert.Equal(t, time.Second, b.Next())
}

func TestFullJitter_IgnoresJitterAndHoldsRandToTheInterval(t *testing.T) {
	p := fullJitterPolicy()
	p.Jitter = 0.5
	p.Rand = func(n time.Duration) time.Duration { return n - 1 }
	assert.Equal(t, 2*time.Second, p.Delay(0), "the top of the interval, no ±Jitter on top")

	p.Rand = func(n time.Duration) time.Duration { return 10 * n }
	assert.Equal(t, 2*time.Second, p.Delay(0), "a draw past the interval is held to it")
	p.Rand = func(time.Duration) time.Duration { return -time.Second }
	assert.Equal(t, time.Duration(0), p.Delay(0), "a negative draw is zero")
}

func TestFullJitter_DefaultRandStaysInTheInterval(t *testing.T) {
	p := fullJitterPolicy()
	p.Rand = nil
	for range 100 {
		d := p.Delay(1)
		assert.True(t, d >= 0 && d <= 4*time.Second, d)
	}
}

func TestWithFullJitter_SetsIt(t *testing.T) {
	p := DefaultPolicy()
	WithFullJitter()(&p)
	assert.True(t, p.FullJitter)
}

func TestEvaluateRetry_DrawsTheBackoffAndWaitsTheRetryAfter(t *testing.T) {
	p := fullJitterPolicy()
	bo := newBackOff(p)
	attempt := 0
	now := time.Now()
	wait, plan := evaluateRetry(slog.Default(), "test", p, bo, &attempt, now, now, errors.New("no answer"))
	assert.Equal(t, retryPlanContinue, plan)
	assert.Equal(t, time.Second, wait, "half of the 2s backoff")

	wait, _ = evaluateRetry(slog.Default(), "test", p, bo, &attempt, now, now, &StatusError{Status: 429, RetryAfter: 5 * time.Second})
	assert.Equal(t, 5*time.Second, wait, "the Retry-After as given")
	wait, _ = evaluateRetry(slog.Default(), "test", p, bo, &attempt, now, now, &StatusError{Status: 503, RetryAfter: time.Minute})
	assert.Equal(t, 8*time.Second, wait, "capped at MaxDelay")
}

func TestJitter_DefaultUnchanged(t *testing.T) {
	p := Policy{BaseDelay: time.Second, MaxDelay: time.Minute, Factor: 2, Jitter: 0.25}
	for range 100 {
		d := p.Delay(0)
		assert.True(t, d >= 750*time.Millisecond && d <= 1250*time.Millisecond, d)
	}
}

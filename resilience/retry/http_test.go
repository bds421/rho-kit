package retry

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/bds421/rho-kit/core/v2/apperror"
)

func httpPolicy() Policy {
	return Policy{MaxRetries: 3, BaseDelay: time.Second, MaxDelay: 4 * time.Second, Factor: 2, RetryIf: RetryIfNotPermanent}
}

func TestAfterHTTP_ClassifiesTheAnswer(t *testing.T) {
	p := httpPolicy()
	for status, want := range map[int]bool{200: false, 204: false, 301: false, 400: false, 404: false, 408: true, 429: true, 500: true, 503: true} {
		_, retry := p.AfterHTTP(1, status, nil)
		assert.Equal(t, want, retry, "status %d", status)
	}
	_, retry := p.AfterHTTP(1, 0, errors.New("connection refused"))
	assert.True(t, retry, "no answer")
	_, retry = p.AfterHTTP(1, 0, context.DeadlineExceeded)
	assert.True(t, retry, "the lease ended the attempt")
	_, retry = p.AfterHTTP(1, 0, apperror.NewPermanent("address refused"))
	assert.False(t, retry, "RetryIf refuses")
	_, retry = p.AfterHTTP(1, 0, nil)
	assert.False(t, retry, "nothing failed")
}

func TestAfterHTTP_BacksOffAndStopsAfterTheAttempts(t *testing.T) {
	p := httpPolicy()
	var delays []time.Duration
	for attempt := 1; ; attempt++ {
		delay, retry := p.AfterHTTP(attempt, 503, nil)
		if !retry {
			assert.Equal(t, 4, attempt, "MaxRetries retries after the first attempt")
			break
		}
		delays = append(delays, delay)
	}
	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}, delays)

	p.MaxRetries = -1
	delay, retry := p.AfterHTTP(50, 500, nil)
	assert.True(t, retry, "unlimited")
	assert.Equal(t, 4*time.Second, delay, "capped")
}

func TestAfterHTTP_HonoursTheOverrideUpToMaxDelay(t *testing.T) {
	p := httpPolicy()
	p.DelayOverride = func(error) time.Duration { return 3 * time.Second }
	delay, _ := p.AfterHTTP(1, 429, errors.New("rate limited"))
	assert.Equal(t, 3*time.Second, delay)
	p.DelayOverride = func(error) time.Duration { return time.Hour }
	delay, _ = p.AfterHTTP(1, 429, errors.New("rate limited"))
	assert.Equal(t, 4*time.Second, delay)
	p.DelayOverride = func(error) time.Duration { panic("boom") }
	delay, _ = p.AfterHTTP(1, 429, errors.New("rate limited"))
	assert.Equal(t, time.Second, delay, "a panicking override falls back to the backoff")
}

func TestRetryableStatus(t *testing.T) {
	assert.True(t, RetryableStatus(408))
	assert.False(t, RetryableStatus(409))
}

func TestAfterHTTP_WaitsTheRetryAfterOfAStatusError(t *testing.T) {
	p := httpPolicy()
	delay, retry := p.AfterHTTP(1, 429, fmt.Errorf("send: %w", &StatusError{Status: 429, RetryAfter: 3 * time.Second}))
	assert.True(t, retry)
	assert.Equal(t, 3*time.Second, delay)

	delay, retry = p.AfterHTTP(1, 0, &StatusError{Status: 503, RetryAfter: time.Hour})
	assert.True(t, retry, "the status comes from the error")
	assert.Equal(t, 4*time.Second, delay, "capped at MaxDelay")

	_, retry = p.AfterHTTP(1, 0, &StatusError{Status: 404, RetryAfter: time.Second})
	assert.False(t, retry, "a final answer stays final")

	delay, _ = p.AfterHTTP(2, 0, &StatusError{Status: 503})
	assert.Equal(t, 2*time.Second, delay, "without Retry-After the backoff")

	p.DelayOverride = func(error) time.Duration { return 2 * time.Second }
	delay, _ = p.AfterHTTP(1, 0, &StatusError{Status: 429, RetryAfter: 3 * time.Second})
	assert.Equal(t, 2*time.Second, delay, "DelayOverride comes first")
}

func TestAfterHTTP_DrawsFullJitterButNotTheRetryAfter(t *testing.T) {
	p := httpPolicy()
	p.FullJitter = true
	var asked []time.Duration
	p.Rand = func(n time.Duration) time.Duration { asked = append(asked, n); return n / 2 }
	delay, _ := p.AfterHTTP(3, 503, nil)
	assert.Equal(t, 2*time.Second, delay, "half of the 4s backoff")
	assert.Equal(t, []time.Duration{4*time.Second + 1}, asked, "drawn from zero up to the backoff, both included")

	delay, _ = p.AfterHTTP(3, 429, &StatusError{Status: 429, RetryAfter: 3 * time.Second})
	assert.Equal(t, 3*time.Second, delay)
	assert.Len(t, asked, 1, "a Retry-After is not drawn")
}

func TestStatusError_SaysTheStatus(t *testing.T) {
	assert.Equal(t, "HTTP status 503", (&StatusError{Status: 503}).Error())
}

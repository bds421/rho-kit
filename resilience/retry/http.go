package retry

import (
	"log/slog"
	"net/http"
	"time"
)

// RetryableStatus reports whether an HTTP answer with status is worth
// trying again: 408 Request Timeout, 429 Too Many Requests and every 5xx.
// Any other answer is final; 2xx is success.
func RetryableStatus(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// AfterHTTP decides what follows attempt number attempt (1 for the first)
// at an HTTP endpoint, for work that is retried by scheduling it again
// rather than by waiting in place: a leased delivery or import whose next
// attempt time is stored. status is the answer's, 0 when none came; err is
// the failure, nil for an answer.
//
// It returns retry=false when nothing follows: a 2xx answer (done), a final
// one (another 4xx, a 3xx), an error p.RetryIf refuses (with no answer), or
// an attempt past p.MaxRetries (negative: unlimited). Otherwise it returns
// the delay before the next attempt: p.DelayOverride's for err when
// positive (a Retry-After), else the backoff for this attempt, at most
// p.MaxDelay. An attempt cut short by its lease ending fails with
// context.DeadlineExceeded and no answer, which is retried like a timeout
// unless p.RetryIf refuses it. MaxElapsedTime, StableReset and OnRetry do
// not apply. Panics on an invalid policy, like [Policy.Delay].
func (p Policy) AfterHTTP(attempt, status int, err error) (delay time.Duration, retry bool) {
	mustValidatePolicy("retry: Policy.AfterHTTP", p)
	logger := p.Logger
	if logger == nil {
		logger = slog.Default()
	}
	switch {
	case status >= 200 && status < 300:
		return 0, false
	case status != 0 && !RetryableStatus(status):
		return 0, false
	case status == 0 && err == nil:
		return 0, false
	case status == 0 && p.RetryIf != nil && !callRetryIf(logger, "retry", p.RetryIf, err):
		return 0, false
	case p.MaxRetries >= 0 && attempt > p.MaxRetries:
		return 0, false
	}
	delay = p.Delay(max(attempt-1, 0))
	if p.DelayOverride != nil && err != nil {
		if override := callDelayOverride(logger, "retry", p.DelayOverride, err); override > 0 {
			delay = override
		}
	}
	return clampDelay(delay, p.MaxDelay), true
}

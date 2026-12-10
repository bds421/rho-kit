package retry

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"
)

// RetryableStatus reports whether an HTTP answer with status is worth
// trying again: 408 Request Timeout, 429 Too Many Requests and every 5xx.
// Any other answer is final; 2xx is success.
func RetryableStatus(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// StatusError is an HTTP answer outside 2xx as an error, with the wait
// its Retry-After header asked for (httpx.ParseRetryAfter reads one);
// zero without one. Do, DoWith, Loop and [Policy.AfterHTTP] wait a
// positive RetryAfter, at most MaxDelay, instead of the backoff unless
// DelayOverride gives a wait; AfterHTTP called with status 0 takes
// Status from it. Wrap it to add context; errors.As finds it.
type StatusError struct {
	Status     int
	RetryAfter time.Duration
}

// Error says the status alone, for the caller to wrap with its context.
func (e *StatusError) Error() string { return "HTTP status " + strconv.Itoa(e.Status) }

// AfterHTTP decides what follows attempt number attempt (1 for the first)
// at an HTTP endpoint, for work that is retried by scheduling it again
// rather than by waiting in place: a leased delivery or import whose next
// attempt time is stored. status is the answer's, 0 when none came (or
// the one a [StatusError] in err carries); err is the failure, nil for an
// answer.
//
// It returns retry=false when nothing follows: a 2xx answer (done), a final
// one (another 4xx, a 3xx), an error p.RetryIf refuses (with no answer), or
// an attempt past p.MaxRetries (negative: unlimited). Otherwise it returns
// the delay before the next attempt: p.DelayOverride's for err when
// positive, else the Retry-After of a [StatusError] in err when positive,
// else the backoff for this attempt (drawn under FullJitter), at most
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
	if se, ok := errors.AsType[*StatusError](err); ok && status == 0 {
		status = se.Status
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
	if err != nil {
		if asked := askedDelay(logger, "retry", p, err); asked > 0 {
			return clampDelay(asked, p.MaxDelay), true
		}
	}
	return p.Delay(max(attempt-1, 0)), true
}

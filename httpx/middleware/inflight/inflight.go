package inflight

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/bds421/rho-kit/httpx/v2"
	"github.com/bds421/rho-kit/resilience/v2/bulkhead"
)

// defaultRetryAfter is long enough for a burst to pass, short enough
// that a client retrying after it finds a free slot soon.
const defaultRetryAfter = time.Second

// maxRetryAfter bounds WithRetryAfter; a server busy for longer is down.
const maxRetryAfter = 24 * time.Hour

// Option configures [Middleware].
type Option func(*config)

type config struct {
	retryAfter time.Duration
	writeError func(w http.ResponseWriter, r *http.Request, status int, message string)
}

// WithRetryAfter sets the Retry-After of a refused request, rounded up
// to whole seconds (default 1 s). Panics if d is not positive or above
// maxRetryAfter.
func WithRetryAfter(d time.Duration) Option {
	if d <= 0 || d > maxRetryAfter {
		panic("middleware/inflight: WithRetryAfter requires a duration above 0 and at most 24h")
	}
	return func(c *config) { c.retryAfter = d }
}

// WithErrorWriter writes the 503 of a refused request in the service's
// own error format, such as RFC 9457 problem details, in place of the
// kit's JSON error. Retry-After is set before write is called. Panics if
// write is nil.
func WithErrorWriter(write func(w http.ResponseWriter, r *http.Request, status int, message string)) Option {
	if write == nil {
		panic("middleware/inflight: WithErrorWriter requires a non-nil writer")
	}
	return func(c *config) { c.writeError = write }
}

// Middleware runs each request while it holds a slot of slots and
// refuses it with 503 and Retry-After when none frees within the
// bulkhead's wait or before the request's deadline, or when as many as
// the bulkhead's queue allows already wait. A request whose client went
// away while it waited gets no answer. The slot is held until the
// handler returns, a panic included. Panics if slots is nil, or if it
// lets callers wait without a cap on how many ([bulkhead.WithMaxQueue]):
// under overload they would pile up for the whole wait.
func Middleware(slots *bulkhead.Bulkhead, opts ...Option) func(http.Handler) http.Handler {
	if slots == nil {
		panic("middleware/inflight: Middleware requires a bulkhead")
	}
	if slots.MaxQueueWait() > 0 && slots.MaxQueue() == 0 {
		panic("middleware/inflight: a bulkhead that waits needs WithMaxQueue")
	}
	cfg := config{retryAfter: defaultRetryAfter, writeError: defaultWriteError}
	for _, opt := range opts {
		if opt == nil {
			panic("middleware/inflight: Middleware option must not be nil")
		}
		opt(&cfg)
	}
	retryAfter := strconv.FormatInt(int64((cfg.retryAfter+time.Second-1)/time.Second), 10)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			release, err := slots.Acquire(r.Context())
			if errors.Is(err, context.Canceled) {
				return // the client is gone; nobody reads an answer
			}
			if err != nil {
				w.Header().Set("Retry-After", retryAfter)
				cfg.writeError(w, r, http.StatusServiceUnavailable, "server busy")
				return
			}
			defer release()
			next.ServeHTTP(w, r)
		})
	}
}

func defaultWriteError(w http.ResponseWriter, _ *http.Request, status int, message string) {
	httpx.WriteError(w, status, message)
}

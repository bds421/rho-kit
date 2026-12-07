package inflight

import (
	"bytes"
	"context"
	"errors"
	"io"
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

// DefaultPrefetch is how much of a body [Middleware] reads before it
// takes a slot unless [WithPrefetch] says otherwise: the body of most
// JSON calls.
const DefaultPrefetch = 64 << 10

// Option configures [Middleware].
type Option func(*config)

type config struct {
	retryAfter time.Duration
	prefetch   int64
	exempt     []func(*http.Request) bool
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

// WithExempt passes the requests exempt names to the next handler
// without a slot, such as long requests with a bound of their own.
// Repeated options add predicates; a request any of them names is
// exempt. exempt runs on every request; it must be cheap and must not
// read the body. Panics if exempt is nil.
func WithExempt(exempt func(*http.Request) bool) Option {
	if exempt == nil {
		panic("middleware/inflight: WithExempt requires a non-nil predicate")
	}
	return func(c *config) { c.exempt = append(c.exempt, exempt) }
}

// WithPrefetch sets how many bytes of a body are read before the request
// takes a slot (default [DefaultPrefetch]); 0 reads none. A client that
// trickles its body then waits for it without holding a slot; bound how
// long with the stack's body deadline. The bytes read are held in memory
// until the handler reads them. Panics if n is negative.
func WithPrefetch(n int64) Option {
	if n < 0 {
		panic("middleware/inflight: WithPrefetch requires n >= 0")
	}
	return func(c *config) { c.prefetch = n }
}

// Middleware runs each request while it holds a slot of slots and
// refuses it with 503 and Retry-After when none frees within the
// bulkhead's wait or before the request's deadline, or when as many as
// the bulkhead's queue allows already wait. Before it waits, it reads up
// to the prefetch of the body ([WithPrefetch]), so a body that arrives
// slowly holds no slot while it arrives. A request whose client went away
// while it waited gets no answer. The slot is held until the handler
// returns, a panic included. Panics if slots is nil, or if it lets
// callers wait without a cap on how many ([bulkhead.WithMaxQueue]):
// under overload they would pile up for the whole wait.
func Middleware(slots *bulkhead.Bulkhead, opts ...Option) func(http.Handler) http.Handler {
	if slots == nil {
		panic("middleware/inflight: Middleware requires a bulkhead")
	}
	if slots.MaxQueueWait() > 0 && slots.MaxQueue() == 0 {
		panic("middleware/inflight: a bulkhead that waits needs WithMaxQueue")
	}
	cfg := config{retryAfter: defaultRetryAfter, prefetch: DefaultPrefetch, writeError: defaultWriteError}
	for _, opt := range opts {
		if opt == nil {
			panic("middleware/inflight: Middleware option must not be nil")
		}
		opt(&cfg)
	}
	retryAfter := strconv.FormatInt(int64((cfg.retryAfter+time.Second-1)/time.Second), 10)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if cfg.isExempt(r) {
				next.ServeHTTP(w, r)
				return
			}
			prefetch(r, cfg.prefetch)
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

func (c *config) isExempt(r *http.Request) bool {
	for _, exempt := range c.exempt {
		if exempt(r) {
			return true
		}
	}
	return false
}

// prefetch reads up to n bytes of r's body and puts them back in front
// of the rest. A read error (a deadline, a body over its limit) is kept
// for the handler, which reads it after the bytes that came.
func prefetch(r *http.Request, n int64) {
	if n == 0 || r.Body == nil || r.Body == http.NoBody {
		return
	}
	size := n
	if r.ContentLength >= 0 && r.ContentLength < n {
		size = r.ContentLength + 1 // +1 to see EOF without a second buffer
	}
	buf := bytes.NewBuffer(make([]byte, 0, size))
	_, err := buf.ReadFrom(io.LimitReader(r.Body, n))
	rest := r.Body
	switch {
	case err != nil:
		rest = &failed{err: err, Closer: r.Body}
	case int64(buf.Len()) < n:
		rest = &failed{err: io.EOF, Closer: r.Body}
	}
	r.Body = &replay{Reader: io.MultiReader(buf, rest), Closer: r.Body}
}

// replay reads the prefetched bytes, then the rest of the body.
type replay struct {
	io.Reader
	io.Closer
}

// failed is a body that has ended, by EOF or an error.
type failed struct {
	err error
	io.Closer
}

func (f *failed) Read([]byte) (int, error) { return 0, f.err }

func defaultWriteError(w http.ResponseWriter, _ *http.Request, status int, message string) {
	httpx.WriteError(w, status, message)
}

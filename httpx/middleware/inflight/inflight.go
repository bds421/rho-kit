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
	// prefetching bounds the prefetches at once (WithMaxPrefetching); 0
	// is the bulkhead's capacity.
	prefetching int
	exempt      []func(*http.Request) bool
	writeError  func(w http.ResponseWriter, r *http.Request, status int, message string)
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
// until the handler reads them; WithMaxPrefetching bounds how many requests
// hold them at once. Panics if n is negative.
func WithPrefetch(n int64) Option {
	if n < 0 {
		panic("middleware/inflight: WithPrefetch requires n >= 0")
	}
	return func(c *config) { c.prefetch = n }
}

// WithMaxPrefetching bounds how many requests read their body before a
// slot at once (default: the bulkhead's capacity), so prefetches hold at
// most n times the prefetch in memory. A request with a body beyond them
// is refused with 503 and Retry-After; a request without a body does not
// count. Panics if n is not positive.
func WithMaxPrefetching(n int) Option {
	if n <= 0 {
		panic("middleware/inflight: WithMaxPrefetching requires n > 0")
	}
	return func(c *config) { c.prefetching = n }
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
	if cfg.prefetching == 0 {
		cfg.prefetching = slots.Capacity()
	}
	l := &limiter{
		config:      cfg,
		slots:       slots,
		prefetching: make(chan struct{}, cfg.prefetching),
		retryAfter:  strconv.FormatInt(int64((cfg.retryAfter+time.Second-1)/time.Second), 10),
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { l.serve(next, w, r) })
	}
}

// limiter is one Middleware: its settings, slots and prefetches.
type limiter struct {
	config
	slots       *bulkhead.Bulkhead
	prefetching chan struct{}
	retryAfter  string
}

func (l *limiter) serve(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if l.isExempt(r) {
		next.ServeHTTP(w, r)
		return
	}
	if !l.read(r) {
		l.refuse(w, r)
		return
	}
	release, err := l.slots.Acquire(r.Context())
	if errors.Is(err, context.Canceled) {
		return // the client is gone; nobody reads an answer
	}
	if err != nil {
		l.refuse(w, r)
		return
	}
	defer release()
	next.ServeHTTP(w, r)
}

// read prefetches r's body, or reports false when as many requests as
// allowed already read theirs.
func (l *limiter) read(r *http.Request) bool {
	if l.prefetch == 0 || !hasBody(r) {
		return true
	}
	select {
	case l.prefetching <- struct{}{}:
		defer func() { <-l.prefetching }()
		prefetch(r, l.prefetch)
		return true
	default:
		return false
	}
}

func (l *limiter) refuse(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Retry-After", l.retryAfter)
	l.writeError(w, r, http.StatusServiceUnavailable, "server busy")
}

func (c *config) isExempt(r *http.Request) bool {
	for _, exempt := range c.exempt {
		if exempt(r) {
			return true
		}
	}
	return false
}

func hasBody(r *http.Request) bool { return r.Body != nil && r.Body != http.NoBody }

// initialPrefetch is the buffer a prefetch starts with; it grows as bytes
// arrive, never on what Content-Length announces.
const initialPrefetch = 4 << 10

// prefetch reads up to n bytes of r's body and puts them back in front
// of the rest. A read error (a deadline, a body over its limit) is kept
// for the handler, which reads it after the bytes that came.
func prefetch(r *http.Request, n int64) {
	size := min(n, initialPrefetch)
	if r.ContentLength >= 0 && r.ContentLength < size {
		size = r.ContentLength + 1 // +1 to see EOF without growing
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

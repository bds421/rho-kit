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
	"github.com/bds421/rho-kit/httpx/v2/middleware/stack"
	"github.com/bds421/rho-kit/resilience/v2/bulkhead"
)

// defaultRetryAfter is long enough for a burst to pass, short enough
// that a client retrying after it finds a free slot soon.
const defaultRetryAfter = time.Second

// maxRetryAfter bounds WithRetryAfter; a server busy for longer is down.
const maxRetryAfter = 24 * time.Hour

// DefaultPrefetch is how much of a body [Middleware] reads before it
// takes a slot unless [WithPrefetch] says otherwise: the whole body of a
// JSON call (the kit's 1 MiB body limit for JSON APIs).
const DefaultPrefetch = 1 << 20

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

// WithPrefetch sets how much of a body is read before the request takes
// a slot (default [DefaultPrefetch]); 0 reads none. Set it to the largest
// body an ordinary route takes, so a body is in before its request holds
// a slot: a client that sends its body slowly then holds none. What it
// reads is held in memory, growing as bytes arrive, never on what
// Content-Length announces; the stack's body deadline
// ([stack.WithBodyDeadline]) bounds how long a client may take. The rest
// of a larger body is read while the request holds its slot, under that
// deadline started over, so it must arrive at the minimum rate. Panics if
// n is negative.
func WithPrefetch(n int64) Option {
	if n < 0 {
		panic("middleware/inflight: WithPrefetch requires n >= 0")
	}
	return func(c *config) { c.prefetch = n }
}

// Middleware runs each request while it holds a slot of slots and
// refuses it with 503 and Retry-After when none frees within the
// bulkhead's wait or before the request's deadline, or when as many as
// the bulkhead's queue allows already wait. Before it waits, it reads the
// body up to the prefetch ([WithPrefetch]), so a body that arrives slowly
// holds no slot while it arrives. A request whose client went away while
// it waited gets no answer. The slot is held until the handler returns, a
// panic included. Panics if slots is nil, or if it lets callers wait
// without a cap on how many ([bulkhead.WithMaxQueue]): under overload
// they would pile up for the whole wait.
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
	l := &limiter{
		config:     cfg,
		slots:      slots,
		retryAfter: strconv.FormatInt(int64((cfg.retryAfter+time.Second-1)/time.Second), 10),
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { l.serve(next, w, r) })
	}
}

// limiter is one Middleware: its settings and slots.
type limiter struct {
	config
	slots      *bulkhead.Bulkhead
	retryAfter string
}

func (l *limiter) serve(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if l.isExempt(r) {
		next.ServeHTTP(w, r)
		return
	}
	if l.prefetch > 0 && r.Body != nil && r.Body != http.NoBody {
		prefetch(r, l.prefetch)
	}
	release, err := l.slots.Acquire(r.Context())
	if errors.Is(err, context.Canceled) {
		return // the client is gone; nobody reads an answer
	}
	if err != nil {
		w.Header().Set("Retry-After", l.retryAfter)
		l.writeError(w, r, http.StatusServiceUnavailable, "server busy")
		return
	}
	defer release()
	next.ServeHTTP(w, r)
}

func (l *limiter) isExempt(r *http.Request) bool {
	for _, exempt := range l.exempt {
		if exempt(r) {
			return true
		}
	}
	return false
}

// initialPrefetch is the buffer a prefetch starts with; it doubles as
// bytes arrive, up to the prefetch, never on what Content-Length
// announces.
const initialPrefetch = 4 << 10

// prefetch reads r's body up to n bytes and puts them back in front of
// the rest. A read error (a deadline, a body over its limit) is kept for
// the handler, which reads it after the bytes that came. If more may
// follow, the body deadline starts over for the rest.
func prefetch(r *http.Request, n int64) {
	body := r.Body
	buf := make([]byte, 0, min(n, initialPrefetch))
	var err error
	for int64(len(buf)) < n && err == nil {
		if len(buf) == cap(buf) {
			grown := make([]byte, len(buf), min(2*int64(cap(buf)), n))
			copy(grown, buf)
			buf = grown
		}
		var k int
		k, err = body.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+k]
	}
	rest := io.Reader(body)
	switch {
	case errors.Is(err, io.EOF):
		rest = eof{}
	case err != nil:
		rest = &failed{err: err}
	default:
		stack.RestartBodyDeadline(body)
	}
	r.Body = &replay{Reader: io.MultiReader(bytes.NewReader(buf), rest), Closer: body}
}

// replay reads the prefetched bytes, then the rest of the body.
type replay struct {
	io.Reader
	io.Closer
}

// eof is a body that has ended.
type eof struct{}

func (eof) Read([]byte) (int, error) { return 0, io.EOF }

// failed is a body that ended with err.
type failed struct{ err error }

func (f *failed) Read([]byte) (int, error) { return 0, f.err }

func defaultWriteError(w http.ResponseWriter, _ *http.Request, status int, message string) {
	httpx.WriteError(w, status, message)
}

package inflight

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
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
// takes a slot unless [WithPrefetch] says otherwise: the whole body of
// most JSON calls. Larger bodies are uploads, which belong on streaming
// routes.
const DefaultPrefetch = 64 << 10

// DefaultPrefetchBudget is how many bytes all requests together may hold
// before their slot unless [WithPrefetchBudget] says otherwise.
const DefaultPrefetchBudget = 64 << 20

// Option configures [Middleware].
type Option func(*config)

type config struct {
	retryAfter time.Duration
	prefetch   int64
	budget     int64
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
// Content-Length announces, within the prefetch budget
// ([WithPrefetchBudget]); the stack's body deadline
// ([stack.WithBodyDeadline]) bounds how long a client may take. The rest
// of a larger body is read while the request holds its slot, under that
// deadline started over, so it must arrive at the minimum rate; without a
// body deadline such a request is refused. Panics if n is negative.
func WithPrefetch(n int64) Option {
	if n < 0 {
		panic("middleware/inflight: WithPrefetch requires n >= 0")
	}
	return func(c *config) { c.prefetch = n }
}

// WithPrefetchBudget bounds the bytes all requests together hold before
// their slot (default [DefaultPrefetchBudget]); each holds its buffer
// until its handler returns. A request that finds it spent is refused
// with 503 and Retry-After. A client must send bytes to hold them, and
// the body deadline bounds how long, so filling it takes many fast
// clients. Panics if n is not positive.
func WithPrefetchBudget(n int64) Option {
	if n <= 0 {
		panic("middleware/inflight: WithPrefetchBudget requires n > 0")
	}
	return func(c *config) { c.budget = n }
}

// Middleware runs each request while it holds a slot of slots and
// refuses it with 503 and Retry-After when none frees within the
// bulkhead's wait or before the request's deadline, or when as many as
// the bulkhead's queue allows already wait. Before it waits, it reads the
// body up to the prefetch ([WithPrefetch]), so a body that arrives slowly
// holds no slot while it arrives; it refuses a request when the prefetch
// budget is spent, or when more of its body follows and no body deadline
// bounds it (fail closed). A request whose client went away while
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
	cfg := config{retryAfter: defaultRetryAfter, prefetch: DefaultPrefetch, budget: DefaultPrefetchBudget, writeError: defaultWriteError}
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
	// reserved is the prefetch budget the requests under way hold.
	reserved atomic.Int64
}

func (l *limiter) serve(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if l.isExempt(r) {
		next.ServeHTTP(w, r)
		return
	}
	if l.prefetch > 0 && r.Body != nil && r.Body != http.NoBody {
		held, ok := l.read(r)
		defer l.reserved.Add(-held) // the buffer lives until the handler is done
		if !ok {
			l.refuse(w, r)
			return
		}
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

func (l *limiter) refuse(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Retry-After", l.retryAfter)
	l.writeError(w, r, http.StatusServiceUnavailable, "server busy")
}

// reserve takes n bytes of the prefetch budget, or reports false when
// the prefetches under way already hold it.
func (l *limiter) reserve(n int64) bool {
	if l.reserved.Add(n) > l.budget {
		l.reserved.Add(-n)
		return false
	}
	return true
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

// read reads r's body up to the prefetch and puts the bytes back in
// front of the rest, reserving the buffer against the prefetch budget as
// it grows. It returns the bytes it reserved and false when the budget
// is spent, or when more of the body follows and no body deadline
// ([stack.RestartBodyDeadline]) bounds how slowly it may come while the
// request holds its slot: it fails closed. A read error (a deadline, a
// body over its limit) is kept for the handler, which reads it after the
// bytes that came.
func (l *limiter) read(r *http.Request) (held int64, ok bool) {
	body := r.Body
	size := min(l.prefetch, initialPrefetch)
	if r.ContentLength >= 0 && r.ContentLength < size {
		size = r.ContentLength + 1 // +1 to see EOF without growing
	}
	if !l.reserve(size) {
		return 0, false
	}
	held = size
	buf := make([]byte, 0, size)
	var err error
	for int64(len(buf)) < l.prefetch && err == nil {
		if len(buf) == cap(buf) {
			grow := min(2*int64(cap(buf)), l.prefetch) - int64(cap(buf))
			if !l.reserve(grow) {
				return held, false
			}
			held += grow
			grown := make([]byte, len(buf), int64(cap(buf))+grow)
			copy(grown, buf)
			buf = grown
		}
		var k int
		k, err = body.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+k]
	}
	rest := io.Reader(body)
	if err == nil {
		// The prefetch is full: one more byte tells a body that ends here
		// from one that goes on.
		var next [1]byte
		if _, err = io.ReadFull(body, next[:]); err == nil {
			rest = io.MultiReader(bytes.NewReader(next[:]), body)
		}
	}
	switch {
	case errors.Is(err, io.EOF):
		rest = eof{}
	case err != nil:
		rest = &failed{err: err}
	case !stack.RestartBodyDeadline(r):
		return held, false
	}
	r.Body = &replay{Reader: io.MultiReader(bytes.NewReader(buf), rest), Closer: body}
	return held, true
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

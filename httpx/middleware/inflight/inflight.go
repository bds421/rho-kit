package inflight

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bds421/rho-kit/httpx/v2"
	"github.com/bds421/rho-kit/httpx/v2/middleware/clientip"
	"github.com/bds421/rho-kit/httpx/v2/middleware/stack"
	"github.com/bds421/rho-kit/resilience/v2/bulkhead"
)

// defaultRetryAfter is long enough for a burst to pass, short enough
// that a client retrying after it finds a free slot soon.
const defaultRetryAfter = time.Second

// maxRetryAfter bounds WithRetryAfter; a server busy for longer is down.
const maxRetryAfter = 24 * time.Hour

// DefaultMaxBody is the largest body [Middleware] takes unless
// [WithMaxBody] says otherwise: the kit's body limit for JSON APIs.
// Larger bodies are uploads, which belong on streaming routes.
const DefaultMaxBody = 1 << 20

// DefaultBodyBudget is how many body bytes all requests together may
// hold before their slot unless [WithBodyBudget] says otherwise.
const DefaultBodyBudget = 64 << 20

// readChunk is the most one read of a body takes at once.
const readChunk = 4 << 10

// Option configures [Middleware].
type Option func(*config)

type config struct {
	retryAfter time.Duration
	maxBody    int64
	budget     int64
	perAddress int64
	trusted    []*net.IPNet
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

// WithErrorWriter writes the middleware's own answers (503 when it
// refuses a request, 408 and 413 for a body it could not read) in the
// service's own error format, such as RFC 9457 problem details, in place
// of the kit's JSON error. Retry-After is set before write is called for
// a 503. Panics if write is nil.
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

// WithMaxBody sets the largest body a request may carry (default
// [DefaultMaxBody]): the largest an ordinary route takes. A larger one is
// answered 413 before the request takes a slot. Panics if n is not
// positive.
func WithMaxBody(n int64) Option {
	if n <= 0 {
		panic("middleware/inflight: WithMaxBody requires n > 0")
	}
	return func(c *config) { c.maxBody = n }
}

// WithBodyBudget bounds the body bytes all requests together hold before
// their slot (default [DefaultBodyBudget]). A body is held in chunks of
// 4 KiB, and a chunk counts once bytes arrived for it, so the budget is
// the memory the bodies take. A request holds its chunks until its handler
// returns; one that finds the budget spent is refused with 503 and
// Retry-After. The budget is shared before anyone is signed in, so
// clients that hold large bodies open can spend it ([WithBodyBudgetPerAddress]
// caps one address's share); size it to at least
// the rate limit's allowance per second times the maximum body times how
// long a body is held (docs/ai/http.md). Panics if n is not positive.
func WithBodyBudget(n int64) Option {
	if n <= 0 {
		panic("middleware/inflight: WithBodyBudget requires n > 0")
	}
	return func(c *config) { c.budget = n }
}

// WithBodyBudgetPerAddress bounds the body bytes the requests of one client
// address hold before their slot, so one client cannot spend the shared
// [WithBodyBudget] for everyone: a request past its address's share is
// refused with 503 and Retry-After. The address is the one
// [clientip.ClientIPWithTrustedProxies] finds behind trusted, an IPv6
// address counted by its /64 ([clientip.Key]); pass the proxies the rate
// limit trusts, as behind a proxy that is not trusted every client is the
// proxy, and an address that does not parse counts as one shared address.
// It is counted in the same 4 KiB chunks as the budget, so n must hold the
// largest body ([WithMaxBody]) rounded up to them: [Middleware] panics
// otherwise, as a larger body could never be taken. Panics if n is not
// positive.
func WithBodyBudgetPerAddress(n int64, trusted []*net.IPNet) Option {
	if n <= 0 {
		panic("middleware/inflight: WithBodyBudgetPerAddress requires n > 0")
	}
	return func(c *config) { c.perAddress, c.trusted = n, trusted }
}

// Middleware runs each request while it holds a slot of slots and
// refuses it with 503 and Retry-After when none frees within the
// bulkhead's wait or before the request's deadline, or when as many as
// the bulkhead's queue allows already wait. Before it waits, it reads the
// whole body ([WithMaxBody], [WithBodyBudget]), so a client that sends
// its body slowly holds no slot, and a request never reads its body while
// it holds one. The stack's body deadline ([stack.WithBodyDeadline])
// bounds how slowly a body may come; a request with a body but no such
// deadline is refused (it fails closed). A body that fails to arrive is
// answered 408, one too large 413, both without a slot. A request whose
// client went away gets no answer. The slot is held until the handler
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
	cfg := config{retryAfter: defaultRetryAfter, maxBody: DefaultMaxBody, budget: DefaultBodyBudget, writeError: defaultWriteError}
	for _, opt := range opts {
		if opt == nil {
			panic("middleware/inflight: Middleware option must not be nil")
		}
		opt(&cfg)
	}
	if cfg.perAddress > 0 && cfg.perAddress < (cfg.maxBody+readChunk-1)/readChunk*readChunk {
		panic("middleware/inflight: WithBodyBudgetPerAddress must hold the largest body (WithMaxBody) in 4 KiB chunks")
	}
	l := &limiter{
		config:     cfg,
		slots:      slots,
		retryAfter: strconv.FormatInt(int64((cfg.retryAfter+time.Second-1)/time.Second), 10),
		byAddress:  map[string]int64{},
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { l.serve(next, w, r) })
	}
}

// limiter is one Middleware: its settings, slots and body budget.
type limiter struct {
	config
	slots      *bulkhead.Bulkhead
	retryAfter string
	// reserved is the body budget the requests under way hold.
	reserved atomic.Int64
	// byAddress is what each address's requests hold of it, with
	// WithBodyBudgetPerAddress; an address holding nothing has no entry.
	mu        sync.Mutex
	byAddress map[string]int64
}

func (l *limiter) serve(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if l.isExempt(r) {
		next.ServeHTTP(w, r)
		return
	}
	if _, read := r.Body.(*replay); !read && r.Body != nil && r.Body != http.NoBody {
		// A second limit in the chain finds the body already in memory.
		address := l.address(r)
		held, status := l.read(r, address)
		defer l.give(address, held) // the body lives until the handler is done
		if status != 0 {
			l.answer(w, r, status)
			return
		}
	}
	release, err := l.slots.Acquire(r.Context())
	if errors.Is(err, context.Canceled) {
		return // the client is gone; nobody reads an answer
	}
	if err != nil {
		l.answer(w, r, http.StatusServiceUnavailable)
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

// answer writes the middleware's own answer, nothing when the client is
// gone.
func (l *limiter) answer(w http.ResponseWriter, r *http.Request, status int) {
	switch {
	case r.Context().Err() != nil && status != http.StatusServiceUnavailable:
		return
	case status == http.StatusServiceUnavailable:
		w.Header().Set("Retry-After", l.retryAfter)
		l.writeError(w, r, status, "server busy")
	case status == http.StatusRequestEntityTooLarge:
		l.writeError(w, r, status, "request body too large")
	default:
		l.writeError(w, r, status, "request body did not arrive in time")
	}
}

// read reads r's whole body and hands it on from memory. It keeps the body
// in chunks of readChunk bytes and charges the body budget with a chunk
// once bytes arrived for it, so what it holds is what it charged. It
// returns what it charged and, when it could not take the body, the
// status to answer: 503 when the budget is spent or r has no body
// deadline, 413 for a body over the maximum, 408 when the body failed to
// arrive.
func (l *limiter) read(r *http.Request, address string) (held int64, status int) {
	if !stack.HasBodyDeadline(r) {
		return 0, http.StatusServiceUnavailable // fail closed: nothing bounds the body
	}
	var chunks []io.Reader
	var last []byte
	var size int64
	var scratch [readChunk]byte
	for {
		k, err := r.Body.Read(scratch[:])
		if size += int64(k); size > l.maxBody {
			return held, http.StatusRequestEntityTooLarge
		}
		for arrived := scratch[:k]; len(arrived) > 0; {
			if len(last) == cap(last) {
				if !l.reserve(address, readChunk) {
					return held, http.StatusServiceUnavailable
				}
				held += readChunk
				if last != nil {
					chunks = append(chunks, bytes.NewReader(last))
				}
				last = make([]byte, 0, readChunk)
			}
			n := min(len(arrived), cap(last)-len(last))
			last, arrived = append(last, arrived[:n]...), arrived[n:]
		}
		var tooLarge *http.MaxBytesError
		switch {
		case errors.Is(err, io.EOF):
			r.Body = &replay{Reader: io.MultiReader(append(chunks, bytes.NewReader(last))...), Closer: r.Body}
			return held, 0
		case errors.As(err, &tooLarge):
			return held, http.StatusRequestEntityTooLarge
		case err != nil:
			return held, http.StatusRequestTimeout
		}
	}
}

// address is r's client address as WithBodyBudgetPerAddress counts it, ""
// without that option.
func (l *limiter) address(r *http.Request) string {
	if l.perAddress == 0 {
		return ""
	}
	return clientip.Key(clientip.ClientIPWithTrustedProxies(r, l.trusted))
}

// reserve takes n bytes of the body budget and of address's share, or
// reports false when the requests under way already hold either.
func (l *limiter) reserve(address string, n int64) bool {
	if l.perAddress == 0 {
		return l.reserveShared(n)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byAddress[address]+n > l.perAddress || !l.reserveShared(n) {
		return false // the address's share first: a refused one never touches the rest
	}
	l.byAddress[address] += n
	return true
}

// reserveShared takes n bytes of the budget all requests share.
func (l *limiter) reserveShared(n int64) bool {
	if l.reserved.Add(n) > l.budget {
		l.reserved.Add(-n)
		return false
	}
	return true
}

// give returns n bytes that address's request held.
func (l *limiter) give(address string, n int64) {
	if n == 0 {
		return
	}
	l.reserved.Add(-n)
	if l.perAddress == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byAddress[address] -= n; l.byAddress[address] <= 0 {
		delete(l.byAddress, address)
	}
}

// replay is a body read into memory; Close closes the original.
type replay struct {
	io.Reader
	io.Closer
}

func defaultWriteError(w http.ResponseWriter, _ *http.Request, status int, message string) {
	httpx.WriteError(w, status, message)
}

package stack

import (
	"context"
	"net/http"
	"time"
)

// ordinaryKey marks a request's context as an ordinary request's.
type ordinaryKey struct{}

// budgetKey holds an ordinary request's body under its deadline, for
// RestartBodyDeadline, which finds it whatever wraps the body since.
type budgetKey struct{}

// IsOrdinary reports whether [Default] runs r as an ordinary request:
// under the buffering timeout, neither a WebSocket upgrade on
// [WithWebSocketPaths], a read under [WithStaticPaths] nor a
// [WithStreamingRoutes] route. Middleware inside the stack (an app's
// phases, the router) uses it to treat only short requests one way, such
// as an in-flight limit that long requests must not fill. A request that
// did not pass through Default is not ordinary.
func IsOrdinary(r *http.Request) bool {
	ordinary, _ := r.Context().Value(ordinaryKey{}).(bool)
	return ordinary
}

// defaultBodyEnd bounds a body budget when neither the timeout nor the
// server's ReadTimeout does.
const defaultBodyEnd = 30 * time.Second

// WithBodyDeadline bounds how the body of an ordinary request
// ([IsOrdinary]) may arrive, as a streaming route's MinRate and Idle do
// ([StreamingRoute]): each read waits at most idle for the client's next
// bytes, and all reads together at most idle + read/minRate (minRate in
// bytes per second, 0 leaves only idle). A client that trickles its body
// is cut off: its reads fail with [ErrTransferTooSlow] or a deadline
// error, and the handler answers its error. The deadline is armed only
// while a read waits, so a handler that stops reading before EOF is not
// cut off later. All reads end by the request's timeout or the server's
// ReadTimeout, whichever comes first (30 s when neither is set), and
// what net/http reads after the handler waits at most idle. Without it,
// a body is bounded only by the server's ReadTimeout, and a request that holds a resource (an in-flight slot, a
// database connection) while its body trickles holds it that long.
// Panics if idle is not positive or minRate is negative.
func WithBodyDeadline(idle time.Duration, minRate int64) Option {
	if idle <= 0 || minRate < 0 {
		panic("stack: WithBodyDeadline requires idle > 0 and minRate >= 0")
	}
	return func(cfg *Config) { cfg.BodyIdle, cfg.BodyMinRate = idle, minRate }
}

// ordinary marks the request as ordinary and puts its body under the
// body deadline, then runs next.
func (cfg *Config) ordinary(next http.Handler) http.Handler {
	var request time.Duration
	if cfg.EnableTimeout && cfg.Timeout > 0 {
		request = cfg.Timeout
	}
	idle, minRate := cfg.BodyIdle, cfg.BodyMinRate
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), ordinaryKey{}, true))
		if idle <= 0 || r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		rc := http.NewResponseController(w)
		body := &budgetBody{ReadCloser: r.Body, budget: &transferBudget{
			idle: idle, minRate: minRate, end: time.Now().Add(bodyEnd(r, request)), set: rc.SetReadDeadline, now: time.Now,
		}}
		r.Body = body
		r = r.WithContext(context.WithValue(r.Context(), budgetKey{}, body))
		// What net/http still reads after the handler (the drain of an
		// unread body) waits at most idle, as after a streaming route; a
		// handler the timeout left behind reads no more.
		defer func() {
			body.ended.Store(true)
			_ = rc.SetReadDeadline(time.Now().Add(idle))
		}()
		next.ServeHTTP(w, r)
	})
}

// bodyEnd is how long a body may take in all: the request's timeout, but
// never past the server's ReadTimeout, which bounded it before the
// budget moved the deadline; defaultBodyEnd when neither is set.
func bodyEnd(r *http.Request, request time.Duration) time.Duration {
	if srv, ok := r.Context().Value(http.ServerContextKey).(*http.Server); ok && srv.ReadTimeout > 0 {
		if request <= 0 || srv.ReadTimeout < request {
			request = srv.ReadTimeout
		}
	}
	if request <= 0 {
		return defaultBodyEnd
	}
	return request
}

// RestartBodyDeadline starts r's body deadline ([WithBodyDeadline]) over,
// as if nothing had been read, and reports whether r has one: the bytes
// read so far earn the rest of the body no time at the minimum rate.
// Middleware that reads the first bytes of a body before it takes a
// resource (an in-flight slot) calls it, so the rest must come at the
// minimum rate while the request holds the resource. The deadline is
// found through r's context, so a body wrapped since (a size limit) does
// not hide it. Call it from the goroutine that reads the body.
func RestartBodyDeadline(r *http.Request) bool {
	body, ok := r.Context().Value(budgetKey{}).(*budgetBody)
	if !ok {
		return false
	}
	body.budget.moved, body.budget.spent = 0, 0
	return true
}

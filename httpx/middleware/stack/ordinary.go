package stack

import (
	"context"
	"net/http"
	"time"
)

// ordinaryKey marks a request's context as an ordinary request's.
type ordinaryKey struct{}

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

// noEnd stands for "no request deadline" in a body budget when the
// timeout is off: a deadline that far never fires.
const noEnd = 100 * 365 * 24 * time.Hour

// WithBodyDeadline bounds how the body of an ordinary request
// ([IsOrdinary]) may arrive, as a streaming route's MinRate and Idle do
// ([StreamingRoute]): each read waits at most idle for the client's next
// bytes, and all reads together at most idle + read/minRate (minRate in
// bytes per second, 0 leaves only idle). A client that trickles its body
// is cut off: its reads fail with [ErrTransferTooSlow] or a deadline
// error, and the handler answers its error. The deadline is armed only
// while a read waits, so a handler that stops reading before EOF is not
// cut off later. Without it, a body is bounded only by the server's
// ReadTimeout, and a request that holds a resource (an in-flight slot, a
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
	request := noEnd
	if cfg.EnableTimeout && cfg.Timeout > 0 {
		request = cfg.Timeout
	}
	idle, minRate := cfg.BodyIdle, cfg.BodyMinRate
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), ordinaryKey{}, true))
		if idle > 0 && r.Body != nil && r.Body != http.NoBody {
			rc := http.NewResponseController(w)
			r.Body = &budgetBody{ReadCloser: r.Body, budget: &transferBudget{
				idle: idle, minRate: minRate, end: time.Now().Add(request), set: rc.SetReadDeadline, now: time.Now,
			}}
		}
		next.ServeHTTP(w, r)
	})
}

package netutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/bds421/rho-kit/resilience/v2/circuitbreaker"
	"github.com/bds421/rho-kit/resilience/v2/retry"
)

// ErrEgressHostDown is returned, wrapped in url.Error, for a call
// [WithEgressBreaker] did not send because its host failed its last
// calls. It is also [circuitbreaker.ErrCircuitOpen].
var ErrEgressHostDown = fmt.Errorf("netutil: egress host failed its last calls: %w", circuitbreaker.ErrCircuitOpen)

// errHostFailing marks an answer that counts as the host failing.
var errHostFailing = errors.New("netutil: egress host failing")

// The defaults of [EgressBreaker].
const (
	DefaultEgressBreakerThreshold = 5
	DefaultEgressBreakerCooldown  = time.Minute
	DefaultEgressBreakerMaxHosts  = 1024
)

// EgressBreaker configures [WithEgressBreaker]; a zero field takes its
// default.
type EgressBreaker struct {
	// Threshold is the failures in a row that open a host's breaker
	// (default 5).
	Threshold int
	// Cooldown is how long an open breaker refuses calls before one probe
	// call may decide (default one minute).
	Cooldown time.Duration
	// MaxHosts bounds the breakers kept (default 1024), as
	// [circuitbreaker.Keyed] does: closed ones are dropped first.
	MaxHosts int
	// Key names the breaker a request goes through: by default its host
	// and port, lowercased, with the scheme's port when the URL names
	// none. A caller whose many owners share a host (a gateway, a chat
	// service) keys by owner and URL instead, for example from a context
	// value, so one owner's failing endpoint pauses no one else's. An
	// empty key sends the request without a breaker.
	Key func(req *http.Request) string
	// Slow, when set, counts an answer whose headers took longer than
	// Slow as a failure too: a receiver that answers each call only near
	// its caller's timeout holds the caller's workers as one that does
	// not answer. The answer still reaches the caller. Zero counts no
	// answer as slow.
	Slow time.Duration
}

// WithEgressBreaker gives [NewEgressClient] a circuit breaker per host:
// after Threshold failed calls in a row, the host's calls fail at once
// with [ErrEgressHostDown] for Cooldown instead of each waiting out a
// timeout, and a host that comes back is not flooded. A failure is no
// answer (a timeout, a refused connection), an answer 408 or 5xx, and
// with Slow an answer slower than Slow. A 429 asks the caller to wait,
// not that the host is down; it counts as an answer, as do a call the
// egress rules refused and one its caller canceled, which say nothing of
// the host. Each redirect hop goes through its own host's breaker.
// Panics on a negative field. [EgressDialer] ignores it.
func WithEgressBreaker(b EgressBreaker) EgressOption {
	if b.Threshold < 0 || b.Cooldown < 0 || b.MaxHosts < 0 || b.Slow < 0 {
		panic("netutil: WithEgressBreaker requires fields of zero or more")
	}
	if b.Threshold == 0 {
		b.Threshold = DefaultEgressBreakerThreshold
	}
	if b.Cooldown == 0 {
		b.Cooldown = DefaultEgressBreakerCooldown
	}
	if b.MaxHosts == 0 {
		b.MaxHosts = DefaultEgressBreakerMaxHosts
	}
	if b.Key == nil {
		b.Key = egressHostKey
	}
	return func(c *egressConfig) { c.breaker = &b }
}

// egressHostKey is the default breaker key: host:port.
func egressHostKey(req *http.Request) string {
	port := req.URL.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[req.URL.Scheme]
	}
	return net.JoinHostPort(strings.ToLower(req.URL.Hostname()), port)
}

// newEgressBreakers is the breakers of a client; nil without the option.
func (c *egressConfig) newEgressBreakers() *circuitbreaker.Keyed {
	if c.breaker == nil {
		return nil
	}
	return circuitbreaker.NewKeyed(c.breaker.Threshold, c.breaker.Cooldown, c.breaker.MaxHosts,
		circuitbreaker.WithIsExcluded(func(err error) bool {
			return errors.Is(err, context.Canceled) || errors.Is(err, ErrEgressRefused)
		}))
}

// roundTrip sends req through next and, with breakers, through the
// breaker of its key.
func (t egressTransport) roundTrip(next http.RoundTripper, req *http.Request) (*http.Response, error) {
	if t.breakers == nil {
		return next.RoundTrip(req)
	}
	key := t.c.breaker.Key(req)
	if key == "" {
		return next.RoundTrip(req)
	}
	var resp *http.Response
	sent := false
	err := t.breakers.ExecuteCtx(req.Context(), key, func(context.Context) error {
		sent = true
		start := time.Now()
		var err error
		resp, err = next.RoundTrip(req)
		if err == nil && (hostFailing(resp.StatusCode) || t.c.breaker.slow(time.Since(start))) {
			return errHostFailing
		}
		return err
	})
	if !sent && req.Body != nil {
		_ = req.Body.Close() // RoundTrip must close it, also on an error
	}
	switch {
	case errors.Is(err, circuitbreaker.ErrCircuitOpen) && !sent:
		return nil, ErrEgressHostDown
	case errors.Is(err, errHostFailing):
		return resp, nil
	}
	return resp, err
}

// hostFailing is an answer that says the host is not working: 408 and
// 5xx, not 429.
func hostFailing(status int) bool {
	return status != http.StatusTooManyRequests && retry.RetryableStatus(status)
}

// slow reports whether an answer that took took is a failure.
func (b *EgressBreaker) slow(took time.Duration) bool {
	return b.Slow > 0 && took > b.Slow
}

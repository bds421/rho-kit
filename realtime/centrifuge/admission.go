package centrifuge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"

	cfg "github.com/centrifugal/centrifuge"

	"github.com/bds421/rho-kit/data/v2/ratelimit"
	"github.com/bds421/rho-kit/data/v2/ratelimit/tokenbucket"
)

// errConnectLater refuses a connection the node does not admit now. It is
// temporary, so SDKs reconnect after their backoff instead of giving up.
var errConnectLater = cfg.ErrorTooManyRequests

// WithConnectRate admits at most perSecond new connections per second on
// this node, with bursts of up to burst; a connection past that is refused
// with too many requests (111), a temporary error on which SDKs reconnect
// after their backoff. After a deploy or an outage every client comes
// back at once; the rate turns that into a stream the node's connect
// policy (a database read per connection) can take. The check comes
// after the token is verified and before the connect policy: a client
// without a valid token spends no admission and so cannot lock out those
// who have one (bound such attempts where the WebSocket upgrades, by
// address), and a refused connection costs a signature check, never the
// policy's database read. A rate or burst of
// zero or less admits everyone.
func WithConnectRate(perSecond float64, burst int) Option {
	return func(c *config) {
		if perSecond <= 0 || burst < 1 {
			c.admission = nil
			return
		}
		c.admission = &admission{rate: perSecond, burst: float64(burst), tokens: float64(burst)}
	}
}

// WithConnectRatePerUser admits at most perSecond new connections per
// second for one subject (the token's sub claim) on this node, with bursts
// of up to burst, before WithConnectRate's bucket for everyone: one
// account with a valid token, or a token used again and again, cannot
// take the admissions every other client needs after a deploy. A refused
// connection gets the same temporary too many requests (111). The buckets
// live in memory, at most maxConnectSubjects of them: a sweep drops those
// that refilled, and at the cap a full one goes first, else any (whose
// subject then starts again with a full burst). A rate or burst of zero
// or less leaves subjects unlimited.
func WithConnectRatePerUser(perSecond float64, burst int) Option {
	return func(c *config) {
		c.perUser = perUserRate{perSecond: perSecond, burst: burst, subjects: maxConnectSubjects}
	}
}

// maxConnectSubjects bounds the subjects WithConnectRatePerUser tracks.
const maxConnectSubjects = 100_000

// perUserRate is WithConnectRatePerUser's configuration.
type perUserRate struct {
	perSecond float64
	burst     int
	subjects  int
}

// limiter is the subjects' buckets on the clock now; nil when unlimited.
func (p perUserRate) limiter(now func() time.Time) *tokenbucket.Limiter {
	if p.perSecond <= 0 || p.burst < 1 {
		return nil
	}
	return tokenbucket.New(float64(p.burst), p.perSecond, tokenbucket.WithClock(now), tokenbucket.WithMaxKeys(p.subjects))
}

// subjectKey is the subject as a limiter key; one the limiter refuses as a
// key (empty, too long, odd characters) is hashed, so it is limited too.
func subjectKey(subject string) string {
	if ratelimit.ValidateKey(subject) == nil {
		return subject
	}
	sum := sha256.Sum256([]byte(subject))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// admission is a token bucket of new connections.
type admission struct {
	mu     sync.Mutex
	rate   float64 // tokens per second
	burst  float64
	tokens float64
	last   time.Time
}

// admit takes a token at now; false when none is left.
func (a *admission) admit(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.last.IsZero() {
		a.tokens = min(a.burst, a.tokens+now.Sub(a.last).Seconds()*a.rate)
	}
	a.last = now
	if a.tokens < 1 {
		return false
	}
	a.tokens--
	return true
}

// admitted reports whether a new connection of subject may proceed: none
// while the node drains, within subject's share (WithConnectRatePerUser),
// then within the node's (WithConnectRate). A subject past its share
// spends nothing of the node's.
func (n *Node) admitted(ctx context.Context, subject string) bool {
	if n.draining.Load() {
		return false
	}
	if n.perUser != nil {
		// An error (a key the limiter refuses, a caller gone) refuses too.
		if ok, _, err := n.perUser.Allow(ctx, subjectKey(subject)); !ok || err != nil {
			return false
		}
	}
	return n.admission == nil || n.admission.admit(n.now())
}

// drainStep is the shortest wait between two batches of Drain; with more
// connections than steps in the period a batch ends several.
const drainStep = 10 * time.Millisecond

// Drain stops admitting connections, refusing new ones as
// WithConnectRate does, and ends the node's connections spread evenly
// over the period, with the shutdown disconnect (3001) on which SDKs
// reconnect: behind a load balancer they come back to the other replicas
// as a stream rather than all at once, and a client that reaches this
// node again is refused to its backoff. When ctx ends first, it ends the
// rest at once and returns ctx's error. Call it before [Node.Stop], with
// a period within the shutdown's grace; Stop ends whatever connected
// since.
func (n *Node) Drain(ctx context.Context, period time.Duration) error {
	if !n.started.Load() || n.stopped.Load() {
		return nil
	}
	n.draining.Store(true)
	clients := make([]*cfg.Client, 0, n.node.Hub().NumClients())
	for _, c := range n.node.Hub().Connections() {
		clients = append(clients, c)
	}
	end := func(cs []*cfg.Client) {
		for _, c := range cs {
			Connection{client: c}.Disconnect(cfg.DisconnectShutdown)
		}
	}
	steps := max(1, min(len(clients), int(period/drainStep)))
	done := 0
	for step := range steps {
		next := (step + 1) * len(clients) / steps
		end(clients[done:next])
		done = next
		if step == steps-1 {
			break
		}
		if err := n.wait(ctx, period/time.Duration(steps)); err != nil {
			end(clients[done:])
			return err
		}
	}
	return nil
}

// waitContext waits for d or the end of ctx, whichever comes first.
func waitContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

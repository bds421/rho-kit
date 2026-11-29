package ratelimit

import (
	"context"
	"errors"
	"time"

	limiter "github.com/bds421/rho-kit/data/v2/ratelimit"
)

// ErrSharedCount is returned by [KeyedLimiter.AllowN] on a limiter that
// counts in a shared limiter ([WithKeyedShared]): a shared limiter takes
// one request at a time.
var ErrSharedCount = errors.New("ratelimit: AllowN counts only in memory, not in a shared limiter")

// WithShared makes the limiter count every client in shared, a limiter all
// instances of a service share (data/ratelimit/redis), so the limit holds
// for the service and not per instance. While shared fails, each instance
// counts in its own memory ([limiter.Fallback]): an unreachable Redis
// narrows the budget to one instance instead of refusing every request.
// shared should allow the same requests per window as the limiter. Panics
// on nil.
func WithShared(shared limiter.Limiter) LimiterOption {
	if shared == nil {
		panic("middleware/ratelimit: WithShared requires a limiter")
	}
	return func(rl *Limiter) {
		rl.shared = &limiter.Fallback{Primary: shared, Secondary: localClients{rl}}
	}
}

// WithKeyedShared is [WithShared] for a [KeyedLimiter]. Panics on nil.
func WithKeyedShared(shared limiter.Limiter) KeyedOption {
	if shared == nil {
		panic("middleware/ratelimit: WithKeyedShared requires a limiter")
	}
	return func(rl *KeyedLimiter) {
		rl.shared = &limiter.Fallback{Primary: shared, Secondary: localKeys{rl}}
	}
}

// localClients and localKeys count in the limiter's own memory, the
// fallback of a shared limiter; the limiter observes the decision.
type (
	localClients struct{ rl *Limiter }
	localKeys    struct{ rl *KeyedLimiter }
)

func (l localClients) Allow(_ context.Context, ip string) (bool, time.Duration, error) {
	allowed, retryAfter := l.rl.count(ip)
	return allowed, retryAfter, nil
}

func (l localKeys) Allow(_ context.Context, key string) (bool, time.Duration, error) {
	allowed, retryAfter := l.rl.count(key, 1, true)
	return allowed, retryAfter, nil
}

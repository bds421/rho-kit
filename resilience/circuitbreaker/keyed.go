package circuitbreaker

import (
	"context"
	"sync"
	"time"
)

// Keyed holds a circuit breaker per key, such as each host an egress
// client calls, so one failing dependency pauses only its own calls. A
// key's breaker is made on its first use with the threshold, cooldown and
// options of [NewKeyed]. At most maxKeys are kept: a new key past the
// bound first drops the closed breakers (forgetting fewer than threshold
// failures each), and when every one is open or half-open, one of them,
// whose key may then be called again before its cooldown. Safe for
// concurrent use.
//
// The options are shared by every key's breaker: [WithName] and
// [WithMetrics] label all of them alike, so a key never becomes a label.
// A [WithOnStateChange] callback must not call the Keyed.
type Keyed struct {
	threshold int
	cooldown  time.Duration
	opts      []Option
	maxKeys   int

	mu    sync.Mutex
	byKey map[string]*CircuitBreaker
}

// NewKeyed returns a Keyed whose breakers open after threshold
// consecutive failures for cooldown, at most maxKeys of them. Panics on
// threshold or maxKeys below 1 and on a nil option.
func NewKeyed(threshold int, cooldown time.Duration, maxKeys int, opts ...Option) *Keyed {
	if threshold < 1 {
		panic("circuitbreaker: NewKeyed requires threshold >= 1")
	}
	if maxKeys < 1 {
		panic("circuitbreaker: NewKeyed requires maxKeys >= 1")
	}
	for _, opt := range opts {
		if opt == nil {
			panic("circuitbreaker: NewKeyed option must not be nil")
		}
	}
	return &Keyed{
		threshold: threshold, cooldown: cooldown, opts: append([]Option(nil), opts...), maxKeys: maxKeys,
		byKey: map[string]*CircuitBreaker{},
	}
}

// Breaker returns the breaker of key, made on its first use.
func (k *Keyed) Breaker(key string) *CircuitBreaker {
	k.mu.Lock()
	defer k.mu.Unlock()
	if b, ok := k.byKey[key]; ok {
		return b
	}
	if len(k.byKey) >= k.maxKeys {
		k.evict()
	}
	b := NewCircuitBreaker(k.threshold, k.cooldown, k.opts...)
	k.byKey[key] = b
	return b
}

// evict makes room for one key: the closed breakers go, and when none is
// closed, one other.
func (k *Keyed) evict() {
	for key, b := range k.byKey {
		if b.StateValue() == StateClosed {
			delete(k.byKey, key)
		}
	}
	for key := range k.byKey {
		if len(k.byKey) < k.maxKeys {
			return
		}
		delete(k.byKey, key)
	}
}

// ExecuteCtx runs fn through the breaker of key, as
// [CircuitBreaker.ExecuteCtx]: [ErrCircuitOpen] without calling fn while
// that breaker is open.
func (k *Keyed) ExecuteCtx(ctx context.Context, key string, fn func(ctx context.Context) error) error {
	return k.Breaker(key).ExecuteCtx(ctx, fn)
}

// Len is the number of breakers kept.
func (k *Keyed) Len() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.byKey)
}

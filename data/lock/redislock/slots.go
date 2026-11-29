package redislock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	goredislib "github.com/redis/go-redis/v9"

	"github.com/bds421/rho-kit/core/v2/redact"
)

// Slots bound how many holders of a key run at once across every instance
// that shares one Redis: the counterpart of runtime/concurrency's
// KeyedSlots for a service with several replicas. Each holder is a member
// of the key's sorted set, scored with the end of its lease; a held slot
// renews its lease until it is released, and a holder that died leaves
// once its lease ends. Times come from Redis, so the instances' clocks do
// not matter. Safe for concurrent use.
//
// A holder whose renewal failed for longer than the lease (Redis down)
// may lose its slot to another while it still works: the bound can be
// exceeded briefly then, as with every lease.
type Slots struct {
	client goredislib.UniversalClient
	perKey int
	lease  time.Duration
	prefix string
	logger *slog.Logger
}

// SlotsOption configures [Slots].
type SlotsOption func(*Slots)

// WithSlotsLease sets how long a holder's slot outlives its last renewal
// (default 30s); a held slot renews every third of it. At least a second.
func WithSlotsLease(d time.Duration) SlotsOption {
	if d < time.Second {
		panic("redislock: WithSlotsLease requires at least a second")
	}
	return func(s *Slots) { s.lease = d }
}

// WithSlotsPrefix sets the prefix of every key's sorted set (default
// "slots:"); a ':' is added when it has none.
func WithSlotsPrefix(p string) SlotsOption {
	if p == "" || validateLockKey(p) != nil {
		panic("redislock: WithSlotsPrefix requires a valid, non-empty prefix")
	}
	if !strings.HasSuffix(p, ":") {
		p += ":"
	}
	return func(s *Slots) { s.prefix = p }
}

// WithSlotsLogger sets where failed renewals and releases are logged
// (default slog.Default).
func WithSlotsLogger(l *slog.Logger) SlotsOption {
	if l == nil {
		panic("redislock: WithSlotsLogger requires a logger")
	}
	return func(s *Slots) { s.logger = l }
}

// NewSlots allows perKey holders of each key at once. Panics on a nil
// client or a bound below one.
func NewSlots(client goredislib.UniversalClient, perKey int, opts ...SlotsOption) *Slots {
	if client == nil {
		panic("redislock: NewSlots requires a non-nil Redis client")
	}
	if perKey < 1 {
		panic("redislock: NewSlots requires a positive bound")
	}
	s := &Slots{client: client, perKey: perKey, lease: 30 * time.Second, prefix: "slots:", logger: slog.Default()}
	for _, opt := range opts {
		if opt == nil {
			panic("redislock: NewSlots option must not be nil")
		}
		opt(s)
	}
	return s
}

// redisNow is Redis's clock in milliseconds, for the scripts.
const redisNow = `local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
`

// acquireScript drops ended leases and adds the holder while the key has
// fewer than the bound. KEYS[1] the set; ARGV bound, lease ms, holder.
var acquireScript = goredislib.NewScript(redisNow + `
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
if redis.call('ZCARD', KEYS[1]) >= tonumber(ARGV[1]) then
  return 0
end
redis.call('ZADD', KEYS[1], now + tonumber(ARGV[2]), ARGV[3])
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return 1
`)

// renewScript extends the holder's lease while it still holds the slot.
// KEYS[1] the set; ARGV lease ms, holder.
var renewScript = goredislib.NewScript(redisNow + `
if not redis.call('ZSCORE', KEYS[1], ARGV[2]) then
  return 0
end
redis.call('ZADD', KEYS[1], 'XX', now + tonumber(ARGV[1]), ARGV[2])
redis.call('PEXPIRE', KEYS[1], ARGV[1])
return 1
`)

// TryAcquire takes one of key's slots without waiting: ok is false, and
// nothing is held, when all of them are taken. err is Redis's failure or
// an invalid key; nothing is held then either. release gives the slot back
// and stops its renewal; calling it again does nothing.
func (s *Slots) TryAcquire(ctx context.Context, key string) (release func(), ok bool, err error) {
	if err := validateLockKey(key); err != nil {
		return nil, false, err
	}
	holder, err := newHolder()
	if err != nil {
		return nil, false, err
	}
	set := s.prefix + key
	taken, err := acquireScript.Run(ctx, s.client, []string{set}, s.perKey, s.lease.Milliseconds(), holder).Int()
	if err != nil {
		return nil, false, redact.WrapError("redislock: acquire a slot", err)
	}
	if taken == 0 {
		return nil, false, nil
	}
	return s.hold(set, holder), true, nil
}

// hold renews the holder's lease every third of it until release.
func (s *Slots) hold(set, holder string) func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(s.lease / 3)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				s.renew(set, holder)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
			<-stopped
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := s.client.ZRem(ctx, set, holder).Err(); err != nil {
				// The lease ends on its own.
				s.logger.WarnContext(ctx, "redislock: release a slot", redact.Error(err))
			}
		})
	}
}

func (s *Slots) renew(set, holder string) {
	ctx, cancel := context.WithTimeout(context.Background(), s.lease/3)
	defer cancel()
	held, err := renewScript.Run(ctx, s.client, []string{set}, s.lease.Milliseconds(), holder).Int()
	switch {
	case err != nil:
		s.logger.WarnContext(ctx, "redislock: renew a slot", redact.Error(err))
	case held == 0:
		s.logger.WarnContext(ctx, "redislock: a slot's lease ended while it was held")
	}
}

func newHolder() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("redislock: holder id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

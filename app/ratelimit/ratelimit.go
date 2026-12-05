// Package ratelimit is the lazy app-module wrapper for the kit's
// rate-limiter middleware ([github.com/bds421/rho-kit/httpx/v2/middleware/ratelimit]).
//
// Two flavours:
//   - [IP] caps requests per remote-IP. The middleware is
//     auto-applied to the public mux at [app.PhaseRateLimit] so
//     hostile clients are cheap-rejected before any deeper
//     middleware (signed-request crypto, auth, tenant budget)
//     runs.
//   - [Keyed] caps requests per arbitrary key (api key, user
//     ID, tenant ID). No middleware is auto-installed; consumers
//     reach for it via [KeyedLimiter] inside their RouterFunc and
//     wrap routes individually.
//
// Only [IP] satisfies the [app.RateLimitDeclarer] capability: it
// auto-installs mux-wide middleware. [Keyed] publishes a limiter for
// per-route use but does NOT count as a rate-limit declaration —
// Keyed-only services must also register [IP] or call
// [app.Builder.WithoutRateLimit] so the un-throttled public mux is an
// affirmative choice.
//
// The kit insists on an explicit choice: register [IP], or call
// [app.Builder.WithoutRateLimit] to acknowledge the un-throttled
// posture. Builder.Validate rejects any third option.
//
// Both count in memory per instance; [WithRedis] makes them count in the
// Redis of app/redis, so a limit holds for every replica of the service.
package ratelimit

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	appredis "github.com/bds421/rho-kit/app/redis/v2"
	"github.com/bds421/rho-kit/app/v2"
	redisrl "github.com/bds421/rho-kit/data/ratelimit/redis/v2"
	limiter "github.com/bds421/rho-kit/data/v2/ratelimit"
	mwrl "github.com/bds421/rho-kit/httpx/v2/middleware/ratelimit"
	"github.com/bds421/rho-kit/observability/v2/health"
	"github.com/bds421/rho-kit/observability/v2/promutil"
)

// Resource keys.
const (
	// ResourceIPKey is the [app.Infrastructure.Resource] key under
	// which [IP] publishes its *mwrl.Limiter for per-
	// route overrides (tightening /admin while the auto-applied
	// limiter handles the public mux baseline).
	ResourceIPKey = "github.com/bds421/rho-kit/app/ratelimit.ip"
	// ResourceKeyedMapKey is the [app.Infrastructure.Resource] key
	// under which every [Keyed] cooperatively registers its
	// limiter. The value is a *keyedLimiterRegistry (immutable
	// published pointer; mutations go through the registry mutex).
	ResourceKeyedMapKey = "github.com/bds421/rho-kit/app/ratelimit.keyed"

	// ModuleNameIP is the registered Name() for [IP].
	ModuleNameIP = "ratelimit-ip"
	// ModuleNameKeyedPrefix is the Name() prefix for [Keyed] modules
	// (full name is ModuleNameKeyedPrefix + name).
	ModuleNameKeyedPrefix = "ratelimit-keyed-"
)

// Option configures an [IP] or [Keyed] module before Builder.Run executes it.
type Option func(*settings)

// settings are what the options set, for either kind of module.
type settings struct {
	trustedProxies []string
	v6Bits         int
	redis          bool
	exempt         func(*http.Request) bool
	writeError     func(http.ResponseWriter, *http.Request, int, string)
}

// WithTrustedProxies forwards CIDRs to the underlying IP limiter so
// X-Forwarded-For / X-Real-IP from those proxies are used for bucketing.
// Without this option the limiter trusts no proxy — behind a load
// balancer every client collapses into one bucket.
//
// Panics if any CIDR is invalid (same contract as
// [mwrl.WithTrustedProxies]).
func WithTrustedProxies(cidrs []string) Option {
	// Validate eagerly so misconfiguration panics at Module construction
	// rather than deep inside Init.
	_ = mwrl.WithTrustedProxies(cidrs)
	cloned := append([]string(nil), cidrs...)
	return func(s *settings) {
		s.trustedProxies = cloned
	}
}

// WithIPv6Prefix counts an IPv6 client of [IP] by the prefix of bits
// ([mwrl.WithIPv6Prefix]; default /64). [Keyed] takes none: its keys are
// the caller's, which keys an address by clientip.Key. Panics if bits is
// not 1 to 128.
func WithIPv6Prefix(bits int) Option {
	_ = mwrl.WithIPv6Prefix(bits)
	return func(s *settings) { s.v6Bits = bits }
}

// WithExempt passes the requests exempt names through [IP]'s middleware
// uncounted ([mwrl.WithExempt]): a route limited after authentication
// instead, through the limiter [IP] publishes under [ResourceIPKey].
// [Keyed] takes none: it installs no middleware. Panics if exempt is nil.
func WithExempt(exempt func(*http.Request) bool) Option {
	_ = mwrl.WithExempt(exempt)
	return func(s *settings) { s.exempt = exempt }
}

// WithErrorWriter writes the answers of [IP]'s middleware (400, 429,
// 503) in the service's own error format ([mwrl.WithErrorWriter]).
// [Keyed] takes none: it installs no middleware. Panics if write is nil.
func WithErrorWriter(write func(w http.ResponseWriter, r *http.Request, status int, message string)) Option {
	_ = mwrl.WithErrorWriter(write)
	return func(s *settings) { s.writeError = write }
}

// IP returns an [app.Module] that registers a per-IP rate
// limiter, attaches its sweeper to the lifecycle runner, and
// contributes [mwrl.Middleware] at [app.PhaseRateLimit] so the
// public mux is auto-protected.
//
// Pass [WithTrustedProxies] when the service sits behind a non-loopback
// ingress so per-client XFF attribution works.
//
// Panics if requests <= 0 or window <= 0, or if an option is nil /
// invalid.
func IP(requests int, window time.Duration, opts ...Option) app.Module {
	if requests <= 0 {
		panic("app/ratelimit: IP requires a positive request limit")
	}
	if window <= 0 {
		panic("app/ratelimit: IP requires a positive window")
	}
	m := &ipModule{requests: requests, window: window}
	for _, opt := range opts {
		if opt == nil {
			panic("app/ratelimit: IP option must not be nil")
		}
		opt(&m.settings)
	}
	return m
}

type ipModule struct {
	requests int
	window   time.Duration
	settings

	limiter *mwrl.Limiter
	// Cached so PublicMiddleware returns a stable function value across
	// repeated reads (matches budget/tenant/signedrequest bridges).
	publicMW func(http.Handler) http.Handler
}

func (m *ipModule) Name() string                           { return ModuleNameIP }
func (m *ipModule) DeclaresRateLimit()                     {}
func (m *ipModule) HealthChecks() []health.DependencyCheck { return nil }
func (m *ipModule) Stop(_ context.Context) error           { return nil }

func (m *ipModule) Init(_ context.Context, mc app.ModuleContext) error {
	metrics := mwrl.NewMetrics()
	opts := []mwrl.LimiterOption{
		mwrl.WithMetrics(metrics),
		mwrl.WithLimiterName("ip"),
	}
	if len(m.trustedProxies) > 0 {
		opts = append(opts, mwrl.WithTrustedProxies(m.trustedProxies))
	}
	if m.exempt != nil {
		opts = append(opts, mwrl.WithExempt(m.exempt))
	}
	if m.v6Bits != 0 {
		opts = append(opts, mwrl.WithIPv6Prefix(m.v6Bits))
	}
	if m.writeError != nil {
		opts = append(opts, mwrl.WithErrorWriter(m.writeError))
	}
	if m.redis {
		shared, err := sharedLimiter(mc, "ip", m.requests, m.window)
		if err != nil {
			return err
		}
		opts = append(opts, mwrl.WithShared(shared))
	}
	m.limiter = mwrl.NewLimiter(m.requests, m.window, opts...)
	m.publicMW = mwrl.Middleware(m.limiter)
	mc.Runner.Add("rate-limiter-cleanup", m.limiter)
	return nil
}

func (m *ipModule) Populate(infra *app.Infrastructure) {
	if m.limiter != nil {
		infra.SetResource(ResourceIPKey, m.limiter)
	}
}

func (m *ipModule) PublicMiddleware() []app.PhasedMiddleware {
	if m.limiter == nil || m.publicMW == nil {
		return nil
	}
	return []app.PhasedMiddleware{{
		Phase: app.PhaseRateLimit,
		Func:  m.publicMW,
	}}
}

// Keyed returns an [app.Module] that registers a keyed rate
// limiter under name and exposes it via [KeyedLimiter]. Unlike
// [IP] no middleware is auto-installed — the keyed limiter
// is for explicit per-route use (e.g., rejecting bursty API keys
// before the request body is read).
//
// Keyed alone does NOT satisfy Builder.Validate's rate-limit
// declaration: register [IP] for mux-wide protection, or call
// [app.Builder.WithoutRateLimit] to acknowledge the un-throttled mux.
//
// Multiple [Keyed] modules with distinct names are supported; the
// underlying resource map indexes them by name. Duplicate names
// panic at registration.
//
// Panics if name is empty or non-metric-safe, or requests <= 0
// or window <= 0.
func Keyed(name string, requests int, window time.Duration, opts ...Option) app.Module {
	if name == "" {
		panic("app/ratelimit: Keyed requires a non-empty name")
	}
	if err := promutil.ValidateStaticLabelValue("keyed rate limiter name", name); err != nil {
		panic("app/ratelimit: Keyed requires a metric-safe static name")
	}
	if requests <= 0 {
		panic("app/ratelimit: Keyed requires a positive request limit")
	}
	if window <= 0 {
		panic("app/ratelimit: Keyed requires a positive window")
	}
	m := &keyedModule{name: name, requests: requests, window: window}
	for _, opt := range opts {
		if opt == nil {
			panic("app/ratelimit: Keyed option must not be nil")
		}
		opt(&m.settings)
	}
	if len(m.trustedProxies) > 0 {
		panic("app/ratelimit: Keyed takes no trusted proxies; its caller picks the key")
	}
	if m.exempt != nil {
		panic("app/ratelimit: Keyed takes no exemption; it installs no middleware")
	}
	if m.v6Bits != 0 {
		panic("app/ratelimit: Keyed takes no IPv6 prefix; its keys are the caller's")
	}
	if m.writeError != nil {
		panic("app/ratelimit: Keyed takes no error writer; it installs no middleware")
	}
	return m
}

type keyedModule struct {
	name     string
	requests int
	window   time.Duration
	settings

	limiter *mwrl.KeyedLimiter
}

func (m *keyedModule) Name() string { return ModuleNameKeyedPrefix + m.name }

// Keyed deliberately does NOT implement DeclaresRateLimit: it installs
// no mux-wide middleware. Pair with [IP] or [app.Builder.WithoutRateLimit].
func (m *keyedModule) HealthChecks() []health.DependencyCheck { return nil }
func (m *keyedModule) Stop(_ context.Context) error           { return nil }

func (m *keyedModule) Init(_ context.Context, mc app.ModuleContext) error {
	metrics := mwrl.NewMetrics()
	opts := []mwrl.KeyedOption{mwrl.WithKeyedMetrics(metrics), mwrl.WithKeyedLimiterName(m.name)}
	if m.redis {
		shared, err := sharedLimiter(mc, "keyed:"+m.name, m.requests, m.window)
		if err != nil {
			return err
		}
		opts = append(opts, mwrl.WithKeyedShared(shared))
	}
	m.limiter = mwrl.NewKeyedLimiter(m.requests, m.window, opts...)
	mc.Runner.Add("keyed-limiter-"+m.name, m.limiter)
	return nil
}

// keyedLimiterRegistry is the published resource under
// [ResourceKeyedMapKey]. The registry pointer is set once; limiters
// are added through synchronized methods so Populate never mutates
// a published map in place.
type keyedLimiterRegistry struct {
	mu       sync.RWMutex
	limiters map[string]*mwrl.KeyedLimiter
}

func (r *keyedLimiterRegistry) set(name string, lim *mwrl.KeyedLimiter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.limiters == nil {
		r.limiters = make(map[string]*mwrl.KeyedLimiter)
	}
	r.limiters[name] = lim
}

func (r *keyedLimiterRegistry) get(name string) *mwrl.KeyedLimiter {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.limiters == nil {
		return nil
	}
	return r.limiters[name]
}

func (m *keyedModule) Populate(infra *app.Infrastructure) {
	if m.limiter == nil {
		return
	}
	// Publish a locked registry once, then add limiters through it.
	// This keeps SetResource's exclusive-key contract (no double
	// register, no in-place mutation of a published map).
	var reg *keyedLimiterRegistry
	if existing, ok := infra.Resource(ResourceKeyedMapKey); ok {
		reg, _ = existing.(*keyedLimiterRegistry)
	}
	if reg == nil {
		reg = &keyedLimiterRegistry{}
		infra.SetResource(ResourceKeyedMapKey, reg)
	}
	reg.set(m.name, m.limiter)
}

// IPLimiter returns the per-IP rate limiter published by
// [IP], or nil if [IP] was not registered.
func IPLimiter(infra app.Infrastructure) *mwrl.Limiter {
	v, ok := infra.Resource(ResourceIPKey)
	if !ok {
		return nil
	}
	l, _ := v.(*mwrl.Limiter)
	return l
}

// KeyedLimiter returns the keyed rate limiter registered under
// name via [Keyed], or nil if no module registered that name.
func KeyedLimiter(infra app.Infrastructure, name string) *mwrl.KeyedLimiter {
	v, ok := infra.Resource(ResourceKeyedMapKey)
	if !ok {
		return nil
	}
	reg, _ := v.(*keyedLimiterRegistry)
	if reg == nil {
		return nil
	}
	return reg.get(name)
}

// WithRedis makes the limiter count in the Redis of the app/redis module,
// which every instance of the service shares, so the limit holds for the
// service and not per instance (data/ratelimit/redis, GCRA). While Redis
// fails each instance counts in its own memory. Register the app/redis
// module before the limiter; Init fails otherwise. Each limiter keeps its
// own keys (ratelimit:ip: and ratelimit:keyed:<name>:).
func WithRedis() Option {
	return func(s *settings) { s.redis = true }
}

// sharedLimiter is the Redis limiter of the limiter named name.
func sharedLimiter(mc app.ModuleContext, name string, requests int, window time.Duration) (limiter.Limiter, error) {
	p, _ := mc.LookupModule(appredis.ModuleName).(appredis.ConnectionProvider)
	if p == nil || p.Connection() == nil {
		return nil, errors.New("app/ratelimit: WithRedis requires the redis module registered before the limiter")
	}
	return redisrl.New(p.Connection().Client(), window, requests, redisrl.WithKeyPrefix("ratelimit:"+name)), nil
}

// Package http is the lazy app-module wrapper for the kit's
// public + internal HTTP server configuration. Services pass
// [http.Module] to [app.Builder.With] to configure TLS, server
// options, the inbound middleware stack, the internal-ops port,
// and custom readiness wiring.
//
// Services that don't register this module run with the kit's
// default HTTP posture: TLS required, default stack on, internal
// ops port loopback-only, no server options, no custom readiness.
// Override any of these by passing options:
//
//	app.New(name, ver, cfg).
//	    With(http.Module(
//	        http.WithoutTLS(),                          // dev only
//	        http.WithOptionalClientCertificates(),      // gateway-fronted
//	        http.WithReloadingTLS(),                    // hot-rotate certs
//	        http.WithTLSReloadOnSignal(syscall.SIGHUP), // pair with WithReloadingTLS
//	        http.WithServerOption(myOpt),
//	        http.WithStackOptions(stackOpt1, stackOpt2),
//	        http.WithStackOptions(stack.WithStreamingRoutes(route)), // uploads, downloads
//	        http.WithInFlightLimit(slots),              // shed load past capacity
//	        http.WithoutDefaultStack(),
//	        http.WithInternalNonLoopback(),             // bind /metrics publicly
//	        http.WithCustomReadiness(myHandler),
//	        http.WithListener(publicListener),          // Unix socket / inherited
//	        http.WithInternalListener(opsListener),
//	        http.WithDrainTimeout(30*time.Second),      // long uploads
//	    )).
//	    Router(routerFn).
//	    Run()
//
// asvs: V9.1.1, V14.1.1, V14.4.1
package http

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/bds421/rho-kit/app/v2"
	kithttpx "github.com/bds421/rho-kit/httpx/v2"
	"github.com/bds421/rho-kit/httpx/v2/middleware/inflight"
	"github.com/bds421/rho-kit/httpx/v2/middleware/stack"
	"github.com/bds421/rho-kit/observability/v2/health"
	"github.com/bds421/rho-kit/resilience/v2/bulkhead"
	"github.com/bds421/rho-kit/security/v2/netutil"
)

// ModuleName is the registered Module.Name() value.
const ModuleName = "http"

// Option configures [Module].
type Option func(*config)

type config struct {
	allowPlaintext           bool
	optionalClientCerts      bool
	allowInternalNonLoopback bool

	reloadingTLSActive bool
	reloadingTLSOpts   []netutil.FilesCertificateSourceOption
	tlsReloadSignals   []os.Signal

	disableDefaultStack bool
	stackOpts           []stack.Option
	serverOpts          []kithttpx.ServerOption

	customReadiness http.Handler

	publicListener   net.Listener
	internalListener net.Listener
	internalTLS      *tls.Config

	drainTimeout time.Duration

	inFlight []inFlightLimit
}

// inFlightLimit is one [WithInFlightLimit]: its bulkhead and middleware.
type inFlightLimit struct {
	slots      *bulkhead.Bulkhead
	middleware func(http.Handler) http.Handler
}

// WithoutTLS acknowledges that the public HTTP server will run
// without TLS. Without this opt-in, the Builder rejects services
// whose TLS configuration is absent — partial TLS configurations
// silently degrade to plaintext and the always-on validator stops
// the boot.
//
// Use only for services fronted by an external TLS terminator
// (sidecar proxy, ingress) where TLS is enforced by infrastructure
// outside the service binary.
//
// Mirrors [redis.WithoutTLS] and [amqp.WithoutTLS] — the same
// concept on a different transport.
func WithoutTLS() Option {
	return func(c *config) { c.allowPlaintext = true }
}

// WithOptionalClientCertificates opts the public TLS server out of
// required-and-verify client auth. The default is
// [tls.RequireAndVerifyClientCert] (FR-014 [HIGH]); call this
// option to relax to [tls.VerifyClientCertIfGiven] when an
// upstream gateway / mesh handles client-cert verification.
//
// This relaxation is the only path off the kit's "TLS env enables
// global mTLS" default, deliberate and documented.
func WithOptionalClientCertificates() Option {
	return func(c *config) { c.optionalClientCerts = true }
}

// WithInternalNonLoopback acknowledges that the internal ops
// port (which serves /metrics, /healthz, /ready without
// authentication) will bind to a non-loopback interface.
//
// FR-010 [HIGH]: without this opt-in, the validator refuses any
// internal listener that resolves outside loopback so /metrics
// cannot be exposed on the network by accident.
//
// The internal listener uses [WithInternalTLS] when given, otherwise the
// kit server TLS when configured. Without either the internal ops surface is
// plaintext — operators who need non-loopback metrics must either
// configure kit TLS or enforce network-layer encryption (mesh/mTLS
// sidecar, private network ACLs).
func WithInternalNonLoopback() Option {
	return func(c *config) { c.allowInternalNonLoopback = true }
}

// WithReloadingTLS enables hot rotation of the TLS material configured
// in [BaseConfig.TLS]. The server and the kit's default HTTP client
// read certificate, key and CA from one reloading source on every
// handshake, so cert rotation no longer requires a restart. Pass
// [netutil.WithReloadInterval] to re-read the files periodically.
//
// Pair with [WithTLSReloadOnSignal] to also reload on a signal (the
// poller and signal handler trip the same Reload() entry point so
// concurrent triggers are safe).
func WithReloadingTLS(opts ...netutil.FilesCertificateSourceOption) Option {
	cloned := append([]netutil.FilesCertificateSourceOption(nil), opts...)
	return func(c *config) {
		c.reloadingTLSActive = true
		c.reloadingTLSOpts = cloned
	}
}

// WithTLSReloadOnSignal installs a signal handler that calls
// FilesCertificateSource.Reload when any of signals is received.
// Use alongside [WithReloadingTLS]; calling without [WithReloadingTLS]
// causes [Builder.Validate] to reject the configuration (there is
// nothing to reload without a reloading source).
//
// Panics if signals is empty or contains nil.
func WithTLSReloadOnSignal(signals ...os.Signal) Option {
	if len(signals) == 0 {
		panic("app/http: WithTLSReloadOnSignal requires at least one signal")
	}
	for _, s := range signals {
		if s == nil {
			panic("app/http: WithTLSReloadOnSignal signal must not be nil")
		}
	}
	cloned := append([]os.Signal(nil), signals...)
	return func(c *config) { c.tlsReloadSignals = cloned }
}

// WithoutDefaultStack opts the public mux out of the kit's
// default middleware stack (correlation ID, recover, security
// headers, request logger, timeout, …). Services that compose
// their own stack should call this so the kit doesn't double-wrap.
func WithoutDefaultStack() Option {
	return func(c *config) { c.disableDefaultStack = true }
}

// WithStackOptions appends options forwarded to [stack.Default] when
// the default stack is enabled. No-op when [WithoutDefaultStack]
// is also set.
//
// Panics if any option is nil.
func WithStackOptions(opts ...stack.Option) Option {
	for _, opt := range opts {
		if opt == nil {
			panic("app/http: WithStackOptions option must not be nil")
		}
	}
	cloned := append([]stack.Option(nil), opts...)
	return func(c *config) { c.stackOpts = append(c.stackOpts, cloned...) }
}

// WithServerOption appends a [kithttpx.ServerOption] to the public
// HTTP server. Useful for overriding read / write / idle timeouts,
// disabling HTTP/2, etc. The kit's hardened defaults are applied
// AFTER caller options so security-critical settings cannot be
// silently relaxed.
//
// Panics if opt is nil.
func WithServerOption(opt kithttpx.ServerOption) Option {
	if opt == nil {
		panic("app/http: WithServerOption requires a non-nil option")
	}
	return func(c *config) { c.serverOpts = append(c.serverOpts, opt) }
}

// WithCustomReadiness overrides the auto-generated readiness handler.
// The default builds a JSON readiness response from every module's
// HealthChecks() output. Use this when the service needs per-
// component health introspection (e.g., per-observer scan state).
//
// Panics if h is nil.
func WithCustomReadiness(h http.Handler) Option {
	if h == nil {
		panic("app/http: WithCustomReadiness requires a non-nil handler")
	}
	return func(c *config) { c.customReadiness = h }
}

// WithListener serves the public HTTP server on l instead of binding
// [app.BaseConfig.Server]: a Unix socket, or a socket the parent process
// handed over (socket activation). The server port then needs no value.
// TLS and the stack apply as on a bound address; who may connect at all is
// decided by whoever made l (for a Unix socket, its file permissions).
//
// Panics if l is nil.
func WithListener(l net.Listener) Option {
	if l == nil {
		panic("app/http: WithListener requires a non-nil listener")
	}
	return func(c *config) { c.publicListener = l }
}

// WithInternalListener serves the internal ops server (/health, /ready,
// /metrics) on l instead of binding [app.BaseConfig.Internal]. The
// internal port then needs no value and the loopback check does not apply:
// a listener the service was given is reachable only as its maker allows.
//
// Panics if l is nil.
func WithInternalListener(l net.Listener) Option {
	if l == nil {
		panic("app/http: WithInternalListener requires a non-nil listener")
	}
	return func(c *config) { c.internalListener = l }
}

// WithInternalTLS serves the internal ops server (/health, /ready, /metrics)
// with cfg instead of the kit server TLS, so it can require a client of its
// own, such as a monitor's certificate, rather than the public API's. With
// [WithInternalNonLoopback] it lets /metrics leave loopback only over TLS.
// cfg covers /health and /ready too: when it requires client certificates,
// every probe of the internal port (a container healthcheck, a readiness
// check on 127.0.0.1) needs one as well.
//
// Panics if cfg is nil.
func WithInternalTLS(cfg *tls.Config) Option {
	if cfg == nil {
		panic("app/http: WithInternalTLS requires a non-nil *tls.Config")
	}
	return func(c *config) { c.internalTLS = cfg }
}

// WithDrainTimeout gives the public server d to finish its requests on
// shutdown, in place of its share of the runner's stop timeout (at most
// five seconds). Use it when a request may take longer than that, such as
// a large upload; the container's stop timeout must then cover d.
//
// Panics if d is not positive.
func WithDrainTimeout(d time.Duration) Option {
	if d <= 0 {
		panic("app/http: WithDrainTimeout requires a positive duration")
	}
	return func(c *config) { c.drainTimeout = d }
}

// WithInFlightLimit bounds how many ordinary requests
// ([stack.IsOrdinary]) run at once with [inflight.Middleware] on slots,
// at [app.PhaseInFlight]: after the rate limit, so a client over its
// limit is refused before it waits, and after the middleware read the
// whole body ([inflight.WithMaxBody], [inflight.WithBodyBudget]), so a
// client that sends its body slowly holds no slot and a request never
// reads its body while it holds one. [stack.WithBodyDeadline] bounds how
// slowly a body may come. An anonymous request's body is read before
// authentication refuses it; the rate limit in front bounds how many, and
// [inflight.WithBodyBudgetPerAddress] how much one address holds.
// WebSocket upgrades, static reads and streaming routes take no slot;
// exempt other long requests with [inflight.WithExempt], or give them a
// limit of their own with a second WithInFlightLimit whose requests the
// first exempts. Size slots to what the server and its database serve at
// once; [bulkhead.WithMetrics] exports the requests in flight and the
// ones refused. The bulkhead's wait must be shorter than the stack's
// timeout, which would otherwise answer first and hide the refusal (the
// time the body took counts against it too); the default stack must be
// on, which marks the ordinary requests; and a body deadline with a
// minimum rate must be set: the Builder panics otherwise. Panics as
// [inflight.Middleware] does.
func WithInFlightLimit(slots *bulkhead.Bulkhead, opts ...inflight.Option) Option {
	all := append([]inflight.Option{inflight.WithExempt(notOrdinary)}, opts...)
	limit := inFlightLimit{slots: slots, middleware: inflight.Middleware(slots, all...)}
	return func(c *config) { c.inFlight = append(c.inFlight, limit) }
}

func notOrdinary(r *http.Request) bool { return !stack.IsOrdinary(r) }

// Module returns an [app.Module] carrying the HTTP server
// configuration. The Builder reads the configuration via the
// [app.HTTPConfigProvider] capability and applies it to the
// public + internal HTTP servers it constructs.
//
// Pass nothing for kit defaults (TLS required, default stack on,
// internal ops loopback-only).
func Module(opts ...Option) app.Module {
	cfg := config{}
	for _, opt := range opts {
		if opt == nil {
			panic("app/http: Module option must not be nil")
		}
		opt(&cfg)
	}
	return &httpModule{cfg: cfg}
}

type httpModule struct {
	cfg config
}

func (m *httpModule) Name() string                                      { return ModuleName }
func (m *httpModule) Init(_ context.Context, _ app.ModuleContext) error { return nil }
func (m *httpModule) Populate(_ *app.Infrastructure)                    {}
func (m *httpModule) Stop(_ context.Context) error                      { return nil }
func (m *httpModule) HealthChecks() []health.DependencyCheck            { return nil }

// HTTPConfigProvider implementation — the Builder reads the
// resolved configuration through these methods.
func (m *httpModule) AllowPlaintext() bool           { return m.cfg.allowPlaintext }
func (m *httpModule) OptionalClientCerts() bool      { return m.cfg.optionalClientCerts }
func (m *httpModule) AllowInternalNonLoopback() bool { return m.cfg.allowInternalNonLoopback }
func (m *httpModule) ReloadingTLSOptions() ([]netutil.FilesCertificateSourceOption, bool) {
	if !m.cfg.reloadingTLSActive {
		return nil, false
	}
	return m.cfg.reloadingTLSOpts, true
}
func (m *httpModule) TLSReloadSignals() []os.Signal { return m.cfg.tlsReloadSignals }
func (m *httpModule) DisableDefaultStack() bool     { return m.cfg.disableDefaultStack }
func (m *httpModule) StackOptions() []stack.Option  { return m.cfg.stackOpts }
func (m *httpModule) ServerOptions() []kithttpx.ServerOption {
	return m.cfg.serverOpts
}
func (m *httpModule) CustomReadiness() http.Handler { return m.cfg.customReadiness }

// ListenerProvider implementation.
func (m *httpModule) PublicListener() net.Listener   { return m.cfg.publicListener }
func (m *httpModule) InternalListener() net.Listener { return m.cfg.internalListener }
func (m *httpModule) InternalTLS() *tls.Config       { return m.cfg.internalTLS }

// DrainProvider implementation.
func (m *httpModule) DrainTimeout() time.Duration { return m.cfg.drainTimeout }

// PublicMiddleware implements [app.MiddlewareInstaller]: the in-flight
// limits at [app.PhaseInFlight].
func (m *httpModule) PublicMiddleware() []app.PhasedMiddleware {
	if len(m.cfg.inFlight) == 0 {
		return nil
	}
	if m.cfg.disableDefaultStack {
		panic("app/http: WithInFlightLimit needs the default stack, which marks the ordinary requests")
	}
	stacked := stack.Resolve(m.cfg.stackOpts...)
	if stacked.BodyIdle <= 0 || stacked.BodyMinRate <= 0 {
		// The limit reads bodies before a slot: without a deadline and a
		// minimum rate, a client could trickle one for the server's
		// ReadTimeout and hold its share of the body budget all along.
		panic("app/http: WithInFlightLimit needs stack.WithBodyDeadline with a minimum rate")
	}
	out := make([]app.PhasedMiddleware, 0, len(m.cfg.inFlight))
	for _, limit := range m.cfg.inFlight {
		if stacked.EnableTimeout && stacked.Timeout > 0 && limit.slots.MaxQueueWait() >= stacked.Timeout {
			panic("app/http: the in-flight limit's wait must be shorter than the stack's timeout")
		}
		out = append(out, app.PhasedMiddleware{Phase: app.PhaseInFlight, Func: limit.middleware})
	}
	return out
}

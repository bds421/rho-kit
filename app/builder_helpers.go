package app

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/bds421/rho-kit/core/v2/redact"
	"github.com/bds421/rho-kit/observability/v2/health"
	"github.com/bds421/rho-kit/runtime/v2/lifecycle"
)

// shutdownHookTimeout caps how long any single hook may take. Each
// hook still derives from the parent shutdown context (FR-011), so a
// runner-level force cancellation also propagates.
const shutdownHookTimeout = 10 * time.Second

func detachedTimeoutContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(parent), timeout)
}

// runShutdownHooks invokes every registered hook synchronously, with
// individual panic recovery and a per-hook timeout. Hook contexts are
// derived from parent so a runner-level force cancellation propagates
// to in-flight hooks (audit FR-011).
//
// Called from the lifecycle.Runner's BeforeStop callback so hooks see
// live infrastructure connections — DB pools, Redis clients, message
// brokers are still open at this point. Component teardown runs only
// after this function returns.
func runShutdownHooks(parent context.Context, hooks []func(context.Context), logger *slog.Logger) {
	if parent == nil {
		parent = context.Background()
	}
	for i, fn := range hooks {
		func(idx int, hook func(context.Context)) {
			hookCtx, cancel := context.WithTimeout(parent, shutdownHookTimeout)
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() {
					if rec := recover(); rec != nil {
						logger.Error("shutdown hook panicked",
							"hook_index", idx,
							redact.Panic(rec),
							"stack", string(debug.Stack()),
						)
					}
				}()
				hook(hookCtx)
			}()
			select {
			case <-done:
			case <-hookCtx.Done():
				logger.Error("shutdown hook timed out", "hook_index", idx, slog.Any("cause", context.Cause(hookCtx)))
			}
		}(i, fn)
	}
}

type bgSpec struct {
	name string
	fn   func(ctx context.Context) error
	opts []lifecycle.ComponentOption
}

// addTo registers the task with the runner, under its options.
func (s bgSpec) addTo(r *lifecycle.Runner) {
	r.Add(s.name, lifecycle.NewFuncComponent(s.untilShutdown()), s.opts...)
}

// untilShutdown adapts a Background task to the lifecycle Runner, which
// shuts the service down when any component returns. A task that finished
// its work with nil (start-up work such as writing a marker) waits for the
// shutdown instead; an error still stops the service.
func (s bgSpec) untilShutdown() func(context.Context) error {
	return func(ctx context.Context) error {
		if err := s.fn(ctx); err != nil {
			return err
		}
		<-ctx.Done()
		return nil
	}
}

func validateBackgroundSpec(name string, fn func(context.Context) error, opts ...lifecycle.ComponentOption) {
	for _, opt := range opts {
		if opt == nil {
			panic("app: Background option must not be nil")
		}
	}
	if name == "" {
		panic("app: Background requires a non-empty name")
	}
	if fn == nil {
		panic("app: Background requires a non-nil function")
	}
}

func validateDependencyCheck(check health.DependencyCheck, where string) {
	if err := health.ValidateDependencyCheck(check); err != nil {
		// err is kit-controlled validator output (no caller-supplied
		// secret content), so it is safe to surface alongside the call
		// site. This mirrors the %w-wrapped diagnostics on the
		// module-collected path in Builder.Run.
		panic(fmt.Sprintf("app: %s: invalid health check: %v", where, err))
	}
}

// buildIntegrationModules assembles the built-in modules the Builder always
// runs. Today that is only the httpclient module (tracing-aware when an
// app/tracing module is registered). JWT, PASETO, leader election, and
// other adapters live in app/* bridge packages and are registered by the
// caller via [Builder.With] — they are not assembled here.
//
// Init order relative to user modules: modules implementing
// [TracingProvider] are hoisted ahead of these builtins so the HTTP client
// can observe TracingActive(); remaining user modules initialize after
// builtins (see [Builder.With] and [Builder.RunContext]). Bridge modules
// that depend on the kit *http.Client (e.g. app/jwt) must therefore not
// implement TracingProvider, or must tolerate httpclient not being ready.
func (b *Builder) buildIntegrationModules() []Module {
	var modules []Module

	tracingActive := b.hasTracingModule()

	modules = append(modules, newHTTPClientModule(tracingActive, b.httpClientTimeout))

	return modules
}

// hasTracingModule reports whether the user has registered an OTel tracing
// adapter module (typically via app/tracing.Module()). The httpclient module
// queries this to decide whether to wrap its transport in OTel instrumentation.
// app/tracing modules expose a TracingProvider marker so app/v2 can detect
// them without importing OTel.
func (b *Builder) hasTracingModule() bool {
	for _, m := range b.modules {
		if _, ok := m.(TracingProvider); ok {
			return true
		}
	}
	return false
}

// hasRateLimitDeclaration reports whether any user-registered
// module implements [RateLimitDeclarer]. Used by Builder.Validate
// to enforce the explicit rate-limit-or-opt-out contract without
// duplicating module-name knowledge across packages.
func (b *Builder) hasRateLimitDeclaration() bool {
	for _, m := range b.modules {
		if _, ok := m.(RateLimitDeclarer); ok {
			return true
		}
	}
	return false
}

// TracingProvider is implemented by tracing adapter modules (typically
// app/tracing). The HTTP-client module uses the type to detect that tracing
// is configured without app/v2 importing OTel directly.
type TracingProvider interface {
	// TracingActive reports whether tracing was successfully initialized.
	// Tracing modules that failed to connect to the OTel collector but kept
	// running with a degraded health check return false here, so the HTTP
	// client transport is not wrapped in instrumentation that would never
	// flush.
	TracingActive() bool
}

// Package retry provides generic retry and backoff utilities for operations
// that may fail transiently. It consolidates the duplicated backoff patterns
// used across redis, messaging, and notification delivery.
package retry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"time"

	"github.com/cenkalti/backoff/v6"

	"github.com/bds421/rho-kit/core/v2/apperror"
	"github.com/bds421/rho-kit/core/v2/redact"
)

// Policy configures retry behaviour.
type Policy struct {
	// MaxRetries is the maximum number of retry attempts per stability cycle.
	// Zero means no retries (run once). Negative means unlimited.
	//
	// IMPORTANT: When StableReset is also set, MaxRetries applies per cycle —
	// each time the function runs for at least StableReset before failing,
	// the attempt counter resets, allowing another MaxRetries attempts. This
	// means the total number of attempts across all cycles is unbounded.
	// For a hard total-attempt cap regardless of stability, do not set
	// StableReset — or use an external counter via OnRetry.
	MaxRetries int

	// BaseDelay is the initial delay before the first retry.
	BaseDelay time.Duration

	// MaxDelay caps the delay returned to the caller after jitter is
	// applied. The underlying exponential backoff uses MaxDelay as its
	// pre-jitter MaxInterval; Next/Delay/doWithPolicy additionally
	// clamp the post-jitter value so sleeps never exceed MaxDelay.
	MaxDelay time.Duration

	// Factor is the exponential backoff multiplier (e.g. 2.0 for doubling).
	Factor float64

	// Jitter adds ±Jitter fraction of randomness to each delay.
	// 0.25 means ±25%. Zero disables jitter. FullJitter replaces it.
	Jitter float64

	// FullJitter draws each backoff delay at random from zero up to the
	// exponential delay of its attempt ("full jitter") instead of
	// jittering ±Jitter around it: the retries of many callers that
	// failed together, such as the deliveries an outage of their receiver
	// held back, spread over the whole interval rather than coming back
	// at once. Jitter is ignored. A wait the failure asks for
	// (DelayOverride, [StatusError]) is taken as given, not drawn.
	FullJitter bool

	// Rand draws a duration in [0, n) for FullJitter; nil uses
	// math/rand/v2. Tests set it for a deterministic sequence.
	Rand func(n time.Duration) time.Duration

	// StableReset (also known as "stability detection threshold") resets the
	// delay to BaseDelay when the function ran for at least this duration
	// before failing. This prevents escalating backoff for long-running
	// workers that fail after significant stable operation.
	// Zero disables stability detection.
	//
	// Note: in bounded retry (Do/DoWith), StableReset also resets the
	// attempt counter, effectively allowing unlimited retries as long as
	// each run lasts at least StableReset. This is by design for worker
	// loops (Loop). If you need a hard attempt cap, do not set StableReset.
	StableReset time.Duration

	// RetryIf determines whether a given error should be retried.
	// When nil, all errors are considered retryable.
	RetryIf func(err error) bool

	// OnRetry is called before sleeping between retries.
	// attempt is 1-based (first retry attempt is 1) within the current
	// stability cycle. When StableReset fires, the counter resets to 1.
	// For total-attempt tracking across cycles, use an external counter.
	OnRetry func(err error, attempt int, delay time.Duration)

	// MaxElapsedTime, if > 0, aborts the retry loop once the total
	// wall-clock time spent since the first attempt reaches this limit.
	// Use this to bound retries by SLO budget rather than just attempt
	// count. Zero disables the cap (only MaxRetries applies).
	MaxElapsedTime time.Duration

	// DelayOverride, if set, can replace the computed exponential delay
	// based on the failing error — typically used to honor a server's
	// Retry-After header. A zero from the callback, or no callback,
	// falls through to the RetryAfter of a [StatusError] in err, then to
	// the policy's exponential delay. MaxDelay is the only bound on the
	// override and on the server's Retry-After alike, so a policy whose
	// caller has a tight context sets a MaxDelay that fits it.
	DelayOverride func(err error) time.Duration

	// Logger receives diagnostic events from Do/DoWith — RetryIf /
	// DelayOverride / OnRetry callback panics, and the per-attempt
	// fields when those callbacks themselves want context. When nil,
	// the package falls back to [slog.Default]. Matches the kit's
	// per-package WithLogger convention; provided as a struct field
	// rather than an option because Policy is the canonical
	// configuration carrier for Do/DoWith. The Loop entry point still
	// takes its logger positionally for backwards compatibility.
	Logger *slog.Logger

	// Name identifies this Policy in Prometheus metric labels (with
	// Metrics set). Bounded developer-defined identifier, validated
	// via [promutil.ValidateStaticLabelValue] at metric-emit time;
	// empty maps to "unnamed". Independent of [retry.Loop]'s
	// component arg (Loop continues to use its positional component
	// for log lines).
	Name string

	// Metrics, when non-nil, records per-call outcome and
	// attempts-until-terminal histogram. See [NewMetrics] for the
	// label taxonomy. Independent of OnRetry — callers can wire
	// both: OnRetry surfaces per-attempt details, Metrics records
	// aggregates suitable for alerting.
	Metrics *Metrics
}

// DefaultPolicy returns a sensible default: 3 retries, 1s base, 30s max, 2x factor,
// ±25% jitter, and a RetryIf predicate that skips apperror.Permanent errors.
//
// The RetryIf default matters: without it (nil), every error — including
// validation failures, permission denials, and explicitly permanent errors —
// would be retried, which is rarely correct for a generic helper. Callers
// that genuinely want "retry every error" must pass WithRetryIf(nil) or a
// custom predicate.
func DefaultPolicy() Policy {
	return Policy{
		MaxRetries: 3,
		BaseDelay:  1 * time.Second,
		MaxDelay:   30 * time.Second,
		Factor:     2.0,
		Jitter:     0.25,
		RetryIf:    RetryIfNotPermanent,
	}
}

// WorkerPolicy returns a policy tuned for long-running worker loops: unlimited retries,
// stability detection, matching the existing redis/messaging patterns.
func WorkerPolicy() Policy {
	return Policy{
		MaxRetries:  -1, // unlimited
		BaseDelay:   3 * time.Second,
		MaxDelay:    60 * time.Second,
		Factor:      2.0,
		Jitter:      0.25,
		StableReset: 30 * time.Second,
	}
}

// Option configures a Policy.
type Option func(*Policy)

// WithMaxRetries sets the maximum retry attempts.
func WithMaxRetries(n int) Option { return func(p *Policy) { p.MaxRetries = n } }

// WithBaseDelay sets the initial backoff delay.
//
// FR-087 [MED]: panics on d <= 0. A zero base delay turns the
// retry loop into a tight CPU-burning spin; a negative one is
// always a wiring bug.
func WithBaseDelay(d time.Duration) Option {
	if d <= 0 {
		panic("retry: WithBaseDelay requires d > 0")
	}
	return func(p *Policy) { p.BaseDelay = d }
}

// WithMaxDelay sets the maximum backoff delay.
//
// FR-087 [MED]: panics on d <= 0. A non-positive cap silently
// disables the cap and lets exponential backoff exceed any sane
// bound.
func WithMaxDelay(d time.Duration) Option {
	if d <= 0 {
		panic("retry: WithMaxDelay requires d > 0")
	}
	return func(p *Policy) { p.MaxDelay = d }
}

// WithFactor sets the exponential backoff multiplier.
//
// FR-087 [MED]: panics on f < 1. A factor below 1 produces a
// shrinking series (the second retry sleeps less than the first),
// which defeats the backoff and is always a wiring bug.
func WithFactor(f float64) Option {
	if f < 1 {
		panic("retry: WithFactor requires f >= 1")
	}
	return func(p *Policy) { p.Factor = f }
}

// WithMaxElapsedTime aborts retries once cumulative wall-clock time
// reaches d. Zero disables the cap.
func WithMaxElapsedTime(d time.Duration) Option {
	if d < 0 {
		panic("retry: WithMaxElapsedTime requires d >= 0")
	}
	return func(p *Policy) { p.MaxElapsedTime = d }
}

// WithDelayOverride sets a callback that can override the computed
// exponential delay based on the failing error — typically used for
// HTTP Retry-After headers. Return zero to use the policy's default.
func WithDelayOverride(fn func(err error) time.Duration) Option {
	return func(p *Policy) { p.DelayOverride = fn }
}

// WithJitter sets the jitter fraction. Must be in [0, 1]; values outside
// the range are panic-on-construction (matches WithFactor / WithMaxDelay).
// Silent clamping was inconsistent with [Policy.Validate], which rejects
// the same input on the struct-literal path.
func WithJitter(f float64) Option {
	if f < 0 || f > 1 {
		panic("retry: WithJitter requires 0 <= f <= 1")
	}
	return func(p *Policy) { p.Jitter = f }
}

// WithFullJitter draws each backoff delay at random from zero up to the
// exponential delay of its attempt; see [Policy.FullJitter].
func WithFullJitter() Option { return func(p *Policy) { p.FullJitter = true } }

// WithStableReset enables stability detection: if the function runs for at
// least d before failing, the delay resets to BaseDelay.
func WithStableReset(d time.Duration) Option {
	if d < 0 {
		panic("retry: WithStableReset requires d >= 0")
	}
	return func(p *Policy) { p.StableReset = d }
}

// WithRetryIf sets a predicate that decides whether an error should be retried.
func WithRetryIf(fn func(err error) bool) Option { return func(p *Policy) { p.RetryIf = fn } }

// WithOnRetry registers a callback invoked before each retry delay.
func WithOnRetry(fn func(err error, attempt int, delay time.Duration)) Option {
	return func(p *Policy) { p.OnRetry = fn }
}

// RetryIfNotPermanent returns false for apperror.Permanent errors.
// This is a convenience predicate for WithRetryIf.
func RetryIfNotPermanent(err error) bool {
	return !apperror.IsPermanent(err)
}

// Do executes fn and retries on error according to the given options.
// The default policy is DefaultPolicy(); options override individual fields.
// Returns the last error if all retries are exhausted or ctx is cancelled.
//
// Note: when StableReset and MaxRetries are both set, the attempt counter
// resets after a stable run, effectively allowing more than MaxRetries total
// attempts across stability cycles. Use MaxRetries alone for a firm cap.
func Do(ctx context.Context, fn func(ctx context.Context) error, opts ...Option) error {
	if fn == nil {
		panic("retry: Do requires a non-nil fn")
	}
	p := DefaultPolicy()
	for _, o := range opts {
		if o == nil {
			panic("retry: Do option must not be nil")
		}
		o(&p)
	}
	ctx, span := startSpan(ctx, "retry.Do", p.MaxRetries)
	defer span.End()
	err := doWithPolicy(ctx, p, fn)
	recordResult(span, err)
	return err
}

// DoWith executes fn using a specific base policy (overridden by opts).
func DoWith(ctx context.Context, base Policy, fn func(ctx context.Context) error, opts ...Option) error {
	if fn == nil {
		panic("retry: DoWith requires a non-nil fn")
	}
	for _, o := range opts {
		if o == nil {
			panic("retry: DoWith option must not be nil")
		}
		o(&base)
	}
	ctx, span := startSpan(ctx, "retry.DoWith", base.MaxRetries)
	defer span.End()
	err := doWithPolicy(ctx, base, fn)
	recordResult(span, err)
	return err
}

// Loop runs fn in an infinite restart loop with exponential backoff, logging
// errors between restarts. Blocks until ctx is cancelled.
// Uses WorkerPolicy() as default; options override individual fields.
func Loop(ctx context.Context, logger *slog.Logger, component string, fn func(ctx context.Context) error, opts ...Option) {
	if fn == nil {
		panic("retry: Loop requires a non-nil fn")
	}
	if logger == nil {
		logger = slog.Default()
	}
	p := loopPolicy(opts)
	bo := newBackOff(p)
	attempt := 0
	loopStart := time.Now()
	for {
		// Check ctx before invoking fn to avoid one extra execution
		// after the timer fires but ctx is already cancelled.
		if ctx.Err() != nil {
			return
		}

		start := time.Now()
		err := callLoopFunc(fn, ctx)

		// fn's err takes precedence over ctx.Err: if fn failed at the
		// same instant ctx was cancelled, log the business error before
		// exiting rather than silently swallowing it.
		if err != nil && ctx.Err() != nil {
			logger.Error(component+" stopped during shutdown",
				redact.Error(err),
			)
			return
		}
		if ctx.Err() != nil {
			return
		}

		// Workers that return nil mean "graceful completion" — Loop should
		// exit, not infinitely restart. Without this guard a nil-returning
		// worker burns the full retry/backoff sequence with nil errors and
		// hands nil to RetryIf predicates that don't expect it.
		if err == nil {
			return
		}

		wait, plan := evaluateRetry(logger, component, p, bo, &attempt, loopStart, start, err)
		if plan != retryPlanContinue {
			logLoopStop(logger, component, plan, err, attempt, loopStart, p)
			return
		}

		logger.Warn(component+" stopped, restarting",
			redact.Error(err),
			"restart_delay", wait,
			"attempt", attempt+1,
		)

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		attempt++
	}
}

// loopPolicy is WorkerPolicy with opts applied.
func loopPolicy(opts []Option) Policy {
	p := WorkerPolicy()
	for _, o := range opts {
		if o == nil {
			panic("retry: Loop option must not be nil")
		}
		o(&p)
	}
	mustValidatePolicy("retry: Loop policy", p)
	return p
}

// logLoopStop logs why Loop stops retrying.
func logLoopStop(logger *slog.Logger, component string, plan retryPlan, err error, attempt int, loopStart time.Time, p Policy) {
	switch plan {
	case retryPlanStopNonRetryable:
		logger.Error(component+" stopped with non-retryable error", redact.Error(err))
	case retryPlanStopMaxElapsed:
		logger.Error(component+" max elapsed time exceeded, stopping",
			redact.Error(err), "elapsed", time.Since(loopStart), "max", p.MaxElapsedTime)
	case retryPlanStopMaxRetries:
		logger.Error(component+" max retries exhausted, stopping",
			"attempts", attempt, "max", p.MaxRetries)
	}
}

// retryPlan is the shared post-failure decision for Loop and doWithPolicy.
// Both entry points drive the same state machine so StableReset / MaxRetries
// / MaxElapsedTime / DelayOverride ordering cannot drift between them.
type retryPlan int

const (
	retryPlanContinue retryPlan = iota
	retryPlanStopNonRetryable
	retryPlanStopMaxElapsed
	retryPlanStopMaxRetries
)

// evaluateRetry applies the shared retry policy after a failed attempt.
// attempt may be reset to 0 when StableReset fires (must run before the
// MaxRetries check so a stable run gets a fresh attempt budget).
// On retryPlanContinue, wait is the delay before the next attempt and
// OnRetry has already been invoked.
func evaluateRetry(
	logger *slog.Logger,
	component string,
	p Policy,
	bo *backoff.ExponentialBackOff,
	attempt *int,
	loopStart, attemptStart time.Time,
	err error,
) (wait time.Duration, plan retryPlan) {
	if p.RetryIf != nil && !callRetryIf(logger, component, p.RetryIf, err) {
		return 0, retryPlanStopNonRetryable
	}
	// Bound by total wall-clock so retries don't outlast the caller's
	// SLO budget even when MaxRetries is unlimited / generous.
	if p.MaxElapsedTime > 0 && time.Since(loopStart) >= p.MaxElapsedTime {
		return 0, retryPlanStopMaxElapsed
	}
	// Check StableReset before MaxRetries so a stable run resets the
	// counter — consistent between Loop and doWithPolicy.
	if p.StableReset > 0 && time.Since(attemptStart) >= p.StableReset {
		bo.Reset()
		*attempt = 0
	}
	if p.MaxRetries >= 0 && *attempt >= p.MaxRetries {
		return 0, retryPlanStopMaxRetries
	}

	wait = p.spread(bo.NextBackOff())
	if override := askedDelay(logger, component, p, err); override > 0 {
		wait = override
	}
	// Clamp post-jitter backoff and hostile/unbounded Retry-After-style
	// overrides to MaxDelay so a peer cannot stall the retry loop and
	// sleeps never exceed the documented cap.
	wait = clampDelay(wait, p.MaxDelay)
	if p.OnRetry != nil {
		callOnRetry(logger, component, p.OnRetry, err, *attempt+1, wait)
	}
	return wait, retryPlanContinue
}

func callLoopFunc(fn func(context.Context) error, ctx context.Context) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("retry: worker panic: %s", redact.PanicValue(rec))
		}
	}()
	return fn(ctx)
}

func callRetryIf(logger *slog.Logger, component string, fn func(error) bool, err error) (retry bool) {
	defer func() {
		if rec := recover(); rec != nil {
			logger.Error(component+" RetryIf callback panicked",
				redact.Panic(rec),
				"stack", string(debug.Stack()),
			)
			retry = false
		}
	}()
	return fn(err)
}

func callDelayOverride(logger *slog.Logger, component string, fn func(error) time.Duration, err error) (delay time.Duration) {
	defer func() {
		if rec := recover(); rec != nil {
			logger.Error(component+" DelayOverride callback panicked",
				redact.Panic(rec),
				"stack", string(debug.Stack()),
			)
			delay = 0
		}
	}()
	return fn(err)
}

// askedDelay is the wait the failure asks for: p.DelayOverride's when
// positive, else the Retry-After of a [StatusError] in err; zero when
// neither asks.
func askedDelay(logger *slog.Logger, component string, p Policy, err error) time.Duration {
	if p.DelayOverride != nil {
		if override := callDelayOverride(logger, component, p.DelayOverride, err); override > 0 {
			return override
		}
	}
	if se, ok := errors.AsType[*StatusError](err); ok && se.RetryAfter > 0 {
		return se.RetryAfter
	}
	return 0
}

func callOnRetry(logger *slog.Logger, component string, fn func(error, int, time.Duration), err error, attempt int, delay time.Duration) {
	defer func() {
		if rec := recover(); rec != nil {
			logger.Error(component+" OnRetry callback panicked",
				redact.Panic(rec),
				"attempt", attempt,
				"stack", string(debug.Stack()),
			)
		}
	}()
	fn(err, attempt, delay)
}

// Delay computes the backoff delay for a given attempt using the policy.
// When Jitter is 0 the sequence is deterministic: attempt 0 returns
// BaseDelay, attempt 1 returns BaseDelay*Factor, etc., capping at MaxDelay
// for attempts beyond the backoff sequence. When Jitter > 0 (e.g. the 0.25
// used by DefaultPolicy and WorkerPolicy) each returned delay is randomized
// within ±Jitter of that interval, so Delay is not deterministic and should
// not be relied on for fixed scheduling. With FullJitter it is drawn from
// zero up to that interval. Negative attempts are clamped to 0.
func (p Policy) Delay(attempt int) time.Duration {
	mustValidatePolicy("retry: Policy.Delay", p)
	if attempt < 0 {
		attempt = 0
	}
	bo := newBackOff(p)
	var wait time.Duration
	for i := 0; i <= attempt; i++ {
		wait = bo.NextBackOff()
	}
	if wait == 0 {
		wait = p.BaseDelay
	}
	return p.spread(clampDelay(wait, p.MaxDelay))
}

// spread applies FullJitter to the exponential delay d: a draw from zero
// up to d, both included. Without FullJitter it returns d.
func (p Policy) spread(d time.Duration) time.Duration {
	if !p.FullJitter || d <= 0 {
		return d
	}
	draw := p.Rand
	if draw == nil {
		draw = rand.N[time.Duration]
	}
	// A Rand outside [0, n) is held to the interval rather than trusted.
	return min(max(draw(d+1), 0), d)
}

func doWithPolicy(ctx context.Context, p Policy, fn func(ctx context.Context) error) (retErr error) {
	mustValidatePolicy("retry: Do policy", p)
	logger := p.Logger
	if logger == nil {
		logger = slog.Default()
	}
	bo := newBackOff(p)
	attempt := 0
	// totalAttempts is the all-attempts-since-start counter the metric
	// histograms emit. It never resets, unlike `attempt` which restarts
	// on StableReset cycles.
	totalAttempts := 0
	loopStart := time.Now()
	defer func() {
		p.Metrics.recordOutcome(p.Name, classifyRetryOutcome(retErr, ctx), totalAttempts)
	}()

	for {
		// Honor a pre-cancelled ctx — otherwise the caller pays one full
		// fn() invocation against an already-dead context.
		if err := ctx.Err(); err != nil {
			return err
		}

		start := time.Now()
		totalAttempts++
		err := fn(ctx)
		if err == nil {
			// A successful attempt wins over a concurrent cancellation.
			// Callers that need to observe ctx death after success can
			// check ctx.Err() themselves; masking success as failure
			// loses the only signal that work completed.
			return nil
		}
		// fn returned a real error: it takes precedence over ctx.Err().
		// Joining preserves both signals for callers that care to inspect.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(err, ctxErr)
		}

		wait, plan := evaluateRetry(logger, "retry", p, bo, &attempt, loopStart, start, err)
		switch plan {
		case retryPlanStopNonRetryable, retryPlanStopMaxElapsed, retryPlanStopMaxRetries:
			return err
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			// Preserve the last fn error alongside cancellation so callers
			// can distinguish "never ran" from "failed then cancelled mid-backoff".
			return errors.Join(err, ctx.Err())
		case <-timer.C:
		}

		attempt++
	}
}

// Backoff computes successive exponential backoff delays. It wraps the
// underlying backoff implementation so callers don't depend on third-party
// types. Use Policy.NewBackoff to create one.
//
// A Backoff is NOT safe for concurrent use. Next and Reset mutate shared
// state (the wrapped cenkalti/backoff, which is itself documented as not
// thread-safe) without synchronization. Drive a single Backoff from one
// goroutine, or create a separate Backoff per goroutine.
type Backoff struct {
	bo *backoff.ExponentialBackOff
	p  Policy
}

// NewBackoff creates a Backoff configured from the policy's parameters.
// Call Next() to get successive delays and Reset() to restart the sequence.
func (p Policy) NewBackoff() *Backoff {
	mustValidatePolicy("retry: Policy.NewBackoff", p)
	return &Backoff{bo: newBackOff(p), p: p}
}

// Next returns the next backoff delay in the sequence, clamped to
// the policy's MaxDelay so post-jitter values never exceed the cap,
// and drawn from zero up to it under FullJitter.
func (b *Backoff) Next() time.Duration {
	return b.p.spread(clampDelay(b.bo.NextBackOff(), b.bo.MaxInterval))
}

// Reset restarts the backoff sequence from the initial delay.
func (b *Backoff) Reset() {
	b.bo.Reset()
}

// newBackOff creates an ExponentialBackOff from the policy. We wrap
// cenkalti/backoff rather than implementing exponential backoff from scratch
// because it provides well-tested jitter, clamping, and overflow handling.
// The wrapper adds: stability detection (StableReset), retry predicates
// (RetryIf), structured logging (OnRetry), and context-aware cancellation —
// none of which cenkalti/backoff provides out of the box.
func newBackOff(p Policy) *backoff.ExponentialBackOff {
	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = p.BaseDelay
	bo.MaxInterval = p.MaxDelay
	bo.Multiplier = p.Factor
	bo.RandomizationFactor = p.Jitter
	if p.FullJitter {
		bo.RandomizationFactor = 0 // spread draws the whole delay instead
	}
	return bo
}

// clampDelay enforces MaxDelay as a hard post-jitter ceiling. The
// cenkalti/backoff MaxInterval only caps the pre-jitter RetryInterval,
// so without this clamp DefaultPolicy(MaxDelay=30s, Jitter=0.25) can
// sleep up to ~37.5s.
func clampDelay(wait, max time.Duration) time.Duration {
	if max > 0 && wait > max {
		return max
	}
	return wait
}

func mustValidatePolicy(what string, p Policy) {
	if err := p.Validate(); err != nil {
		panic(what + ": " + err.Error())
	}
}

// Validate returns an error when a Policy contains invalid timing or backoff
// settings. Constructors and execution helpers panic on this error so retry
// misconfiguration fails fast rather than creating tight retry loops.
func (p Policy) Validate() error {
	if p.BaseDelay <= 0 {
		return fmt.Errorf("base delay must be > 0")
	}
	if p.MaxDelay <= 0 {
		return fmt.Errorf("max delay must be > 0")
	}
	if p.Factor < 1 {
		return fmt.Errorf("factor must be >= 1")
	}
	if p.Jitter < 0 || p.Jitter > 1 {
		return fmt.Errorf("jitter must be between 0 and 1")
	}
	if p.StableReset < 0 {
		return fmt.Errorf("stable reset must be >= 0")
	}
	if p.MaxElapsedTime < 0 {
		return fmt.Errorf("max elapsed time must be >= 0")
	}
	return nil
}

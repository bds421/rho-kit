package budget

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/bds421/rho-kit/core/v2/clock"
	"github.com/bds421/rho-kit/core/v2/redact"
)

// Fallback charges Shared and, while it fails, Local: a shared budget
// (Redis) that is unreachable narrows the cap to one instance instead of
// refusing every charge, as data/ratelimit's Fallback does for limiters.
// An argument both reject (an invalid key or amount) and a charge whose
// caller has gone are not budget failures. Shared's own timeouts bound
// each call; the fallback adds none.
//
// A refund must reach the budget that took the charge, which only the
// charge knows: [Fallback.Charge] returns a [Charge] whose Refund credits
// it there. Fallback therefore does not implement [Refunder], and
// [Refund] reports ok=false for it.
type Fallback struct {
	// Shared is charged first; Local while Shared fails. With Local nil,
	// Shared's errors are returned.
	Shared, Local Budget
	// Logger reports when Shared starts failing and when it answers
	// again; nil logs through slog.Default.
	Logger *slog.Logger
	// Now stamps each charge for its refund; nil reads the system clock.
	// Give it the clock the budgets read.
	Now clock.Func

	down atomic.Bool
}

var _ Budget = (*Fallback)(nil)

// ErrRefunded is returned by [Charge.Refund] for a charge refunded before.
var ErrRefunded = errors.New("budget: charge already refunded")

// Charge is one charge of a [Fallback]: its outcome, and the budget and
// amount it took. Copies of a Charge share its refund.
type Charge struct {
	Allowed    bool
	Remaining  int64
	RetryAfter time.Duration

	key      string
	amount   int64
	at       time.Time
	budget   Budget
	refunded *atomic.Bool
}

// Refund credits amount of c back to the budget that took it, for the
// period of the charge, once: amount is capped at what the charge took,
// and a second Refund credits nothing and answers [ErrRefunded]. A refund
// that fails is not retried by a second call, since the budget may have
// credited it anyway; that errs toward the cap. A charge that was not
// allowed took nothing and credits nothing. It answers
// [errors.ErrUnsupported] when that budget cannot refund.
func (c Charge) Refund(ctx context.Context, amount int64) (remaining int64, err error) {
	if !c.Allowed {
		return c.Remaining, nil
	}
	if amount < 0 {
		return 0, ErrInvalidAmount
	}
	if !c.refunded.CompareAndSwap(false, true) {
		return 0, ErrRefunded
	}
	remaining, ok, err := Refund(ctx, c.budget, c.key, min(amount, c.amount), c.at)
	if err == nil && !ok {
		return 0, errors.ErrUnsupported
	}
	return remaining, err
}

// Charge charges amount to key in Shared, or in Local while Shared fails.
func (f *Fallback) Charge(ctx context.Context, key string, amount int64) (Charge, error) {
	at := clock.OrSystem(f.Now)()
	allowed, remaining, retryAfter, err := f.Shared.Consume(ctx, key, amount)
	if err == nil {
		f.up(ctx)
		return Charge{Allowed: allowed, Remaining: remaining, RetryAfter: retryAfter, key: key, amount: amount, at: at, budget: f.Shared, refunded: new(atomic.Bool)}, nil
	}
	if !f.fallsBack(ctx, err) {
		return Charge{}, cmp.Or(ctx.Err(), err)
	}
	allowed, remaining, retryAfter, err = f.Local.Consume(ctx, key, amount)
	if err != nil {
		return Charge{}, err
	}
	return Charge{Allowed: allowed, Remaining: remaining, RetryAfter: retryAfter, key: key, amount: amount, at: at, budget: f.Local, refunded: new(atomic.Bool)}, nil
}

// Consume charges as [Fallback.Charge] does, for callers that never
// refund.
func (f *Fallback) Consume(ctx context.Context, key string, amount int64) (bool, int64, time.Duration, error) {
	c, err := f.Charge(ctx, key, amount)
	return c.Allowed, c.Remaining, c.RetryAfter, err
}

// Peek reads Shared, or Local while Shared fails.
func (f *Fallback) Peek(ctx context.Context, key string) (int64, error) {
	remaining, err := f.Shared.Peek(ctx, key)
	if err == nil {
		f.up(ctx)
		return remaining, nil
	}
	if !f.fallsBack(ctx, err) {
		return 0, cmp.Or(ctx.Err(), err)
	}
	return f.Local.Peek(ctx, key)
}

// fallsBack reports whether err of Shared is a failure Local answers in
// its place, and logs the first of an outage.
func (f *Fallback) fallsBack(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, ErrInvalidKey) || errors.Is(err, ErrInvalidAmount) || f.Local == nil {
		return false
	}
	if f.down.CompareAndSwap(false, true) {
		f.logger().WarnContext(ctx, "shared budget unavailable; this instance counts alone",
			redact.Error(err), redact.ErrorMessage(err))
	}
	return true
}

// up logs the end of an outage once.
func (f *Fallback) up(ctx context.Context) {
	if f.down.CompareAndSwap(true, false) {
		f.logger().InfoContext(ctx, "shared budget reachable again; the budget is shared")
	}
}

func (f *Fallback) logger() *slog.Logger {
	return cmp.Or(f.Logger, slog.Default())
}

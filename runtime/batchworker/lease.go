package batchworker

import (
	"context"
	"errors"
	"time"
)

// ErrLeaseLost is what a finish function of [DrainLeased] returns when the
// item's lease ran out and another worker claimed it meanwhile: that
// worker's outcome counts, so DrainLeased drops this one without an error.
var ErrLeaseLost = errors.New("batchworker: the lease was lost")

// Lease says how [DrainLeased] claims work.
type Lease struct {
	// Duration is how long one claimed item is reserved for its attempt.
	// Required.
	Duration time.Duration
	// Batch is the most items one call claims; 0 claims until none is due.
	// A caller that gets Batch back calls again (after other work).
	Batch int
	// Now replaces time.Now, for tests.
	Now func() time.Time
}

// DrainLeased works through due items one at a time, each claimed alone
// with a lease for one attempt, so a slow run never outlives the leases of
// its last items and several workers never attempt the same item at once.
//
// claim reserves one item due at now until until (in a table: next attempt
// time set to until) and reports ok=false when none is due. attempt runs
// with a context that ends after the lease duration, so an attempt never
// outlasts its lease.
// finish stores the outcome, guarded by the lease it was claimed with (in a
// table: only while the next attempt time is still until); it returns
// [ErrLeaseLost] when the lease ran out and another worker claimed the item.
//
// DrainLeased returns how many items it claimed and the errors of claim
// (which ends the call) and finish, joined. It ends when ctx does.
func DrainLeased[T, R any](
	ctx context.Context,
	l Lease,
	claim func(ctx context.Context, now, until time.Time) (item T, ok bool, err error),
	attempt func(ctx context.Context, item T) R,
	finish func(ctx context.Context, item T, outcome R, until time.Time) error,
) (int, error) {
	if l.Duration <= 0 || l.Batch < 0 {
		return 0, errors.New("batchworker: DrainLeased needs a positive lease and a batch not negative")
	}
	now := l.Now
	if now == nil {
		now = time.Now
	}
	var errs []error
	n := 0
	for ; (l.Batch == 0 || n < l.Batch) && ctx.Err() == nil; n++ {
		start := now()
		until := start.Add(l.Duration)
		item, ok, err := claim(ctx, start, until)
		if err != nil {
			return n, errors.Join(append(errs, err)...)
		}
		if !ok {
			break
		}
		attemptCtx, cancel := context.WithTimeout(ctx, l.Duration)
		outcome := attempt(attemptCtx, item)
		cancel()
		if err := finish(ctx, item, outcome, until); err != nil && !errors.Is(err, ErrLeaseLost) {
			errs = append(errs, err)
		}
	}
	return n, errors.Join(errs...)
}

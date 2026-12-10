package periodic

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// stopTimeout is how long [Run] waits for the client to stop.
const stopTimeout = 10 * time.Second

// RunOption configures [Run].
type RunOption func(*runConfig)

type runConfig struct {
	// soft is how long running jobs may finish after the stop; zero
	// cancels them at once (the client runs on the stopping context).
	soft time.Duration
	// hard is how long the client may take to return once its jobs are
	// cancelled.
	hard time.Duration
}

// WithSoftStop lets the jobs that run when ctx ends finish for up to soft;
// it takes no new job meanwhile. Then it cancels what still runs and waits
// up to hard for the client to return. River runs a cancelled job again
// later, on this or another replica. Without it, the end of ctx cancels
// the running jobs at once.
//
// The stop takes up to soft+hard: give the background function that much
// with [lifecycle.StopBudget], or the lifecycle's share of its stop timeout
// ends it first.
//
// Panics if soft or hard is not positive.
//
// [lifecycle.StopBudget]: https://pkg.go.dev/github.com/bds421/rho-kit/runtime/v2/lifecycle#StopBudget
func WithSoftStop(soft, hard time.Duration) RunOption {
	if soft <= 0 || hard <= 0 {
		panic("periodic: WithSoftStop requires a positive soft and hard stop")
	}
	return func(c *runConfig) {
		c.soft = soft
		c.hard = hard
	}
}

// Run starts the client and stops it when ctx ends, for a lifecycle's
// background function. By default the end of ctx cancels the running jobs
// and Run waits up to 10 s for the client to return; [WithSoftStop] lets
// them finish first.
func Run(client *river.Client[pgx.Tx], opts ...RunOption) func(context.Context) error {
	return run(client, opts...)
}

// jobClient is the part of a River client [Run] uses.
type jobClient interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	StopAndCancel(ctx context.Context) error
}

func run(client jobClient, opts ...RunOption) func(context.Context) error {
	cfg := runConfig{hard: stopTimeout}
	for _, opt := range opts {
		if opt == nil {
			panic("periodic: Run option must not be nil")
		}
		opt(&cfg)
	}
	return func(ctx context.Context) error {
		// River cancels its running jobs when the context it started on
		// ends; a soft stop starts it on one the stop does not cancel.
		startCtx := ctx
		if cfg.soft > 0 {
			startCtx = context.WithoutCancel(ctx)
		}
		if err := client.Start(startCtx); err != nil {
			return err
		}
		<-ctx.Done()
		return cfg.stop(context.WithoutCancel(ctx), client)
	}
}

// stop stops c softly for cfg.soft, if set, then cancels its jobs and
// waits up to cfg.hard for it to return.
func (cfg runConfig) stop(ctx context.Context, c jobClient) error {
	if cfg.soft > 0 {
		softCtx, cancel := context.WithTimeout(ctx, cfg.soft)
		err := c.Stop(softCtx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		hardCtx, cancelHard := context.WithTimeout(ctx, cfg.hard)
		defer cancelHard()
		return c.StopAndCancel(hardCtx)
	}
	stopCtx, cancel := context.WithTimeout(ctx, cfg.hard)
	defer cancel()
	return c.Stop(stopCtx)
}

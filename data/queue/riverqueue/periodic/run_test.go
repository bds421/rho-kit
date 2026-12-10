package periodic

import (
	"context"
	"testing"
	"time"
)

// fakeClient records how it was started and stopped; its Stop returns once
// its jobs finish (finished) or its context ends.
type fakeClient struct {
	finished  bool
	startCtx  context.Context
	stops     int
	cancelled bool
}

func (c *fakeClient) Start(ctx context.Context) error {
	c.startCtx = ctx
	return nil
}

func (c *fakeClient) Stop(ctx context.Context) error {
	c.stops++
	if c.finished {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (c *fakeClient) StopAndCancel(context.Context) error {
	c.cancelled = true
	return nil
}

// runUntilStopped runs fn and ends its context at once.
func runUntilStopped(t *testing.T, fn func(context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return fn(ctx)
}

// Without a soft stop, the end of the context is River's hard stop: the
// client runs on that context.
func TestRunStopsHardByDefault(t *testing.T) {
	c := &fakeClient{finished: true}
	err := runUntilStopped(t, run(c))
	if err != nil || c.startCtx.Err() == nil || c.stops != 1 || c.cancelled {
		t.Errorf("err %v, start context %v, stops %d, cancelled %v", err, c.startCtx.Err(), c.stops, c.cancelled)
	}
}

// A soft stop lets the running jobs finish: the client runs on a context
// the stop does not end, and is never cancelled when its jobs finish.
func TestRunStopsSoftlyWhenTheJobsFinish(t *testing.T) {
	c := &fakeClient{finished: true}
	err := runUntilStopped(t, run(c, WithSoftStop(time.Minute, time.Minute)))
	if err != nil || c.startCtx.Err() != nil || c.stops != 1 || c.cancelled {
		t.Errorf("err %v, start context %v, stops %d, cancelled %v", err, c.startCtx.Err(), c.stops, c.cancelled)
	}
}

// Jobs still running when the soft stop runs out are cancelled.
func TestRunCancelsTheJobsPastTheSoftStop(t *testing.T) {
	c := &fakeClient{}
	err := runUntilStopped(t, run(c, WithSoftStop(time.Nanosecond, time.Minute)))
	if err != nil || c.stops != 1 || !c.cancelled {
		t.Errorf("err %v, stops %d, cancelled %v", err, c.stops, c.cancelled)
	}
}

func TestWithSoftStopRefusesANonPositiveDuration(t *testing.T) {
	for _, d := range [][2]time.Duration{{0, time.Second}, {time.Second, 0}, {-time.Second, time.Second}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("WithSoftStop(%s, %s) did not panic", d[0], d[1])
				}
			}()
			WithSoftStop(d[0], d[1])
		}()
	}
}

package centrifuge

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// recorded collects what a Coalescer published, as "channel data".
type recorded struct {
	mu   sync.Mutex
	sent []string
	fail error
}

func (r *recorded) publish(channel string, data []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return r.fail
	}
	r.sent = append(r.sent, channel+" "+string(data))
	return nil
}

func (r *recorded) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.sent
	r.sent = nil
	return out
}

// sends publishes each of data on channel and fails the test on an error.
func sends(t *testing.T, c *Coalescer, channel string, data ...string) {
	t.Helper()
	for _, d := range data {
		if err := c.Publish(channel, []byte(d)); err != nil {
			t.Fatal(err)
		}
	}
}

// after lets d pass and returns what r published meanwhile.
func after(r *recorded, d time.Duration) []string {
	time.Sleep(d)
	synctest.Wait()
	return r.take()
}

func TestCoalescerSendsTheFirstAtOnceAndTheLatestPerInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r recorded
		c := NewCoalescer(r.publish, 2*time.Second)
		sends(t, c, "a", "1", "2", "3")
		sends(t, c, "b", "x")
		// Each channel's first at once, on its own.
		if got := r.take(); !slices.Equal(got, []string{"a 1", "b x"}) {
			t.Fatalf("at once: %v", got)
		}
		// The latest that waited, once; nothing waited on b.
		if got := after(&r, 2*time.Second); !slices.Equal(got, []string{"a 3"}) {
			t.Fatalf("after one interval: %v", got)
		}
		// Still within the interval that publish started.
		sends(t, c, "a", "4")
		if got := r.take(); got != nil {
			t.Fatalf("within the next interval: %v", got)
		}
		if got := after(&r, 2*time.Second); !slices.Equal(got, []string{"a 4"}) {
			t.Fatalf("after the next interval: %v", got)
		}
		// A quiet interval forgets the channel: the next goes out at once.
		if got := after(&r, 2*time.Second); got != nil || c.Waiting() != 0 {
			t.Fatalf("a quiet interval: %v, %d channels kept", got, c.Waiting())
		}
		sends(t, c, "a", "5")
		if got := r.take(); !slices.Equal(got, []string{"a 5"}) {
			t.Fatalf("after a quiet interval: %v", got)
		}
		_ = c.Flush()
	})
}

func TestCoalescerFlushSendsWhatWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r recorded
		c := NewCoalescer(r.publish, time.Minute)
		for _, data := range []string{"1", "2"} {
			_ = c.Publish("a", []byte(data))
		}
		_ = c.Publish("b", []byte("x"))
		r.take()
		if err := c.Flush(); err != nil {
			t.Fatal(err)
		}
		if got := r.take(); !slices.Equal(got, []string{"a 2"}) {
			t.Fatalf("flushed: %v", got)
		}
		// Nothing goes out twice once the old interval would have ended.
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := r.take(); got != nil || c.Waiting() != 0 {
			t.Fatalf("after the flush: %v, %d waiting", got, c.Waiting())
		}
	})
}

func TestCoalescerReportsFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		down := errors.New("broker down")
		r := recorded{fail: down}
		var late []string
		c := NewCoalescer(r.publish, time.Second, WithCoalescerErrorHandler(func(channel string, err error) {
			if errors.Is(err, down) {
				late = append(late, channel)
			}
		}))
		// The publish at once fails for its caller.
		if err := c.Publish("a", []byte("1")); !errors.Is(err, down) {
			t.Fatalf("at once: %v", err)
		}
		// One that waits has no caller left: the handler hears of it.
		if err := c.Publish("a", []byte("2")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if !slices.Equal(late, []string{"a"}) {
			t.Fatalf("reported: %v", late)
		}
		if err := c.Publish("", []byte("x")); err == nil {
			t.Error("an empty channel was accepted")
		}
		_ = c.Publish("b", []byte("1"))
		_ = c.Publish("b", []byte("2"))
		if err := c.Flush(); !errors.Is(err, down) {
			t.Errorf("flush: %v", err)
		}
	})
}

func TestCoalescerOptionPanics(t *testing.T) {
	for name, fn := range map[string]func(){
		"publish":  func() { NewCoalescer(nil, time.Second) },
		"interval": func() { NewCoalescer(func(string, []byte) error { return nil }, 0) },
		"handler":  func() { WithCoalescerErrorHandler(nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			fn()
		}()
	}
}

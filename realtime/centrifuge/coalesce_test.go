package centrifuge

import (
	"errors"
	"slices"
	"strconv"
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

func (r *recorded) setFail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fail = err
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
		_ = c.Close()
	})
}

func TestCoalescerCloseSendsWhatWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r recorded
		c := NewCoalescer(r.publish, time.Minute)
		for _, data := range []string{"1", "2"} {
			_ = c.Publish("a", []byte(data))
		}
		_ = c.Publish("b", []byte("x"))
		r.take()
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		if got := r.take(); !slices.Equal(got, []string{"a 2"}) {
			t.Fatalf("closed: %v", got)
		}
		// Nothing goes out twice once the old interval would have ended.
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := r.take(); got != nil || c.Waiting() != 0 {
			t.Fatalf("after the close: %v, %d waiting", got, c.Waiting())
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
		// The publish at once fails for its caller, and for the caller that
		// tries again: the channel stayed quiet.
		for range 2 {
			if err := c.Publish("a", []byte("1")); !errors.Is(err, down) {
				t.Fatalf("at once: %v", err)
			}
		}
		if c.Waiting() != 0 {
			t.Fatalf("%d channels kept after a failed publish", c.Waiting())
		}
		// One that waits has no caller left: the handler hears of it.
		r.setFail(nil)
		sends(t, c, "a", "1", "2")
		r.setFail(down)
		after(&r, time.Second)
		if !slices.Equal(late, []string{"a"}) {
			t.Fatalf("reported: %v", late)
		}
		if err := c.Publish("", []byte("x")); err == nil {
			t.Error("an empty channel was accepted")
		}
		r.setFail(nil)
		sends(t, c, "b", "1", "2")
		r.setFail(down)
		if err := c.Close(); !errors.Is(err, down) {
			t.Errorf("close: %v", err)
		}
	})
}

// A publish that takes long: what comes meanwhile waits for it, the
// interval starts when it has returned, and nothing overtakes it.
func TestCoalescerNeverOvertakesAPublishOnItsWay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var sent []string
		running, most := 0, 0
		c := NewCoalescer(func(_ string, data []byte) error {
			mu.Lock()
			running++
			most = max(most, running)
			mu.Unlock()
			time.Sleep(5 * time.Second) // slower than the interval
			mu.Lock()
			running--
			sent = append(sent, string(data))
			mu.Unlock()
			return nil
		}, time.Second)
		go func() { _ = c.Publish("a", []byte("1")) }()
		synctest.Wait()
		// While the first is on its way, and long past the interval.
		for _, data := range []string{"2", "3", "4"} {
			time.Sleep(time.Second)
			if err := c.Publish("a", []byte(data)); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if !slices.Equal(sent, []string{"1", "4"}) || most != 1 {
			t.Fatalf("sent %v with %d publishes at once, want 1 then the latest, one at a time", sent, most)
		}
		_ = c.Close()
	})
}

// After Close nothing waits any more: a message goes out at once.
func TestCoalescerCloseIsFinal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r recorded
		c := NewCoalescer(r.publish, time.Minute)
		sends(t, c, "a", "1", "2")
		if err := errors.Join(c.Close(), c.Close()); err != nil {
			t.Fatal(err)
		}
		sends(t, c, "a", "3", "4")
		if got := r.take(); !slices.Equal(got, []string{"a 1", "a 2", "a 3", "a 4"}) || c.Waiting() != 0 {
			t.Fatalf("sent %v, %d waiting", got, c.Waiting())
		}
	})
}

// Many goroutines publish while intervals end and the Coalescer closes:
// every channel's last message arrives, last, and no publish of a channel
// runs beside another (run with -race).
func TestCoalescerUnderConcurrentPublishes(t *testing.T) {
	const channels, writers, each = 8, 16, 200
	var mu sync.Mutex
	last := map[string]int{}
	running := map[string]int{}
	overlapped := false
	c := NewCoalescer(func(channel string, data []byte) error {
		mu.Lock()
		running[channel]++
		overlapped = overlapped || running[channel] > 1
		mu.Unlock()
		n, _ := strconv.Atoi(string(data))
		mu.Lock()
		running[channel]--
		last[channel] = n
		mu.Unlock()
		return nil
	}, 50*time.Microsecond)
	// Each channel's messages count up, under a lock of its own, so "the
	// latest" is the highest.
	var locks [channels]sync.Mutex
	var next [channels]int
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for i := range each {
				ch := i % channels
				locks[ch].Lock()
				next[ch]++
				err := c.Publish("c"+strconv.Itoa(ch), []byte(strconv.Itoa(next[ch])))
				locks[ch].Unlock()
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if overlapped {
		t.Error("two publishes of one channel ran at once")
	}
	for ch := range channels {
		if got := last["c"+strconv.Itoa(ch)]; got != next[ch] {
			t.Errorf("channel %d ended at %d, want its last message %d", ch, got, next[ch])
		}
	}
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

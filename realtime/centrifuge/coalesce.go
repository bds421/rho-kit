package centrifuge

import (
	"errors"
	"sync"
	"time"
)

// Coalescer publishes at most one message per channel and interval, the
// latest one: for a channel whose subscribers only need to know how
// things stand now, such as a counter or a position, when changes come
// faster than anyone needs to hear of them.
//
// The first message for a quiet channel goes out at once. One that comes
// within the interval after a publish waits for the interval's end and
// is replaced by any later one; what goes out then is the latest. So a
// burst of N messages costs one publish at once and one at the end of
// each interval while it lasts, and the last message is always sent.
//
// A waiting message lives in this process only. If the process ends
// before the interval does, it is lost: use a Coalescer for hints that a
// later message or a read of the source repairs, and call [Coalescer.Flush]
// on shutdown. Several replicas each coalesce what they publish, so a
// channel gets at most one message per interval and replica.
type Coalescer struct {
	publish  func(channel string, data []byte) error
	interval time.Duration
	onError  func(channel string, err error)

	mu       sync.Mutex
	channels map[string]*coalesced
}

// coalesced is a channel that published within the last interval: the
// message that waits for its end, if any, and the timer that ends it.
type coalesced struct {
	waiting []byte
	timer   *time.Timer
}

// CoalescerOption configures [NewCoalescer].
type CoalescerOption func(*Coalescer)

// WithCoalescerErrorHandler reports a publish that failed at the end of
// an interval, when no caller is left to return it to. The message is
// dropped; a later one for the channel is published as usual. The handler
// must be safe for concurrent use.
func WithCoalescerErrorHandler(fn func(channel string, err error)) CoalescerOption {
	if fn == nil {
		panic("realtime/centrifuge: WithCoalescerErrorHandler requires a non-nil handler")
	}
	return func(c *Coalescer) { c.onError = fn }
}

// NewCoalescer coalesces what publish sends, per channel, to one message
// per interval. publish is typically a [Node]'s Publish; it must be safe
// for concurrent use.
func NewCoalescer(publish func(channel string, data []byte) error, interval time.Duration, opts ...CoalescerOption) *Coalescer {
	if publish == nil {
		panic("realtime/centrifuge: NewCoalescer requires a non-nil publish function")
	}
	if interval <= 0 {
		panic("realtime/centrifuge: NewCoalescer requires a positive interval")
	}
	c := &Coalescer{publish: publish, interval: interval, channels: map[string]*coalesced{}, onError: func(string, error) {}}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Publish sends data on channel now when the channel was quiet for an
// interval, and returns that publish's error. Otherwise data waits for
// the end of the running interval, in place of what waited before, and
// Publish returns nil: it will be sent, or replaced by a later message.
// data is not copied and must not be changed afterwards.
func (c *Coalescer) Publish(channel string, data []byte) error {
	if channel == "" {
		return errors.New("realtime/centrifuge: Coalescer.Publish requires a non-empty channel")
	}
	c.mu.Lock()
	if state, busy := c.channels[channel]; busy {
		state.waiting = data
		c.mu.Unlock()
		return nil
	}
	state := &coalesced{}
	state.timer = time.AfterFunc(c.interval, func() { c.elapsed(channel, state) })
	c.channels[channel] = state
	c.mu.Unlock()
	return c.publish(channel, data)
}

// elapsed ends a channel's interval: it sends what waited and starts the
// next interval, or forgets a channel nothing waited for.
func (c *Coalescer) elapsed(channel string, state *coalesced) {
	c.mu.Lock()
	if c.channels[channel] != state {
		c.mu.Unlock()
		return // flushed meanwhile
	}
	data := state.waiting
	if data == nil {
		delete(c.channels, channel)
		c.mu.Unlock()
		return
	}
	state.waiting = nil
	state.timer = time.AfterFunc(c.interval, func() { c.elapsed(channel, state) })
	c.mu.Unlock()
	if err := c.publish(channel, data); err != nil {
		c.onError(channel, err)
	}
}

// Flush sends every waiting message now and forgets every channel, so
// the next message for any of them goes out at once. Call it before the
// process ends. It returns the joined errors of the publishes that
// failed.
func (c *Coalescer) Flush() error {
	c.mu.Lock()
	channels := c.channels
	c.channels = map[string]*coalesced{}
	c.mu.Unlock()
	var errs []error
	for channel, state := range channels {
		state.timer.Stop()
		if state.waiting != nil {
			if err := c.publish(channel, state.waiting); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Waiting reports how many channels are within an interval, for a gauge.
func (c *Coalescer) Waiting() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.channels)
}

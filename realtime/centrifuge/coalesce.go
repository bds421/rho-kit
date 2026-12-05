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
// Publishes of one channel never overlap and never overtake each other:
// while one is on its way, what comes waits, and the interval starts when
// it has returned. So a slow broker stretches the interval instead of
// letting a newer message arrive before an older one.
//
// A waiting message lives in this process only. If the process ends
// before the interval does, it is lost: use a Coalescer for hints that a
// later message or a read of the source repairs, and call [Coalescer.Close]
// on shutdown. Several replicas each coalesce what they publish, so a
// channel gets at most one message per interval and replica.
type Coalescer struct {
	publish  func(channel string, data []byte) error
	interval time.Duration
	onError  func(channel string, err error)

	mu       sync.Mutex
	closed   bool
	channels map[string]*coalesced
}

// coalesced is a channel that published within the last interval: the
// message that waits, if any; whether a publish is on its way, and idle,
// which closes when it has returned; and the timer that ends the interval
// once it has.
type coalesced struct {
	waiting    []byte
	publishing bool
	idle       chan struct{}
	timer      *time.Timer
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
// interval, and returns that publish's error; the channel is then quiet
// still, so a caller that tries again publishes at once. Otherwise data
// waits for the end of the running interval, in place of what waited
// before, and Publish returns nil: it will be sent, or replaced by a
// later message. After [Coalescer.Close] every message goes out at once.
// data is not copied and must not be changed afterwards.
func (c *Coalescer) Publish(channel string, data []byte) error {
	if channel == "" {
		return errors.New("realtime/centrifuge: Coalescer.Publish requires a non-empty channel")
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return c.publish(channel, data)
	}
	if state, busy := c.channels[channel]; busy {
		state.waiting = data
		c.mu.Unlock()
		return nil
	}
	state := &coalesced{publishing: true, idle: make(chan struct{})}
	c.channels[channel] = state
	c.mu.Unlock()
	err := c.publish(channel, data)
	c.returned(channel, state, err == nil)
	return err
}

// returned ends a publish of a channel: the interval starts now, at whose
// end what waits is sent. A publish that failed with nothing waiting
// leaves the channel quiet. After Close nothing is started: Close sends
// what waits.
func (c *Coalescer) returned(channel string, state *coalesced, sent bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state.publishing = false
	close(state.idle)
	if c.channels[channel] != state {
		return // closed meanwhile
	}
	if !sent && state.waiting == nil {
		delete(c.channels, channel)
		return
	}
	state.timer = time.AfterFunc(c.interval, func() { c.elapsed(channel, state) })
}

// elapsed ends a channel's interval: it sends what waited, after which
// the next interval starts, or forgets a channel nothing waited for.
func (c *Coalescer) elapsed(channel string, state *coalesced) {
	c.mu.Lock()
	if c.channels[channel] != state {
		c.mu.Unlock()
		return // closed meanwhile
	}
	data := state.waiting
	if data == nil {
		delete(c.channels, channel)
		c.mu.Unlock()
		return
	}
	state.waiting, state.publishing, state.idle = nil, true, make(chan struct{})
	c.mu.Unlock()
	err := c.publish(channel, data)
	if err != nil {
		c.onError(channel, err)
	}
	// The interval goes on either way: a broker that fails is not asked
	// again before it ends.
	c.returned(channel, state, true)
}

// Close sends every waiting message now, each after the publish of its
// channel that is on its way has returned, and ends the coalescing: from
// then on Publish sends every message at once. Call it before the process
// ends. It returns the joined errors of the publishes that failed, and
// may be called again.
func (c *Coalescer) Close() error {
	c.mu.Lock()
	c.closed = true
	channels := c.channels
	c.channels = map[string]*coalesced{}
	c.mu.Unlock()
	var errs []error
	for channel, state := range channels {
		c.mu.Lock()
		if state.timer != nil {
			state.timer.Stop()
		}
		idle := state.idle
		c.mu.Unlock()
		<-idle // closed already unless a publish is on its way
		c.mu.Lock()
		data := state.waiting
		state.waiting = nil
		c.mu.Unlock()
		if data != nil {
			if err := c.publish(channel, data); err != nil {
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

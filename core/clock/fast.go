package clock

import (
	"sync/atomic"
	"time"

	mclock "github.com/bds421/rho-mclock"
)

// fastEvery is how often a Fast clock re-reads the system clock.
const fastEvery = time.Second

var (
	fastWall  = mclock.NewWall(time.Unix(0, 0), fastEvery)
	fastFloor atomic.Int64
)

// Fast returns the wall clock read through the CPU's counter
// (rho-mclock's Wall, the system clock re-read every second), for a time
// taken per line or per request where the system clock is slow to read
// (HPET: about 2 µs a read). It stays within a few microseconds of
// time.Now and follows a correction of the system clock within a second,
// at microsecond resolution, and never goes back: a reading is at least
// every reading any goroutine took before it, so a correction backwards
// holds it still until the system clock passes it. Its times carry no
// monotonic reading. Where the counter is no fast path (another
// platform, MCLOCK_FALLBACK=1) it reads the system clock each call.
func Fast() Func { return fastNow }

func fastNow() time.Time {
	us := fastWall.NowMicro()
	for {
		floor := fastFloor.Load()
		if us <= floor {
			return time.UnixMicro(floor)
		}
		if fastFloor.CompareAndSwap(floor, us) {
			return time.UnixMicro(us)
		}
	}
}

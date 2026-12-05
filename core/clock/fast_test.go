package clock_test

import (
	"sync"
	"testing"
	"time"

	"github.com/bds421/rho-kit/core/v2/clock"
)

func TestFast_FollowsTheSystemClock(t *testing.T) {
	now := clock.Fast()
	for range 100 {
		before := time.Now().Truncate(time.Microsecond)
		got := now()
		after := time.Now()
		if got.Before(before.Add(-50*time.Microsecond)) || got.After(after.Add(50*time.Microsecond)) {
			t.Fatalf("Fast() = %v outside [%v, %v] by more than 50µs", got, before, after)
		}
	}
}

func TestFast_NeverGoesBackAcrossGoroutines(t *testing.T) {
	now := clock.Fast()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			prev := now()
			for range 100000 {
				got := now()
				if got.Before(prev) {
					t.Errorf("Fast() went back from %v to %v", prev, got)
					return
				}
				prev = got
			}
		})
	}
	wg.Wait()
}

func BenchmarkFast(b *testing.B) {
	now := clock.Fast()
	for b.Loop() {
		_ = now()
	}
}

func BenchmarkTimeNow(b *testing.B) {
	for b.Loop() {
		_ = time.Now()
	}
}

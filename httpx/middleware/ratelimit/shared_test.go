package ratelimit

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	limiter "github.com/bds421/rho-kit/data/v2/ratelimit"
)

// sharedFake is a shared limiter that counts per key across every limiter
// it backs, or fails while down.
type sharedFake struct {
	mu    sync.Mutex
	limit int
	seen  map[string]int
	down  bool
}

func newSharedFake(limit int) *sharedFake { return &sharedFake{limit: limit, seen: map[string]int{}} }

func (f *sharedFake) Allow(_ context.Context, key string) (bool, time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return false, 0, errors.New("redis: connection refused")
	}
	f.seen[key]++
	if f.seen[key] > f.limit {
		return false, time.Second, nil
	}
	return true, 0, nil
}

func (f *sharedFake) setDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// Two instances sharing one limiter admit the limit together, not each.
func TestSharedLimitHoldsAcrossInstances(t *testing.T) {
	shared := newSharedFake(3)
	ctx := context.Background()
	for _, allow := range []func(context.Context, string) (bool, time.Duration, error){
		NewLimiter(3, time.Minute, WithShared(shared)).Allow,
		NewKeyedLimiter(3, time.Minute, WithKeyedShared(shared)).Allow,
	} {
		shared.seen = map[string]int{}
		other := NewKeyedLimiter(3, time.Minute, WithKeyedShared(shared))
		for i := range 3 {
			a := allow
			if i%2 == 1 {
				a = other.Allow
			}
			if ok, _, err := a(ctx, "203.0.113.7"); !ok || err != nil {
				t.Fatalf("request %d: allowed %v, %v", i+1, ok, err)
			}
		}
		ok, retryAfter, err := allow(ctx, "203.0.113.7")
		if ok || err != nil || retryAfter <= 0 {
			t.Errorf("fourth request across instances: allowed %v, retry %v, %v; want refused", ok, retryAfter, err)
		}
	}
}

// While the shared limiter fails each instance counts alone, and an
// invalid key never reaches it.
func TestSharedLimitFallsBackToMemory(t *testing.T) {
	shared := newSharedFake(100)
	shared.setDown(true)
	ctx := context.Background()
	keyed := NewKeyedLimiter(2, time.Minute, WithKeyedShared(shared))
	ip := NewLimiter(2, time.Minute, WithShared(shared))
	for _, allow := range []func(context.Context, string) (bool, time.Duration, error){keyed.Allow, ip.Allow} {
		for i := range 2 {
			if ok, _, err := allow(ctx, "198.51.100.1"); !ok || err != nil {
				t.Fatalf("request %d while shared is down: allowed %v, %v", i+1, ok, err)
			}
		}
		if ok, _, err := allow(ctx, "198.51.100.1"); ok || err != nil {
			t.Errorf("third request while shared is down: allowed %v, %v; want the memory's refusal", ok, err)
		}
	}
	if _, _, err := keyed.Allow(ctx, ""); !errors.Is(err, limiter.ErrInvalidKey) {
		t.Errorf("empty key: %v, want ErrInvalidKey", err)
	}
	if _, _, err := keyed.AllowN(ctx, "k", 1); !errors.Is(err, ErrSharedCount) {
		t.Errorf("AllowN on a shared limiter: %v, want ErrSharedCount", err)
	}
}

func TestWithSharedRefusesNil(t *testing.T) {
	for name, build := range map[string]func(){
		"WithShared":      func() { WithShared(nil) },
		"WithKeyedShared": func() { WithKeyedShared(nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s(nil) did not panic", name)
				}
			}()
			build()
		}()
	}
}

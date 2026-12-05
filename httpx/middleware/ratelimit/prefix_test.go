package ratelimit

import (
	"errors"
	"testing"
	"time"

	limiter "github.com/bds421/rho-kit/data/v2/ratelimit"
)

func TestLimiterCountsAnIPv6ClientByIts64(t *testing.T) {
	rl := NewLimiter(1, time.Minute)
	if allowed, _, _ := rl.Allow(t.Context(), "2001:db8:1:2::1"); !allowed {
		t.Fatal("the first request of the /64 was refused")
	}
	if allowed, _, _ := rl.Allow(t.Context(), "2001:db8:1:2:ffff::9"); allowed {
		t.Error("another address of the same /64 got a fresh allowance")
	}
	if allowed, _, _ := rl.Allow(t.Context(), "2001:db8:1:3::1"); !allowed {
		t.Error("another /64 shared the allowance")
	}
}

func TestLimiterCountsAnIPv4MappedAddressAsItsIPv4Address(t *testing.T) {
	rl := NewLimiter(1, time.Minute)
	if allowed, _, _ := rl.Allow(t.Context(), "192.0.2.7"); !allowed {
		t.Fatal("the first request was refused")
	}
	if allowed, _, _ := rl.Allow(t.Context(), "::ffff:192.0.2.7"); allowed {
		t.Error("the IPv4-mapped form got a fresh allowance")
	}
	if allowed, _, _ := rl.Allow(t.Context(), "192.0.2.8"); !allowed {
		t.Error("the next IPv4 address shared the allowance")
	}
}

func TestWithIPv6PrefixSetsTheLength(t *testing.T) {
	rl := NewLimiter(1, time.Minute, WithIPv6Prefix(128))
	if allowed, _, _ := rl.Allow(t.Context(), "2001:db8:1:2::1"); !allowed {
		t.Fatal("the first request was refused")
	}
	if allowed, _, _ := rl.Allow(t.Context(), "2001:db8:1:2::2"); !allowed {
		t.Error("with /128 a second address of the /64 shared the allowance")
	}
}

func TestWithIPv6PrefixRefusesAnOutOfRangeLength(t *testing.T) {
	for _, bits := range []int{0, 129} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("WithIPv6Prefix(%d) did not panic", bits)
				}
			}()
			WithIPv6Prefix(bits)
		}()
	}
}

func TestLimiterRefusesAKeyThatIsNoAddress(t *testing.T) {
	rl := NewLimiter(1, time.Minute)
	if _, _, err := rl.Allow(t.Context(), "client-a"); !errors.Is(err, limiter.ErrInvalidKey) {
		t.Errorf("Allow(not an address) = %v, want ErrInvalidKey", err)
	}
}

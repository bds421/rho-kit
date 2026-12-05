package budget_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bds421/rho-kit/data/v2/budget"
	"github.com/bds421/rho-kit/data/v2/budget/memory"
)

// switchable is a shared budget that fails while err is set.
type switchable struct {
	*memory.Budget
	err error
}

func (s *switchable) Consume(ctx context.Context, key string, amount int64) (bool, int64, time.Duration, error) {
	if s.err != nil {
		return false, 0, 0, s.err
	}
	return s.Budget.Consume(ctx, key, amount)
}

func (s *switchable) Peek(ctx context.Context, key string) (int64, error) {
	if s.err != nil {
		return 0, s.err
	}
	return s.Budget.Peek(ctx, key)
}

func newFallback(t *testing.T, log *bytes.Buffer) (*budget.Fallback, *switchable, *memory.Budget) {
	t.Helper()
	shared := &switchable{Budget: memory.New(3, time.Minute, memory.WithoutSweeper())}
	local := memory.New(3, time.Minute, memory.WithoutSweeper())
	return &budget.Fallback{Shared: shared, Local: local, Logger: slog.New(slog.NewTextHandler(log, nil))}, shared, local
}

func remaining(t *testing.T, b budget.Budget) int64 {
	t.Helper()
	r, err := b.Peek(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestFallbackChargesLocallyOnlyWhileTheSharedBudgetFails(t *testing.T) {
	var log bytes.Buffer
	f, shared, local := newFallback(t, &log)
	shared.err = errors.New("refused")
	var charges []budget.Charge
	for range 2 {
		c, err := f.Charge(t.Context(), "tenant-a", 1)
		if err != nil || !c.Allowed {
			t.Fatalf("a failure did not fall back: %+v %v", c, err)
		}
		charges = append(charges, c)
	}
	if remaining(t, local) != 1 || strings.Count(log.String(), "counts alone") != 1 {
		t.Fatalf("the outage was not counted locally and logged once: local %d, log %q", remaining(t, local), log.String())
	}
	if r, err := f.Peek(t.Context(), "tenant-a"); err != nil || r != 1 {
		t.Fatalf("Peek during the outage: %d %v", r, err)
	}

	shared.err = nil
	c, err := f.Charge(t.Context(), "tenant-a", 1)
	if err != nil || !c.Allowed || remaining(t, shared.Budget) != 2 || remaining(t, local) != 1 {
		t.Fatalf("a working shared budget was not charged alone: %+v %v", c, err)
	}
	if strings.Count(log.String(), "reachable again") != 1 {
		t.Fatalf("the recovery was not logged once: %q", log.String())
	}
	if _, err := charges[0].Refund(t.Context(), 1); err != nil || remaining(t, local) != 2 || remaining(t, shared.Budget) != 2 {
		t.Fatalf("a refund did not reach the budget its charge took: %v local %d shared %d", err, remaining(t, local), remaining(t, shared.Budget))
	}
	if _, err := c.Refund(t.Context(), 1); err != nil || remaining(t, shared.Budget) != 3 || remaining(t, local) != 2 {
		t.Fatalf("a shared refund: %v local %d shared %d", err, remaining(t, local), remaining(t, shared.Budget))
	}
}

func TestFallbackDoesNotFallBackForTheCallerOrTheArguments(t *testing.T) {
	var log bytes.Buffer
	f, shared, local := newFallback(t, &log)
	shared.err = errors.New("refused")
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.Charge(gone, "tenant-a", 1); !errors.Is(err, context.Canceled) || remaining(t, local) != 3 {
		t.Fatalf("a gone caller was charged locally: %v", err)
	}
	shared.err = budget.ErrInvalidKey
	if _, err := f.Charge(t.Context(), "tenant-a", 1); !errors.Is(err, budget.ErrInvalidKey) || remaining(t, local) != 3 {
		t.Fatalf("an invalid key was charged locally: %v", err)
	}
	if log.Len() != 0 {
		t.Fatalf("logged an outage: %q", log.String())
	}
	f.Local = nil
	shared.err = errors.New("refused")
	if _, err := f.Charge(t.Context(), "tenant-a", 1); err == nil {
		t.Fatal("without a local budget the shared error was dropped")
	}
}

func TestAChargeOverTheCapRefundsNothing(t *testing.T) {
	var log bytes.Buffer
	f, shared, _ := newFallback(t, &log)
	if c, err := f.Charge(t.Context(), "tenant-a", 4); err != nil || c.Allowed {
		t.Fatalf("over the cap: %+v %v", c, err)
	} else if _, err := c.Refund(t.Context(), 4); err != nil || remaining(t, shared.Budget) != 3 {
		t.Fatalf("a refused charge was refunded: %v %d", err, remaining(t, shared.Budget))
	}
	if _, ok, err := budget.Refund(t.Context(), f, "tenant-a", 1, time.Now()); ok || err != nil {
		t.Fatalf("Fallback refunded without its charge: %v %v", ok, err)
	}
}

func TestAChargeIsRefundedOnceAndAtMostWhatItTook(t *testing.T) {
	var log bytes.Buffer
	f, shared, _ := newFallback(t, &log)
	c, err := f.Charge(t.Context(), "tenant-a", 2)
	if err != nil || !c.Allowed || remaining(t, shared.Budget) != 1 {
		t.Fatalf("charge: %+v %v", c, err)
	}
	if _, err := c.Refund(t.Context(), -1); !errors.Is(err, budget.ErrInvalidAmount) {
		t.Fatalf("a negative refund: %v", err)
	}
	if _, err := f.Charge(t.Context(), "tenant-a", 1); err != nil || remaining(t, shared.Budget) != 0 {
		t.Fatalf("a second charge: %v", err)
	}
	if _, err := c.Refund(t.Context(), 5); err != nil || remaining(t, shared.Budget) != 2 {
		t.Fatalf("a refund over the charge credited more than it took: %v %d", err, remaining(t, shared.Budget))
	}
	copied := c
	if _, err := copied.Refund(t.Context(), 1); !errors.Is(err, budget.ErrRefunded) || remaining(t, shared.Budget) != 2 {
		t.Fatalf("a second refund: %v %d", err, remaining(t, shared.Budget))
	}
}

func TestConcurrentRefundsOfOneChargeCreditOnce(t *testing.T) {
	var log bytes.Buffer
	f, shared, _ := newFallback(t, &log)
	c, err := f.Charge(t.Context(), "tenant-a", 1)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var credited atomic.Int32
	for range 8 {
		wg.Go(func() {
			if _, err := c.Refund(t.Context(), 1); err == nil {
				credited.Add(1)
			}
		})
	}
	wg.Wait()
	if credited.Load() != 1 || remaining(t, shared.Budget) != 3 {
		t.Fatalf("%d refunds credited, remaining %d", credited.Load(), remaining(t, shared.Budget))
	}
}

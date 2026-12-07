package inflight

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/bds421/rho-kit/resilience/v2/bulkhead"
)

func testLimiter(prefetch, budget int64) *limiter {
	return &limiter{config: config{prefetch: prefetch, budget: budget}}
}

// A body that announces a large length but sends little costs what it
// sent, not what it announced, and holds that much of the budget.
func TestPrefetchGrowsAsBytesArrive(t *testing.T) {
	const announced = 64 << 20
	l := testLimiter(announced, 1<<30)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("tiny"))
	req.ContentLength = announced
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	held, ok := l.read(req)
	runtime.ReadMemStats(&after)
	if grown := after.TotalAlloc - before.TotalAlloc; grown > 1<<20 {
		t.Errorf("prefetch allocated %d bytes for a 4-byte body announced as %d", grown, announced)
	}
	if !ok || held != initialPrefetch || l.reserved.Load() != initialPrefetch {
		t.Errorf("ok %v, held %d, reserved %d", ok, held, l.reserved.Load())
	}
	got, err := io.ReadAll(req.Body)
	if err != nil || string(got) != "tiny" {
		t.Errorf("body %q, %v", got, err)
	}
}

// A request that finds the budget spent is refused, and what it reserved
// before is reported, to be given back.
func TestPrefetchRefusedPastTheBudget(t *testing.T) {
	l := testLimiter(64<<10, 6<<10)
	held, ok := l.read(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", 10<<10))))
	if ok || held != initialPrefetch {
		t.Errorf("ok %v, held %d; want refused after the first %d bytes", ok, held, initialPrefetch)
	}
	l.reserved.Add(-held)
	if _, ok := l.read(httptest.NewRequest(http.MethodPost, "/", strings.NewReader("small"))); !ok {
		t.Error("a small body within the budget is refused")
	}
}

// When more of a body follows than the prefetch, and no body deadline
// bounds how slowly it may come, the request is refused: it fails closed.
func TestPrefetchFailsClosedWithoutABodyDeadline(t *testing.T) {
	l := testLimiter(1<<10, 1<<20)
	if _, ok := l.read(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", 2<<10)))); ok {
		t.Error("a body beyond the prefetch without a deadline is admitted")
	}
	if _, ok := l.read(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", 1<<9)))); !ok {
		t.Error("a body within the prefetch is refused")
	}
}

// A request gives its share of the budget back once its handler is done,
// refused or not.
func TestServeGivesTheBudgetBack(t *testing.T) {
	l := testLimiter(64<<10, 1<<20)
	l.slots, l.retryAfter, l.writeError = bulkhead.New("api", 1), "1", defaultWriteError
	l.serve(http.NotFoundHandler(), httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body")))
	hold, err := l.slots.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	l.serve(http.NotFoundHandler(), rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body")))
	hold()
	if rec.Code != http.StatusServiceUnavailable || l.reserved.Load() != 0 {
		t.Errorf("status %d, %d bytes still reserved", rec.Code, l.reserved.Load())
	}
}

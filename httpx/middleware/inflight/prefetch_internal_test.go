package inflight

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bds421/rho-kit/httpx/v2/middleware/stack"
)

// A body that announces a large length but sends little costs what it
// sent, not what it announced, and holds only that of the budget.
func TestReadChargesOnlyWhatArrived(t *testing.T) {
	const announced = 64 << 20
	l := &limiter{config: config{maxBody: announced, budget: 1 << 30}}
	var held int64
	var grown uint64
	h := stack.Default(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), slog.New(slog.DiscardHandler),
		stack.WithoutMetrics(), stack.WithoutTimeout(), stack.WithBodyDeadline(time.Minute, 1),
		stack.WithInner(func(http.Handler) http.Handler {
			return http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				held, _ = l.read(r)
				runtime.ReadMemStats(&after)
				grown = after.TotalAlloc - before.TotalAlloc
			})
		}))
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("tiny"))
	req.ContentLength = announced
	h.ServeHTTP(httptest.NewRecorder(), req)
	if grown > 1<<20 {
		t.Errorf("read allocated %d bytes for a 4-byte body announced as %d", grown, announced)
	}
	if held != 4 || l.reserved.Load() != 4 {
		t.Errorf("held %d, reserved %d; want the 4 bytes that came", held, l.reserved.Load())
	}
}

package stack

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bds421/rho-kit/resilience/v2/bulkhead"
)

func TestInFlightLimitCountsOnlyOrdinaryRequests(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	slots := bulkhead.New("api", 1)
	hold, err := slots.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			w.WriteHeader(http.StatusSwitchingProtocols)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	route := StreamingRoute{Pattern: "GET /files/{id}", Timeout: time.Minute, Idle: time.Second}

	for _, tc := range []struct {
		name string
		opts []Option
	}{
		{"with the buffering timeout", nil},
		{"without it", []Option{WithoutTimeout()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := append([]Option{WithoutMetrics(), WithInFlightLimit(slots), WithWebSocketPaths("/ws"),
				WithStaticPaths("/assets/"), WithStreamingRoutes(route)}, tc.opts...)
			h := Default(ok, logger, opts...)
			cases := []struct {
				name string
				req  *http.Request
				want int
			}{
				{"ordinary request", httptest.NewRequest(http.MethodGet, "/api/orders", nil), http.StatusServiceUnavailable},
				{"upgrade on another path", upgrade("/api/orders"), http.StatusServiceUnavailable},
				{"WebSocket upgrade", upgrade("/ws"), http.StatusSwitchingProtocols},
				{"streaming route", httptest.NewRequest(http.MethodGet, "/files/1", nil), http.StatusOK},
				{"static read", httptest.NewRequest(http.MethodGet, "/assets/app.js", nil), http.StatusOK},
			}
			for _, c := range cases {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, c.req)
				if rec.Code != c.want {
					t.Errorf("%s: status %d, want %d", c.name, rec.Code, c.want)
				}
				if c.want == http.StatusServiceUnavailable && rec.Header().Get("Retry-After") != "1" {
					t.Errorf("%s: Retry-After %q, want 1", c.name, rec.Header().Get("Retry-After"))
				}
			}
		})
	}
}

func TestInFlightLimitWithoutOtherOptionsLimits(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	slots := bulkhead.New("api", 1)
	inside := -1
	h := Default(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		inside = slots.InFlight()
		w.WriteHeader(http.StatusOK)
	}), logger, WithoutMetrics(), WithoutTimeout(), WithInFlightLimit(slots))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || inside != 1 || slots.InFlight() != 0 {
		t.Fatalf("status %d, in flight inside %d and after %d; want 200, 1, 0", rec.Code, inside, slots.InFlight())
	}
}

func TestInFlightWaitMustBeShorterThanTheTimeout(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	slots := bulkhead.New("api", 1, bulkhead.WithMaxQueueWait(time.Second), bulkhead.WithMaxQueue(1))
	defer func() {
		if recover() == nil {
			t.Fatal("a wait as long as the timeout must panic")
		}
	}()
	Default(http.NotFoundHandler(), logger, WithTimeout(time.Second), WithInFlightLimit(slots))
}

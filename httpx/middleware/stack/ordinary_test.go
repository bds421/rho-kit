package stack

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestOnlyOrdinaryRequestsAreMarked(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var marked bool
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		marked = IsOrdinary(r)
		w.WriteHeader(http.StatusNoContent)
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
			stacked := Default(h, logger, append([]Option{WithoutMetrics(), WithWebSocketPaths("/ws"),
				WithStaticPaths("/assets/"), WithStreamingRoutes(route)}, tc.opts...)...)
			for _, c := range []struct {
				name string
				req  *http.Request
				want bool
			}{
				{"ordinary request", httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader("{}")), true},
				{"upgrade on another path", upgrade("/api/orders"), true},
				{"WebSocket upgrade", upgrade("/ws"), false},
				{"streaming route", httptest.NewRequest(http.MethodGet, "/files/1", nil), false},
				{"static read", httptest.NewRequest(http.MethodGet, "/assets/app.js", nil), false},
			} {
				marked = !c.want
				stacked.ServeHTTP(httptest.NewRecorder(), c.req)
				if marked != c.want {
					t.Errorf("%s: ordinary %v, want %v", c.name, marked, c.want)
				}
			}
		})
	}
	if IsOrdinary(httptest.NewRequest(http.MethodGet, "/", nil)) {
		t.Error("a request outside the stack is ordinary")
	}
}

// A body that stops arriving is cut off after the idle time, though the
// server's read timeout is far away.
func TestBodyDeadlineCutsOffATricklingBody(t *testing.T) {
	readErr := make(chan error, 1)
	url := streamingServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		readErr <- err
		w.WriteHeader(http.StatusBadRequest)
	}), 15*time.Second, WithBodyDeadline(100*time.Millisecond, 0))

	stall := make(chan time.Time)
	t.Cleanup(func() { close(stall) })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/api/orders", &pausedBody{half: []byte("half"), pause: stall})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	if err := <-readErr; !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read error %v, want a deadline", err)
	}
}

// The deadline is armed only while a read waits: once the body is read,
// it is back at the request's end, so a handler that keeps working is not
// cut off.
func TestBodyDeadlineIsArmedOnlyWhileReading(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := Default(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}), logger, WithoutMetrics(), WithTimeout(time.Minute), WithBodyDeadline(time.Second, 1<<10))
	rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader("body")))
	if len(rec.read) < 2 {
		t.Fatalf("read deadlines %v, want armed and disarmed", rec.read)
	}
	if armed := time.Until(rec.read[0]); armed <= 0 || armed > time.Second {
		t.Errorf("armed for %v, want within idle", armed)
	}
	if last := time.Until(rec.read[len(rec.read)-1]); last < 50*time.Second {
		t.Errorf("deadline after the body in %v, want the request's minute", last)
	}
}

func TestWithBodyDeadlineRejectsInvalidSettings(t *testing.T) {
	for _, f := range []func(){
		func() { WithBodyDeadline(0, 0) },
		func() { WithBodyDeadline(time.Second, -1) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("no panic")
				}
			}()
			f()
		}()
	}
}

func TestResolveAppliesTheOptionsToTheDefaults(t *testing.T) {
	if cfg := Resolve(); cfg.Timeout != 30*time.Second || !cfg.EnableTimeout {
		t.Errorf("defaults %v, %v", cfg.Timeout, cfg.EnableTimeout)
	}
	if cfg := Resolve(WithTimeout(time.Second), WithoutTimeout()); cfg.Timeout != time.Second || cfg.EnableTimeout {
		t.Errorf("options %v, %v", cfg.Timeout, cfg.EnableTimeout)
	}
}

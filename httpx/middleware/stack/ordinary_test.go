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
// cut off; after the handler, what net/http still reads waits at most idle.
func TestBodyDeadlineIsArmedOnlyWhileReading(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := Default(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}), logger, WithoutMetrics(), WithTimeout(time.Minute), WithBodyDeadline(time.Second, 1<<10))
	rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader("body")))
	if len(rec.read) < 3 {
		t.Fatalf("read deadlines %v, want armed, disarmed and the tail", rec.read)
	}
	if armed := time.Until(rec.read[0]); armed <= 0 || armed > time.Second {
		t.Errorf("armed for %v, want within idle", armed)
	}
	if disarmed := time.Until(rec.read[len(rec.read)-2]); disarmed < 50*time.Second {
		t.Errorf("deadline after the body in %v, want the request's minute", disarmed)
	}
	if tail := time.Until(rec.read[len(rec.read)-1]); tail <= 0 || tail > time.Second {
		t.Errorf("deadline after the handler in %v, want within idle", tail)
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

// The body budget never outlasts the server's ReadTimeout, which bounded
// the body before, nor a finite default when no timeout is set at all.
func TestBodyBudgetHasAFiniteEnd(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range []struct {
		name   string
		server *http.Server
		opts   []Option
		within time.Duration
	}{
		{"the server's read timeout below the request timeout", &http.Server{ReadTimeout: 2 * time.Second}, []Option{WithTimeout(time.Minute)}, 2 * time.Second},
		{"the server's read timeout without a request timeout", &http.Server{ReadTimeout: 2 * time.Second}, []Option{WithoutTimeout()}, 2 * time.Second},
		{"no timeout at all", &http.Server{}, []Option{WithoutTimeout()}, defaultBodyEnd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := Default(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusNoContent)
			}), logger, append([]Option{WithoutMetrics(), WithBodyDeadline(time.Second, 0)}, tc.opts...)...)
			rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			req := httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader("body"))
			req = req.WithContext(context.WithValue(req.Context(), http.ServerContextKey, tc.server))
			h.ServeHTTP(rec, req)
			if len(rec.read) == 0 {
				t.Fatal("no read deadline")
			}
			for _, d := range rec.read {
				if left := time.Until(d); left > tc.within {
					t.Errorf("a read deadline in %v, want within %v", left, tc.within)
				}
			}
		})
	}
}

// Bytes read before a restart earn the rest no time at the minimum rate,
// and the restart finds the deadline though the body was wrapped since.
func TestRestartBodyDeadlineThroughAWrappedBody(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var restarted bool
	var moved int64
	h := Default(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<10) // a wrapper in between
		if _, err := io.ReadFull(r.Body, make([]byte, 3)); err != nil {
			t.Error(err)
		}
		restarted = RestartBodyDeadline(r)
		moved = r.Context().Value(budgetKey{}).(*budgetBody).budget.moved
		w.WriteHeader(http.StatusNoContent)
	}), logger, WithoutMetrics(), WithBodyDeadline(time.Second, 1))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader("abcdef")))
	if !restarted || moved != 0 {
		t.Errorf("restarted %v, moved %d after the restart", restarted, moved)
	}
	if RestartBodyDeadline(httptest.NewRequest(http.MethodPost, "/", strings.NewReader("x"))) {
		t.Error("a request without a body deadline reports one")
	}
}

// A handler the timeout left behind cannot read on, so it cannot set the
// read deadline of the connection's next request.
func TestBodyIsNotReadAfterTheHandler(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var kept io.Reader
	h := Default(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kept = r.Body
		w.WriteHeader(http.StatusNoContent)
	}), logger, WithoutMetrics(), WithoutTimeout(), WithBodyDeadline(time.Second, 1))
	rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader("body")))
	set := len(rec.read)
	if _, err := kept.Read(make([]byte, 4)); !errors.Is(err, http.ErrBodyReadAfterClose) {
		t.Errorf("late read: %v", err)
	}
	if len(rec.read) != set {
		t.Errorf("a late read set a deadline")
	}
}

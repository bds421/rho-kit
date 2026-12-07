package http

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/app/v2"
	"github.com/bds421/rho-kit/httpx/v2/middleware/stack"
	"github.com/bds421/rho-kit/resilience/v2/bulkhead"
)

// inFlightServer serves handler as the Builder does: the module's phased
// middleware inside the default stack. arrived, when set, hears each
// request as it reaches the phase.
func inFlightServer(t *testing.T, handler http.Handler, arrived chan<- struct{}, opts ...Option) string {
	t.Helper()
	m := Module(opts...).(*httpModule)
	phased := m.PublicMiddleware()
	require.Len(t, phased, 1)
	require.Equal(t, app.PhaseInFlight, phased[0].Phase)
	limited := phased[0].Func(handler)
	logger := slog.New(slog.DiscardHandler)
	srv := httptest.NewServer(stack.Default(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if arrived != nil {
			arrived <- struct{}{}
		}
		limited.ServeHTTP(w, r)
	}), logger, append(m.StackOptions(), stack.WithoutMetrics())...))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Clients that send their bodies slowly hold no slot: with one slot and
// several of them under way, a signed-in person's requests, with a body
// and without, are served at once, and the slow ones still run once
// their bodies are in, one after another.
func TestInFlightLimit_SlowBodiesDoNotStarveOthers(t *testing.T) {
	const slow = 8
	slots := bulkhead.New("api", 1, bulkhead.WithMaxQueueWait(10*time.Second), bulkhead.WithMaxQueue(slow))
	arrived := make(chan struct{}, slow+2)
	url := inFlightServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}), arrived, WithStackOptions(stack.WithBodyDeadline(time.Minute, 1)), WithInFlightLimit(slots))

	statuses := make(chan int, slow)
	senders := make([]*io.PipeWriter, slow)
	for i := range slow {
		body, send := io.Pipe()
		senders[i] = send
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+"/sign-in", body)
		require.NoError(t, err)
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				statuses <- 0
				return
			}
			_ = resp.Body.Close()
			statuses <- resp.StatusCode
		}()
		_, err = send.Write([]byte("{"))
		require.NoError(t, err)
	}
	for range slow {
		<-arrived
	}

	for _, req := range []func() (*http.Response, error){
		func() (*http.Response, error) { return http.Get(url + "/me") },
		func() (*http.Response, error) {
			return http.Post(url+"/messages", "application/json", strings.NewReader(`{"text":"hi"}`))
		},
	} {
		resp, err := req()
		require.NoError(t, err)
		_ = resp.Body.Close()
		<-arrived
		assert.Equal(t, http.StatusNoContent, resp.StatusCode, "a signed-in request gets the slot")
	}
	assert.Equal(t, 0, slots.InFlight())

	for _, send := range senders {
		_, _ = send.Write([]byte("}"))
		require.NoError(t, send.Close())
	}
	for range slow {
		assert.Equal(t, http.StatusNoContent, <-statuses)
	}
}

// Requests the stack does not run as ordinary take no slot.
func TestInFlightLimit_StreamingRoutesTakeNoSlot(t *testing.T) {
	slots := bulkhead.New("api", 1)
	hold, err := slots.Acquire(context.Background())
	require.NoError(t, err)
	defer hold()
	url := inFlightServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), nil, WithStackOptions(stack.WithBodyDeadline(time.Second, 1), stack.WithStreamingRoutes(stack.StreamingRoute{Pattern: "GET /files/{id}", Timeout: time.Minute, Idle: time.Second})),
		WithInFlightLimit(slots))
	for path, want := range map[string]int{"/files/1": http.StatusNoContent, "/me": http.StatusServiceUnavailable} {
		resp, err := http.Get(url + path)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, want, resp.StatusCode, path)
	}
}

func TestInFlightLimit_RefusesAMisconfiguration(t *testing.T) {
	waits := bulkhead.New("api", 1, bulkhead.WithMaxQueueWait(time.Second), bulkhead.WithMaxQueue(1))
	assert.Panics(t, func() {
		Module(WithStackOptions(stack.WithTimeout(time.Second), stack.WithBodyDeadline(time.Second, 1)), WithInFlightLimit(waits)).(*httpModule).PublicMiddleware()
	}, "a wait as long as the timeout")
	assert.Panics(t, func() {
		Module(WithoutDefaultStack(), WithInFlightLimit(bulkhead.New("api", 1))).(*httpModule).PublicMiddleware()
	}, "no stack marks the ordinary requests")
	assert.Panics(t, func() {
		Module(WithInFlightLimit(bulkhead.New("api", 1))).(*httpModule).PublicMiddleware()
	}, "no body deadline bounds the prefetch")
	assert.NotPanics(t, func() {
		Module(WithStackOptions(stack.WithoutTimeout(), stack.WithBodyDeadline(time.Second, 1)), WithInFlightLimit(waits)).(*httpModule).PublicMiddleware()
	})
	assert.Empty(t, Module().(*httpModule).PublicMiddleware())
}

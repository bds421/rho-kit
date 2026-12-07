package http

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/app/v2"
	"github.com/bds421/rho-kit/httpx/v2/middleware/stack"
	"github.com/bds421/rho-kit/resilience/v2/bulkhead"
)

// inFlightServer serves handler as the Builder does: the module's phased
// middleware inside the default stack.
func inFlightServer(t *testing.T, handler http.Handler, opts ...Option) string {
	t.Helper()
	m := Module(opts...).(*httpModule)
	phased := m.PublicMiddleware()
	require.Len(t, phased, 1)
	require.Equal(t, app.PhaseInFlight, phased[0].Phase)
	logger := slog.New(slog.DiscardHandler)
	srv := httptest.NewServer(stack.Default(phased[0].Func(handler), logger, append(m.StackOptions(), stack.WithoutMetrics())...))
	t.Cleanup(srv.Close)
	return srv.URL
}

// A client that trickles its body holds no slot: with one slot, another
// request runs while the body has not arrived, and the trickling request
// still runs once it has.
func TestInFlightLimit_TricklingBodyDoesNotStarveOthers(t *testing.T) {
	slots := bulkhead.New("api", 1)
	url := inFlightServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}), WithStackOptions(stack.WithBodyDeadline(time.Minute, 0)), WithInFlightLimit(slots))

	body, send := io.Pipe()
	slow, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+"/sign-in", body)
	require.NoError(t, err)
	slowStatus := make(chan int, 1)
	go func() {
		resp, err := http.DefaultClient.Do(slow)
		if err != nil {
			slowStatus <- 0
			return
		}
		_ = resp.Body.Close()
		slowStatus <- resp.StatusCode
	}()
	_, err = send.Write([]byte("{"))
	require.NoError(t, err)

	resp, err := http.Get(url + "/me")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNoContent, resp.StatusCode, "the other request gets the slot")
	assert.Equal(t, 0, slots.InFlight())

	_, _ = send.Write([]byte("}"))
	require.NoError(t, send.Close())
	assert.Equal(t, http.StatusNoContent, <-slowStatus)
}

// Requests the stack does not run as ordinary take no slot.
func TestInFlightLimit_StreamingRoutesTakeNoSlot(t *testing.T) {
	slots := bulkhead.New("api", 1)
	hold, err := slots.Acquire(context.Background())
	require.NoError(t, err)
	defer hold()
	url := inFlightServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), WithStackOptions(stack.WithBodyDeadline(time.Second, 0), stack.WithStreamingRoutes(stack.StreamingRoute{Pattern: "GET /files/{id}", Timeout: time.Minute, Idle: time.Second})),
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
		Module(WithStackOptions(stack.WithTimeout(time.Second), stack.WithBodyDeadline(time.Second, 0)), WithInFlightLimit(waits)).(*httpModule).PublicMiddleware()
	}, "a wait as long as the timeout")
	assert.Panics(t, func() {
		Module(WithoutDefaultStack(), WithInFlightLimit(bulkhead.New("api", 1))).(*httpModule).PublicMiddleware()
	}, "no stack marks the ordinary requests")
	assert.Panics(t, func() {
		Module(WithInFlightLimit(bulkhead.New("api", 1))).(*httpModule).PublicMiddleware()
	}, "no body deadline bounds the prefetch")
	assert.NotPanics(t, func() {
		Module(WithStackOptions(stack.WithoutTimeout(), stack.WithBodyDeadline(time.Second, 0)), WithInFlightLimit(waits)).(*httpModule).PublicMiddleware()
	})
	assert.Empty(t, Module().(*httpModule).PublicMiddleware())
}

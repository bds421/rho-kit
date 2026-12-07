package inflight_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/httpx/v2/middleware/inflight"
	"github.com/bds421/rho-kit/resilience/v2/bulkhead"
)

// holding answers 200 once release is closed, and signals entered when
// the handler runs.
func holding(entered chan<- struct{}, release <-chan struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	})
}

func serve(h http.Handler) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	return rec
}

func TestMiddleware_RefusesPastTheLimitWith503AndRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := bulkhead.New("api", 1, bulkhead.WithMaxQueueWait(200*time.Millisecond), bulkhead.WithMaxQueue(1))
		entered, release := make(chan struct{}, 1), make(chan struct{})
		h := inflight.Middleware(slots, inflight.WithRetryAfter(1500*time.Millisecond))(holding(entered, release))

		first := make(chan int)
		go func() { first <- serve(h).Code }()
		<-entered

		start := time.Now()
		rec := serve(h)
		assert.Equal(t, 200*time.Millisecond, time.Since(start), "a request waits the bulkhead's wait, no longer")
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Equal(t, "2", rec.Header().Get("Retry-After"), "rounded up to whole seconds")
		assert.Contains(t, rec.Body.String(), "server busy")

		close(release)
		assert.Equal(t, http.StatusOK, <-first)
		assert.Equal(t, 0, slots.InFlight())
	})
}

func TestMiddleware_WaitingRequestTakesTheFreedSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := bulkhead.New("api", 1, bulkhead.WithMaxQueueWait(time.Second), bulkhead.WithMaxQueue(1))
		entered, release := make(chan struct{}, 2), make(chan struct{})
		h := inflight.Middleware(slots)(holding(entered, release))

		codes := make(chan int, 2)
		go func() { codes <- serve(h).Code }()
		<-entered
		go func() { codes <- serve(h).Code }()
		synctest.Wait()
		assert.Equal(t, 1, slots.InFlight(), "the second request waits")

		close(release)
		<-entered
		assert.Equal(t, http.StatusOK, <-codes)
		assert.Equal(t, http.StatusOK, <-codes)
	})
}

func TestMiddleware_ClientLeavingWhileItWaitsGetsNoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := bulkhead.New("api", 1, bulkhead.WithMaxQueueWait(time.Hour), bulkhead.WithMaxQueue(1))
		entered, release := make(chan struct{}, 1), make(chan struct{})
		defer close(release)
		h := inflight.Middleware(slots)(holding(entered, release))
		go serve(h)
		<-entered

		ctx, cancel := context.WithCancel(context.Background())
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			h.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))
			close(done)
		}()
		synctest.Wait()
		cancel()
		<-done
		assert.Zero(t, rec.Body.Len(), "nobody reads it, and the log must not count a 503")
		assert.Empty(t, rec.Header().Get("Retry-After"))
	})
}

func TestMiddleware_PanicReleasesTheSlot(t *testing.T) {
	slots := bulkhead.New("api", 1)
	h := inflight.Middleware(slots)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	require.Panics(t, func() { serve(h) })
	assert.Equal(t, 0, slots.InFlight())
}

func TestMiddleware_ErrorWriterWritesTheRefusal(t *testing.T) {
	slots := bulkhead.New("api", 1)
	hold, err := slots.Acquire(context.Background())
	require.NoError(t, err)
	defer hold()
	h := inflight.Middleware(slots, inflight.WithErrorWriter(func(w http.ResponseWriter, _ *http.Request, status int, message string) {
		assert.Equal(t, "1", w.Header().Get("Retry-After"), "set before the writer runs")
		w.WriteHeader(status)
		_, _ = w.Write([]byte("custom " + message))
	}))(http.NotFoundHandler())
	rec := serve(h)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "custom server busy", rec.Body.String())
}

func TestMiddleware_PanicsOnMisconfiguration(t *testing.T) {
	assert.Panics(t, func() { inflight.Middleware(nil) })
	assert.Panics(t, func() { inflight.WithRetryAfter(0) })
	assert.Panics(t, func() { inflight.WithRetryAfter(25 * time.Hour) })
	assert.Panics(t, func() { inflight.Middleware(bulkhead.New("api", 1, bulkhead.WithMaxQueueWait(time.Second))) }, "waiters without a cap")
	assert.Panics(t, func() { inflight.WithErrorWriter(nil) })
	assert.Panics(t, func() { inflight.WithExempt(nil) })
	assert.Panics(t, func() { inflight.WithPrefetch(-1) })
	assert.Panics(t, func() { inflight.WithMaxPrefetching(0) })
	assert.Panics(t, func() { inflight.Middleware(bulkhead.New("api", 1), nil) })
}

func TestMiddleware_DeadlineWhileItWaitsIsRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := bulkhead.New("api", 1, bulkhead.WithMaxQueueWait(time.Hour), bulkhead.WithMaxQueue(1))
		hold, err := slots.Acquire(context.Background())
		require.NoError(t, err)
		defer hold()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		rec := httptest.NewRecorder()
		inflight.Middleware(slots)(http.NotFoundHandler()).ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Equal(t, "1", rec.Header().Get("Retry-After"))
	})
}

func TestMiddleware_TricklingBodyHoldsNoSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := bulkhead.New("api", 1)
		var got []string
		h := inflight.Middleware(slots)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			got = append(got, string(b))
			w.WriteHeader(http.StatusNoContent)
		}))

		body, send := io.Pipe()
		slow := httptest.NewRequest(http.MethodPost, "/", body)
		slowDone := make(chan int)
		go func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, slow)
			slowDone <- rec.Code
		}()
		go func() { _, _ = send.Write([]byte("first ")) }()
		synctest.Wait()
		assert.Equal(t, 0, slots.InFlight(), "a body still arriving holds no slot")

		assert.Equal(t, http.StatusNoContent, serve(h).Code, "another request runs meanwhile")

		go func() {
			_, _ = send.Write([]byte("rest"))
			_ = send.Close()
		}()
		assert.Equal(t, http.StatusNoContent, <-slowDone)
		assert.Equal(t, []string{"", "first rest"}, got)
	})
}

func TestMiddleware_PrefetchHandsTheWholeBodyOn(t *testing.T) {
	long := strings.Repeat("x", 100)
	for _, tc := range []struct {
		name     string
		prefetch int64
		body     string
	}{
		{"shorter than the prefetch", 1 << 10, "short"},
		{"longer than the prefetch", 10, long},
		{"exactly the prefetch", 100, long},
		{"no prefetch", 0, long},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			h := inflight.Middleware(bulkhead.New("api", 1), inflight.WithPrefetch(tc.prefetch))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.NoError(t, r.Body.Close())
				got = string(b)
			}))
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body)))
			assert.Equal(t, tc.body, got)
		})
	}
}

func TestMiddleware_PrefetchKeepsTheReadError(t *testing.T) {
	var got string
	var readErr error
	h := inflight.Middleware(bulkhead.New("api", 1))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		got, readErr = string(b), err
	}))
	tooLarge := errors.New("body too large")
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", io.MultiReader(strings.NewReader("part"), iotest.ErrReader(tooLarge))))
	assert.Equal(t, "part", got)
	assert.ErrorIs(t, readErr, tooLarge, "the handler answers the error the body ended with")
}

func TestMiddleware_ExemptRequestsTakeNoSlot(t *testing.T) {
	slots := bulkhead.New("api", 1)
	hold, err := slots.Acquire(context.Background())
	require.NoError(t, err)
	defer hold()
	h := inflight.Middleware(slots,
		inflight.WithExempt(func(r *http.Request) bool { return r.URL.Path == "/long" }),
		inflight.WithExempt(func(r *http.Request) bool { return r.URL.Path == "/stream" }),
	)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for path, want := range map[string]int{"/long": http.StatusNoContent, "/stream": http.StatusNoContent, "/short": http.StatusServiceUnavailable} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, want, rec.Code, path)
	}
}

func TestMiddleware_MaxPrefetchingRefusesBodiesBeyondIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := inflight.Middleware(bulkhead.New("api", 4), inflight.WithMaxPrefetching(1))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNoContent)
		}))
		body, send := io.Pipe()
		done := make(chan int)
		go func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", body))
			done <- rec.Code
		}()
		synctest.Wait()

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}")))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "a second body while one is read")
		assert.Equal(t, "1", rec.Header().Get("Retry-After"))
		assert.Equal(t, http.StatusNoContent, serve(h).Code, "a request without a body reads none")

		require.NoError(t, send.Close())
		assert.Equal(t, http.StatusNoContent, <-done)
	})
}

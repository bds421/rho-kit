package inflight_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/httpx/v2/middleware/inflight"
	"github.com/bds421/rho-kit/httpx/v2/middleware/stack"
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
	assert.Panics(t, func() { inflight.WithMaxBody(0) })
	assert.Panics(t, func() { inflight.WithBodyBudget(0) })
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

// stacked serves h inside the stack with a body deadline, as the
// middleware requires for a request with a body.
func stacked(h http.Handler) http.Handler {
	return stack.Default(h, slog.New(slog.DiscardHandler), stack.WithoutMetrics(), stack.WithBodyDeadline(time.Minute, 1))
}

func post(h http.Handler, body io.Reader) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", body))
	return rec
}

func TestMiddleware_SlowBodyHoldsNoSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := bulkhead.New("api", 1)
		var got []string
		h := stacked(inflight.Middleware(slots)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			got = append(got, string(b))
			w.WriteHeader(http.StatusNoContent)
		})))

		body, send := io.Pipe()
		slowDone := make(chan int)
		go func() { slowDone <- post(h, body).Code }()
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

func TestMiddleware_TheWholeBodyReachesTheHandler(t *testing.T) {
	long := strings.Repeat("x", 10<<10) // several reads
	for name, body := range map[string]string{"short": "short", "long": long} {
		t.Run(name, func(t *testing.T) {
			var got string
			h := stacked(inflight.Middleware(bulkhead.New("api", 1), inflight.WithMaxBody(int64(len(long))))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.NoError(t, r.Body.Close())
				got = string(b)
				w.WriteHeader(http.StatusNoContent)
			})))
			assert.Equal(t, http.StatusNoContent, post(h, strings.NewReader(body)).Code)
			assert.Equal(t, body, got)
		})
	}
}

// A body the middleware cannot take is answered without a slot and
// without the handler.
func TestMiddleware_ABodyItCannotTakeIsAnswered(t *testing.T) {
	slots := bulkhead.New("api", 1)
	hold, err := slots.Acquire(context.Background())
	require.NoError(t, err)
	defer hold()
	limited := inflight.Middleware(slots, inflight.WithMaxBody(8))(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the handler runs")
	}))
	for _, tc := range []struct {
		name string
		h    http.Handler
		body io.Reader
		want int
	}{
		{"over the maximum", stacked(limited), strings.NewReader("123456789"), http.StatusRequestEntityTooLarge},
		{"over the stack's body limit", stack.Default(limited, slog.New(slog.DiscardHandler), stack.WithoutMetrics(),
			stack.WithBodyDeadline(time.Minute, 1), stack.WithMaxBody(4)), strings.NewReader("12345"), http.StatusRequestEntityTooLarge},
		{"a body that fails", stacked(limited), io.MultiReader(strings.NewReader("12"), iotest.ErrReader(os.ErrDeadlineExceeded)), http.StatusRequestTimeout},
		{"no body deadline", limited, strings.NewReader("12"), http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, post(tc.h, tc.body).Code)
		})
	}
}

// Requests together hold at most the body budget before their slot, in
// 4 KiB chunks: one that finds it spent is refused, and a request gives
// its share back.
func TestMiddleware_BodyBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chunk = 4 << 10
		h := stacked(inflight.Middleware(bulkhead.New("api", 4), inflight.WithBodyBudget(3*chunk))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNoContent)
		})))
		body, send := io.Pipe()
		done := make(chan int)
		go func() { done <- post(h, body).Code }()
		go func() { _, _ = send.Write(bytes.Repeat([]byte("x"), chunk+1)) }()
		synctest.Wait()

		assert.Equal(t, http.StatusServiceUnavailable, post(h, bytes.NewReader(make([]byte, chunk+1))).Code, "2 of 3 chunks are held")
		assert.Equal(t, http.StatusNoContent, post(h, strings.NewReader("ab")).Code, "1 more fits")
		assert.Equal(t, http.StatusNoContent, serve(h).Code, "a request without a body needs none")

		require.NoError(t, send.Close())
		assert.Equal(t, http.StatusNoContent, <-done)
		assert.Equal(t, http.StatusNoContent, post(h, bytes.NewReader(make([]byte, 3*chunk))).Code, "the shares are back")
	})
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

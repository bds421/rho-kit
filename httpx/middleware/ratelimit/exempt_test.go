package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// An exempt request passes uncounted, so it neither spends nor meets the
// budget of its address; the others are limited as before.
func TestExemptRequestsPassUncounted(t *testing.T) {
	rl := NewLimiter(1, time.Minute, WithExempt(func(r *http.Request) bool { return r.Header.Get("X-Exempt") != "" }))
	h := Middleware(rl)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	send := func(exempt bool) int {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.RemoteAddr = "192.0.2.1:1234"
		if exempt {
			r.Header.Set("X-Exempt", "1")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for i := range 3 {
		if got := send(true); got != http.StatusNoContent {
			t.Fatalf("exempt request %d: %d", i, got)
		}
	}
	if got := send(false); got != http.StatusNoContent {
		t.Fatalf("first counted request: %d", got)
	}
	if got := send(false); got != http.StatusTooManyRequests {
		t.Fatalf("second counted request: %d", got)
	}
	if got := send(true); got != http.StatusNoContent {
		t.Fatalf("exempt request past the budget: %d", got)
	}
}

func TestWithExemptRefusesNil(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("WithExempt(nil) did not panic")
		}
	}()
	WithExempt(nil)
}

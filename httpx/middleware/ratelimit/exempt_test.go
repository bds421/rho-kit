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

// The middleware's own answers go through the service's error writer,
// with Retry-After already set on a 429.
func TestTheErrorWriterWritesTheAnswers(t *testing.T) {
	type answer struct {
		status  int
		message string
	}
	var got []answer
	write := func(w http.ResponseWriter, _ *http.Request, status int, message string) {
		if status == http.StatusTooManyRequests && w.Header().Get("Retry-After") == "" {
			t.Error("429 written before Retry-After")
		}
		got = append(got, answer{status, message})
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
	}
	rl := NewLimiter(1, time.Minute, WithErrorWriter(write))
	h := Middleware(rl)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for _, remote := range []string{"192.0.2.1:1234", "192.0.2.1:1234", ""} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = remote
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	want := []answer{{http.StatusTooManyRequests, "rate limit exceeded"}, {http.StatusBadRequest, "client IP could not be determined"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("written %v, want %v", got, want)
	}
}

func TestWithErrorWriterRefusesNil(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("a nil writer accepted")
		}
	}()
	WithErrorWriter(nil)
}

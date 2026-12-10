package idempotency

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	idem "github.com/bds421/rho-kit/data/v2/idempotency"
)

// stubStore answers Get and TryLock as configured.
type stubStore struct {
	mismatch bool // Get reports the key used for another body
	busy     bool // TryLock finds the key locked
}

func (s stubStore) Get(context.Context, string, []byte) (*idem.CachedResponse, bool, error) {
	return nil, s.mismatch, nil
}

func (s stubStore) TryLock(context.Context, string, []byte, time.Duration) (string, bool, bool, error) {
	return "tok", false, !s.busy, nil
}

func (s stubStore) Set(context.Context, string, string, idem.CachedResponse, time.Duration) error {
	return nil
}

func (s stubStore) Unlock(context.Context, string, string) error { return nil }

// failingReader fails every read.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

// refusalCase is a request the middleware refuses and what it must report.
type refusalCase struct {
	name   string
	store  idem.Store
	opts   []Option
	req    *http.Request
	status int
	reason Reason
}

// postWith is a POST with body and the given Idempotency-Key headers.
func postWith(body io.Reader, key ...string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/orders", body)
	for _, k := range key {
		r.Header.Add("Idempotency-Key", k)
	}
	return r
}

func post(key ...string) *http.Request { return postWith(strings.NewReader("{}"), key...) }

// refusalCases covers every path on which the middleware refuses itself.
func refusalCases() []refusalCase {
	tooLarge := strings.NewReader(strings.Repeat("x", maxFingerprintBodySize+1))
	return []refusalCase{
		{"key missing", idem.NewMemoryStore(), nil, post(), http.StatusBadRequest, ReasonKeyMissing},
		{"key repeated", idem.NewMemoryStore(), nil, post("a", "b"), http.StatusBadRequest, ReasonKeyInvalid},
		{"key malformed", idem.NewMemoryStore(), nil, post("a,b"), http.StatusBadRequest, ReasonKeyInvalid},
		{
			"no user", idem.NewMemoryStore(),
			[]Option{WithUserExtractor(func(*http.Request) string { return "" })},
			post("k1"), http.StatusBadRequest, ReasonUnauthenticated,
		},
		{
			"semantic header missing", idem.NewMemoryStore(),
			[]Option{WithSemanticHeaders("X-Tenant-Id")},
			post("k1"), http.StatusBadRequest, ReasonHeaderInvalid,
		},
		{"body unreadable", idem.NewMemoryStore(), nil, postWith(failingReader{}, "k1"), http.StatusBadRequest, ReasonBodyUnreadable},
		{"body too large", idem.NewMemoryStore(), nil, postWith(tooLarge, "k1"), http.StatusRequestEntityTooLarge, ReasonTooLarge},
		{"in flight", stubStore{busy: true}, nil, post("k1"), http.StatusConflict, ReasonInFlight},
		{"reused", stubStore{mismatch: true}, nil, post("k1"), http.StatusUnprocessableEntity, ReasonReused},
		{"store failed", failingGetStore{err: errors.New("down")}, nil, post("k1"), http.StatusInternalServerError, ReasonStoreFailed},
	}
}

func TestWithRefusal_EveryRefusalNamesItsReason(t *testing.T) {
	for _, tc := range refusalCases() {
		t.Run(tc.name, func(t *testing.T) {
			var gotStatus int
			var gotReason Reason
			refusal := WithRefusal(func(w http.ResponseWriter, _ *http.Request, status int, reason Reason) {
				gotStatus, gotReason = status, reason
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(status)
			})
			opts := append([]Option{WithAllowSharedKeys(), WithLogger(slog.New(slog.DiscardHandler)), refusal}, tc.opts...)
			handler := Middleware(tc.store, opts...)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("handler ran for a refused request")
			}))

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, tc.req)

			if gotStatus != tc.status || gotReason != tc.reason {
				t.Fatalf("refusal = (%d, %q), want (%d, %q)", gotStatus, gotReason, tc.status, tc.reason)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
				t.Fatalf("Content-Type = %q, want the refusal writer's", ct)
			}
		})
	}
}

func TestWithRefusal_DefaultWritesTheKitEnvelope(t *testing.T) {
	handler := Middleware(stubStore{busy: true}, WithAllowSharedKeys())(newTestHandler("ok", http.StatusOK))
	req := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader("{}"))
	req.Header.Set("Idempotency-Key", "k1")
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	var body struct{ Error, Code string }
	err := json.Unmarshal(rec.Body.Bytes(), &body)
	if err != nil || rec.Code != http.StatusConflict || body.Error != "request already in progress" || body.Code == "" {
		t.Fatalf("default refusal = %d %s, want 409 with the {error, code} envelope", rec.Code, rec.Body.String())
	}
}

func TestWithRefusal_PanicsOnNil(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("WithRefusal(nil) did not panic")
		}
	}()
	WithRefusal(nil)
}

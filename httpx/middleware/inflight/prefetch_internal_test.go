package inflight

import (
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

// A body that announces a large length but sends little costs what it
// sent, not what it announced.
func TestPrefetchGrowsAsBytesArrive(t *testing.T) {
	const announced = 64 << 20
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("tiny"))
	req.ContentLength = announced
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	prefetch(req, announced)
	runtime.ReadMemStats(&after)
	if grown := after.TotalAlloc - before.TotalAlloc; grown > 1<<20 {
		t.Errorf("prefetch allocated %d bytes for a 4-byte body announced as %d", grown, announced)
	}
	got, err := io.ReadAll(req.Body)
	if err != nil || string(got) != "tiny" {
		t.Errorf("body %q, %v", got, err)
	}
}

// A body beyond the prefetch reaches the handler whole.
func TestPrefetchHandsALargerBodyOnWhole(t *testing.T) {
	const n = 100 << 10
	body := strings.Repeat("x", 3*n)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	prefetch(req, n)
	r, ok := req.Body.(*replay)
	if !ok {
		t.Fatalf("body %T", req.Body)
	}
	got, err := io.ReadAll(r)
	if err != nil || string(got) != body {
		t.Fatalf("body of %d bytes, %v", len(got), err)
	}
}

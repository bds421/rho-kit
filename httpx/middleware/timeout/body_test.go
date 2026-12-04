package timeout

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// slowBodyResponse sends a request whose body stalls after its first bytes
// to a server whose ReadTimeout is shorter than the middleware's timeout,
// and returns the response the client reads.
func slowBodyResponse(t *testing.T, handler http.Handler) *http.Response {
	t.Helper()
	srv := httptest.NewUnstartedServer(Timeout(5 * time.Second)(handler))
	srv.Config.ReadTimeout = 200 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(conn, "POST /events HTTP/1.1\r\nHost: example.com\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"event\":")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestTimeout_ReadDeadlineWithoutAnswerIsNotAnEmpty200(t *testing.T) {
	resp := slowBodyResponse(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
	}))
	assertReadTimeout(t, resp)
}

func TestTimeout_ReadDeadlineWhileHandlerStillRunsIsNotAnEmpty200(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	resp := slowBodyResponse(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		<-release
		w.WriteHeader(http.StatusAccepted)
	}))
	assertReadTimeout(t, resp)
}

func TestTimeout_ReadDeadlineKeepsTheHandlersAnswer(t *testing.T) {
	resp := slowBodyResponse(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			http.Error(w, "unreadable body", http.StatusBadRequest)
		}
	}))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want the handler's 400", resp.StatusCode)
	}
}

func assertReadTimeout(t *testing.T, resp *http.Response) {
	t.Helper()
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("status = %d, want 408", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `"code":"TIMEOUT"`) {
		t.Errorf("body = %q, want the TIMEOUT error", body)
	}
	if resp.Header.Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", resp.Header.Get("Content-Type"))
	}
}

// expiredBody fails every read as an expired connection deadline does,
// without cancelling the context, as HTTP/2's stream read timeout does.
type expiredBody struct{}

func (expiredBody) Read([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }
func (expiredBody) Close() error             { return nil }

func TestTimeout_ExpiredReadWithoutCancelIsAnswered408(t *testing.T) {
	handler := Timeout(5 * time.Second)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
	}))
	req := httptest.NewRequest(http.MethodPost, "/events", nil)
	req.Body = expiredBody{}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestTimeout {
		t.Fatalf("status = %d, want 408", rec.Code)
	}
}

func TestTimeout_ExpiredReadClosesOnlyAnHTTP1Connection(t *testing.T) {
	handler := Timeout(5 * time.Second)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
	}))
	for _, tc := range []struct {
		proto     int
		wantClose bool
	}{{proto: 1, wantClose: true}, {proto: 2, wantClose: false}} {
		req := httptest.NewRequest(http.MethodPost, "/events", nil)
		req.ProtoMajor = tc.proto
		req.Body = expiredBody{}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestTimeout {
			t.Fatalf("HTTP/%d: status = %d, want 408", tc.proto, rec.Code)
		}
		if got := rec.Header().Get("Connection") == "close"; got != tc.wantClose {
			t.Errorf("HTTP/%d: Connection: close = %v, want %v", tc.proto, got, tc.wantClose)
		}
	}
}

func TestTimeout_ParentCancelWhileHandlerRunsIsAnswered503(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	handler := Timeout(5*time.Second, WithPostTimeoutWait(10*time.Millisecond))(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(http.StatusAccepted)
	}))
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader("{}")).WithContext(ctx)
	rec := httptest.NewRecorder()
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"code":"UNAVAILABLE"`) {
		t.Errorf("body = %q, want the UNAVAILABLE error", rec.Body.String())
	}
}

func TestTimeout_ParentCancelKeepsAFinishedHandlersAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	handler := Timeout(5 * time.Second)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		cancel()
	}))
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader("{}")).WithContext(ctx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want the handler's 202", rec.Code)
	}
}

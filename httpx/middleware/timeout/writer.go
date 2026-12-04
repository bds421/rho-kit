package timeout

import (
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
)

// ErrResponseTooLarge is returned by Write when the buffered response
// exceeds the maximum buffer size configured for this middleware
// (default 1 MiB, see [defaultMaxBufferSize]; override with
// [WithMaxBufferSize]). The overflowing write accepts no bytes and permanently
// invalidates the buffered response, which is replaced by a 500 JSON error.
var ErrResponseTooLarge = errors.New("timeout: response exceeds buffer limit")

// timeoutWriter buffers the handler's response so we can discard it if the
// timeout fires first. Only one of writeToReal (success) or writeError
// writes to the real ResponseWriter.

// defaultMaxBufferSize is the default per-request response buffer cap.
// Lowered from 10 MiB to 1 MiB: under a thundering-herd of timing-out
// requests, the previous cap let 10k concurrent attackers hold 100 GiB of
// transient memory. Production callers expecting larger response payloads
// should pair Timeout with body-size limits and override via
// [WithMaxBufferSize].
const defaultMaxBufferSize = 1 << 20 // 1 MiB

type timeoutWriter struct {
	w http.ResponseWriter

	mu          sync.Mutex
	h           http.Header
	code        int
	buf         []byte
	wroteHeader bool
	written     bool
	flushWarned bool
	overflowed  bool // response is invalid even if the handler ignores Write errors
	head        bool // an error response to HEAD must not include a body
	http1       bool // the request owns its connection, so a broken read may close it

	maxBuffer int          // per-instance cap; 0 falls back to defaultMaxBufferSize
	logger    *slog.Logger // configured logger; nil falls back to slog.Default
}

// warnLogger returns the configured logger, falling back to slog.Default so
// the Flush misconfiguration signal is never silently dropped. This mirrors
// the late-panic fallback in Timeout (cfg.logger / drainLateHandler): a
// service that wires a structured non-default logger via WithLogger sees the
// SSE/streaming warning on the same sink as its late-panic records.
func (tw *timeoutWriter) warnLogger() *slog.Logger {
	if tw.logger != nil {
		return tw.logger
	}
	return slog.Default()
}

func (tw *timeoutWriter) bufferCap() int {
	if tw.maxBuffer > 0 {
		return tw.maxBuffer
	}
	return defaultMaxBufferSize
}

// Header returns the buffered header map.
//
// The map itself is not mutex-protected (matching the http.ResponseWriter
// contract that Header/Write/WriteHeader must not be called concurrently
// from user code). However, the timeout middleware creates concurrency
// between the handler goroutine and the timeout goroutine. To handle this
// safely, writeToReal and writeError snapshot the headers under the mutex
// before accessing them, ensuring no concurrent map read/write.
func (tw *timeoutWriter) Header() http.Header {
	return tw.h
}

// WriteHeader buffers the status code for later flushing. No-op after timeout.
//
// This mirrors the http.ResponseWriter contract enforced by the stdlib: the
// first WriteHeader latches the final status and later calls are superfluous
// no-ops. 1xx informational codes do not latch a final status — the buffered
// writer cannot send them early, so they are dropped, leaving a subsequent
// Write/WriteHeader to set the real status (defaulting to 200). This keeps
// handler behaviour identical inside and outside the middleware.
func (tw *timeoutWriter) WriteHeader(code int) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.written {
		return
	}
	if code < 100 || code > 999 {
		// Sibling buffered writers map invalid codes to 500 rather than
		// panicking the handler goroutine; stay consistent with them.
		code = http.StatusInternalServerError
	}
	// 1xx informational responses are not the final status; ignore them so a
	// later WriteHeader/Write can still set the real status code.
	if code < 200 {
		return
	}
	if tw.wroteHeader {
		return
	}
	tw.wroteHeader = true
	tw.code = code
}

// Write buffers response data. Returns ErrHandlerTimeout after timeout.
func (tw *timeoutWriter) Write(b []byte) (int, error) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.written {
		return 0, http.ErrHandlerTimeout
	}
	if tw.overflowed {
		return 0, ErrResponseTooLarge
	}
	// Mirror the stdlib: the first Write implies WriteHeader(StatusOK) and
	// latches the final status, so any later WriteHeader call is a no-op.
	if !tw.wroteHeader {
		tw.wroteHeader = true
		if tw.code == 0 {
			tw.code = http.StatusOK
		}
	}
	remaining := tw.bufferCap() - len(tw.buf)
	if len(b) > remaining {
		tw.overflowed = true
		tw.buf = nil
		return 0, ErrResponseTooLarge
	}
	tw.buf = append(tw.buf, b...)
	return len(b), nil
}

// writeToReal flushes the buffered response to the real ResponseWriter.
// Headers are snapshot under the mutex to prevent concurrent map read/write
// with the handler goroutine that may still be calling Header().Set().
func (tw *timeoutWriter) writeToReal() {
	tw.mu.Lock()
	if tw.written {
		tw.mu.Unlock()
		return
	}
	tw.written = true
	if tw.overflowed {
		tw.mu.Unlock()
		tw.writeBufferError()
		return
	}

	// Snapshot headers and buffered data under the lock, then release
	// before writing to the real writer (which may be slow).
	hdrs := make(http.Header, len(tw.h))
	for k, v := range tw.h {
		cp := make([]string, len(v))
		copy(cp, v)
		hdrs[k] = cp
	}
	code := tw.code
	if code == 0 {
		code = http.StatusOK
	}
	buf := tw.buf
	tw.mu.Unlock()

	maps.Copy(tw.w.Header(), hdrs)
	tw.w.WriteHeader(code)
	if len(buf) > 0 {
		_, _ = tw.w.Write(buf)
	}
}

// writeBufferError discards every handler header by never copying tw.h. Remove
// any representation metadata already set by outer wrappers, while retaining
// their unrelated security, tracing and session headers.
func (tw *timeoutWriter) writeBufferError() {
	tw.warnLogger().Error("timeout middleware: response exceeds the buffer limit, answered 500; raise it with WithMaxBufferSize or keep responses smaller",
		"limit_bytes", tw.bufferCap())
	tw.prepareBufferErrorHeaders()
	tw.w.WriteHeader(http.StatusInternalServerError)
	if !tw.head {
		_, _ = tw.w.Write([]byte(`{"error":"internal error","code":"INTERNAL"}` + "\n"))
	}
}

func (tw *timeoutWriter) prepareBufferErrorHeaders() {
	h := tw.w.Header()
	for key := range h {
		// Header is a map: outer wrappers may use noncanonical key casing.
		lower := strings.ToLower(key)
		switch lower {
		case "content-type", "cache-control", "content-length", "content-encoding",
			"content-range", "content-disposition", "content-language", "content-location",
			"etag", "last-modified", "digest", "content-digest", "repr-digest",
			"content-md5", "accept-ranges", "trailer", "transfer-encoding":
			delete(h, key)
		default:
			if strings.HasPrefix(lower, strings.ToLower(http.TrailerPrefix)) {
				delete(h, key)
			}
		}
	}
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
}

// Unwrap always returns nil.
//
// Returning the raw ResponseWriter would let a handler goroutine reach the
// real connection via http.ResponseController (Hijack / SetWriteDeadline)
// while the middleware goroutine may concurrently call writeError on the
// same writer — a data race on net/http response internals. Routes that
// legitimately hijack or stream (WebSocket, SSE) must bypass the timeout
// via [WithWebSocketUpgradeBypass] or by not wrapping the route.
func (tw *timeoutWriter) Unwrap() http.ResponseWriter {
	return nil
}

// Flush implements http.Flusher. Since the timeout writer buffers the response,
// Flush is a no-op — flushing the buffer before the timeout decision is made
// would defeat the purpose of the timeout guard. SSE endpoints should bypass
// the timeout middleware entirely (like WebSocket endpoints).
func (tw *timeoutWriter) Flush() {
	// Intentionally a no-op. The buffer is flushed to the real writer only
	// when writeToReal is called (handler completed before timeout).
	tw.mu.Lock()
	if !tw.flushWarned {
		tw.flushWarned = true
		logger := tw.warnLogger()
		tw.mu.Unlock()
		logger.Warn("timeout middleware: Flush() called but is a no-op; SSE/streaming endpoints should bypass the timeout middleware")
		return
	}
	tw.mu.Unlock()
}

// failure is an error response the middleware writes in place of the
// handler's.
type failure int

const (
	// handlerTimedOut: the handler overran the middleware's deadline.
	handlerTimedOut failure = iota
	// bodyReadTimedOut: a read of the request body ran into a deadline.
	bodyReadTimedOut
	// requestCancelled: the client left or the server is shutting down.
	requestCancelled
)

func (f failure) status() int {
	if f == bodyReadTimedOut {
		return http.StatusRequestTimeout
	}
	return http.StatusServiceUnavailable
}

// writeBody writes f's JSON body; each is a literal, nothing from the
// request.
func (f failure) writeBody(w io.Writer) {
	switch f {
	case bodyReadTimedOut:
		_, _ = io.WriteString(w, `{"error":"request body read timed out","code":"TIMEOUT"}`+"\n")
	case requestCancelled:
		_, _ = io.WriteString(w, `{"error":"request cancelled","code":"UNAVAILABLE"}`+"\n")
	default:
		_, _ = io.WriteString(w, `{"error":"request timeout","code":"TIMEOUT"}`+"\n")
	}
}

// writeTimeout answers 503 when the handler overran the middleware's
// deadline, unless a response was already written.
func (tw *timeoutWriter) writeTimeout() {
	tw.writeError(handlerTimedOut)
}

// writeUnanswered flushes the finished handler's response, or answers with
// f when the handler wrote no status. A handler that returns after a
// failed body read without answering would otherwise leave net/http to
// send an empty 200.
func (tw *timeoutWriter) writeUnanswered(f failure) {
	tw.mu.Lock()
	answered := tw.wroteHeader || tw.overflowed
	tw.mu.Unlock()
	if answered {
		tw.writeToReal()
		return
	}
	tw.writeError(f)
}

// writeError writes f as a JSON error response if the handler hasn't
// already written a response.
func (tw *timeoutWriter) writeError(f failure) {
	tw.mu.Lock()
	defer tw.mu.Unlock()
	if tw.written {
		return
	}
	tw.written = true

	if tw.overflowed {
		tw.prepareBufferErrorHeaders()
	} else {
		tw.w.Header().Set("Content-Type", "application/json")
	}
	if f == bodyReadTimedOut && tw.http1 {
		// The connection's read side is broken; net/http closes it after
		// this response, and the header tells the client so. On HTTP/2
		// net/http turns the header into a GOAWAY of the shared connection,
		// which would end every other stream a proxy multiplexes on it.
		tw.w.Header().Set("Connection", "close")
	}
	tw.w.WriteHeader(f.status())
	if tw.overflowed && tw.head {
		return
	}
	f.writeBody(tw.w)
}

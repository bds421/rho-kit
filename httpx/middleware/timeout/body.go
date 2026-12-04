package timeout

import (
	"errors"
	"io"
	"net/http"
	"os"
	"sync/atomic"
)

// readWatch records whether a read of the request body ran into a
// deadline: the server's ReadTimeout, one set through
// [http.ResponseController], or HTTP/2's stream read timeout. On HTTP/1.1
// net/http also cancels the request's context then, so the middleware
// learns from the watch that the request failed, not the client left.
type readWatch struct {
	io.ReadCloser
	expired atomic.Bool
}

// watchBody wraps r's body; a request without a body gets no watch.
func watchBody(r *http.Request) *readWatch {
	if r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	watch := &readWatch{ReadCloser: r.Body}
	r.Body = watch
	return watch
}

func (b *readWatch) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && errors.Is(err, os.ErrDeadlineExceeded) {
		b.expired.Store(true)
	}
	return n, err
}

// readExpired reports whether a body read hit its deadline.
func (b *readWatch) readExpired() bool {
	return b != nil && b.expired.Load()
}

// failure is the answer to a request that ended before its handler
// answered: 408 when its body could not be read in time, 503 otherwise
// (the client left or the server is shutting down).
func (b *readWatch) failure() failure {
	if b.readExpired() {
		return bodyReadTimedOut
	}
	return requestCancelled
}

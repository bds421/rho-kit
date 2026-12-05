package oauth2

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync/atomic"

	xoauth2 "golang.org/x/oauth2"
)

// ExchangeError is the cause an [ErrCodeExchange] wraps: what the token
// endpoint answered to a code exchange, so an operator can tell a code
// used twice or expired (invalid_grant) from a wrong client secret
// (invalid_client) or a redirect URI the provider does not know. It
// carries the HTTP status and the RFC 6749 section 5.2 error value only,
// never the code, the verifier, the secret, a token, error_description
// or error_uri.
type ExchangeError struct {
	// Status is the HTTP status of the token endpoint's answer, zero when
	// no answer came (the connection failed or timed out). A 2xx status
	// is an answer that carried no usable token.
	Status int
	// Code is the answer's error value (RFC 6749 section 5.2), empty when
	// it carried none or one that is not a short token of letters,
	// digits, '_', '-' and '.'.
	Code string
}

func (e *ExchangeError) Error() string {
	switch {
	case e.Status == 0:
		return "token endpoint did not answer"
	case e.Code == "":
		return "token endpoint answered " + strconv.Itoa(e.Status)
	default:
		return fmt.Sprintf("token endpoint answered %d %s", e.Status, e.Code)
	}
}

// maxErrorCodeLen bounds the error value kept from an answer, since a
// provider (or whoever answers in its place) chooses it.
const maxErrorCodeLen = 64

// exchangeStatus records the status of the token endpoint's answer to one
// exchange. x/oauth2 reports a non-2xx answer as a RetrieveError with its
// status, but a 2xx answer it cannot read, and a body that breaks off, as
// plain errors that do not say whether an answer came.
type exchangeStatus struct {
	next   http.RoundTripper
	status atomic.Int64
}

// recording is client sending through a fresh exchangeStatus.
func recording(client *http.Client) (*http.Client, *exchangeStatus) {
	s := &exchangeStatus{next: client.Transport}
	if s.next == nil {
		s.next = http.DefaultTransport
	}
	c := *client
	c.Transport = s
	return &c, s
}

func (s *exchangeStatus) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := s.next.RoundTrip(r)
	if resp != nil {
		s.status.Store(int64(resp.StatusCode))
	}
	return resp, err
}

// failed is [ErrCodeExchange] wrapping the [ExchangeError] of err, which
// x/oauth2's Exchange returned (nil for an answer whose token the relying
// party refuses).
func (s *exchangeStatus) failed(err error) error {
	cause := &ExchangeError{Status: int(s.status.Load())}
	if re := (*xoauth2.RetrieveError)(nil); errors.As(err, &re) {
		cause.Code = errorCode(re.ErrorCode)
	}
	return fmt.Errorf("%w: %w", ErrCodeExchange, cause)
}

// errorCode keeps code when it is a short token of RFC 6749's error
// syntax without spaces, else nothing.
func errorCode(code string) string {
	if len(code) > maxErrorCodeLen {
		return ""
	}
	for _, c := range []byte(code) {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' && c != '.' {
			return ""
		}
	}
	return code
}

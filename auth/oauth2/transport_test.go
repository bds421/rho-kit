package oauth2

import (
	"net/http"
	"net/http/cookiejar"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The shared transport bounds the dial and the TLS handshake, not the wait
// for the answer: the client's Timeout or the request's context bounds it,
// so a client injected with 60 s is not cut short earlier.
func TestDefaultTransport_IsBoundedButLeavesTheRequestToTheClient(t *testing.T) {
	tr, ok := defaultTransport().(*http.Transport)
	require.True(t, ok)
	assert.NotSame(t, http.DefaultTransport, defaultTransport())
	assert.Positive(t, tr.TLSHandshakeTimeout)
	assert.NotNil(t, tr.DialContext)
	assert.Positive(t, tr.MaxIdleConnsPerHost)
	assert.Zero(t, tr.ResponseHeaderTimeout, "the client's Timeout bounds the request")
	assert.Same(t, defaultTransport(), defaultTransport(), "one transport, so connections are reused")
}

func TestBoundedClient(t *testing.T) {
	def := boundedClient(nil)
	assert.Equal(t, defaultTimeout, def.Timeout)
	assert.Same(t, defaultTransport(), def.Transport)

	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	redirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	callers := &http.Client{Timeout: time.Minute, CheckRedirect: redirect, Jar: jar}
	got := boundedClient(callers)
	assert.Same(t, defaultTransport(), got.Transport, "not http.DefaultTransport")
	assert.Equal(t, time.Minute, got.Timeout)
	assert.NotNil(t, got.CheckRedirect)
	assert.Same(t, jar, got.Jar)
	assert.Nil(t, callers.Transport, "the caller's client is not changed")

	injected := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, nil })}
	assert.Same(t, injected, boundedClient(injected), "a client with a transport is used as it is")
}

func TestTransportOf_UsesTheInjectedTransportElseTheBoundedDefault(t *testing.T) {
	injected := roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, http.ErrHandlerTimeout })
	_, err := transportOf(&http.Client{Transport: injected}).RoundTrip(&http.Request{})
	assert.ErrorIs(t, err, http.ErrHandlerTimeout, "the injected transport")
	assert.Same(t, defaultTransport(), transportOf(&http.Client{}), "not http.DefaultTransport")
}

// The token exchange records through the caller's transport and keeps the
// rest of its client.
func TestRecording_SendsThroughTheInjectedTransport(t *testing.T) {
	sent := 0
	injected := roundTripperFunc(func(*http.Request) (*http.Response, error) {
		sent++
		return &http.Response{StatusCode: http.StatusTeapot, Body: http.NoBody}, nil
	})
	redirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c, status := recording(&http.Client{Transport: injected, Timeout: 3, CheckRedirect: redirect})
	req, err := http.NewRequest(http.MethodGet, "https://example.invalid/token", nil)
	require.NoError(t, err)
	resp, err := c.Transport.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, 1, sent)
	assert.EqualValues(t, http.StatusTeapot, status.status.Load())
	assert.EqualValues(t, 3, c.Timeout, "the caller's timeout")
	assert.NotNil(t, c.CheckRedirect, "the caller's redirect policy")
}

package oauth2

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The default client is bounded and never sends through http.DefaultTransport.
func TestDefaultHTTPClient_IsBounded(t *testing.T) {
	c := defaultHTTPClient()
	assert.Equal(t, defaultTimeout, c.Timeout)
	tr, ok := c.Transport.(*http.Transport)
	require.True(t, ok)
	assert.NotSame(t, http.DefaultTransport, c.Transport)
	assert.Positive(t, tr.TLSHandshakeTimeout)
	assert.Positive(t, tr.ResponseHeaderTimeout)
	assert.Same(t, c.Transport, defaultHTTPClient().Transport, "one transport, so connections are reused")
}

func TestTransportOf_UsesTheInjectedTransportElseTheBoundedDefault(t *testing.T) {
	injected := roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, http.ErrHandlerTimeout })
	assert.NotNil(t, transportOf(&http.Client{Transport: injected}))
	_, err := transportOf(&http.Client{Transport: injected}).RoundTrip(&http.Request{})
	assert.ErrorIs(t, err, http.ErrHandlerTimeout, "the injected transport")
	assert.Same(t, defaultTransport(), transportOf(&http.Client{}), "not http.DefaultTransport")
	assert.NotSame(t, http.DefaultTransport, transportOf(&http.Client{}))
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

	_, status = recording(&http.Client{})
	assert.Same(t, defaultTransport(), status.next, "not http.DefaultTransport")
}

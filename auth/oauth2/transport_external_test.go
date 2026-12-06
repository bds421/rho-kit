package oauth2_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/auth/oauth2/v2"
	"github.com/bds421/rho-kit/auth/oauth2/v2/oauth2test"
)

// A client injected without a transport sends discovery, the token
// exchange and the key fetch through the bounded shared transport, never
// through http.DefaultTransport, and the caller's client is not changed.
func TestInjectedClientWithoutATransportUsesTheBoundedTransport(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	iss.SetClaims(map[string]any{"sub": "abc"})
	// The test issuer's transport trusts its certificate; counting it
	// shows each request that the bounded default transport carries.
	counting := &countingTransport{next: iss.Client().Transport}
	defer oauth2.SwapDefaultTransport(counting)()

	callers := &http.Client{Timeout: 30 * time.Second}
	flow, err := oauth2.NewFlow(oauth2.NewMemoryStateStore(), oauth2.WithFlowHTTPClient(callers))
	require.NoError(t, err)
	assert.Nil(t, callers.Transport, "the caller's client is not changed")
	stored := oauth2.StoredHTTPClient(flow)
	assert.Same(t, counting, stored.Transport)
	assert.Equal(t, 30*time.Second, stored.Timeout)

	cfg := flowConfig(iss, "s3cret")
	callback := flowSignIn(t, iss, flow, oauth2.StartRequest{Config: cfg, Key: "p1"})
	_, err = flow.Finish(httptest.NewRecorder(), callback, resolverFor(cfg))
	require.NoError(t, err, "discovery and the token exchange")
	signIn, keyFetches := counting.n.Load(), iss.KeyFetches()
	assert.GreaterOrEqual(t, signIn, int64(2))

	_, err = flow.VerifyLogoutToken(context.Background(), oauth2.Config{Issuer: iss.URL(), ClientID: "app", RedirectURL: flowCallback},
		iss.LogoutToken(t, map[string]any{"sub": "abc"}))
	require.NoError(t, err)
	assert.Equal(t, keyFetches+1, iss.KeyFetches(), "the logout key set fetched once")
	assert.Greater(t, counting.n.Load(), signIn, "the key fetch")

	fake := newFakeIssuer(t, "test-client")
	before := counting.n.Load()
	client, err := oauth2.NewClient(context.Background(),
		oauth2.Config{Issuer: fake.server.URL, ClientID: "test-client", RedirectURL: "https://app.example.com/oauth/callback"},
		oauth2.WithSessionStore(oauth2.NewMemorySessionStore()), oauth2.WithStateStore(oauth2.NewMemoryStateStore()),
		oauth2.WithInsecureCookie(), oauth2.WithHTTPClient(callers))
	require.NoError(t, err)
	assert.Greater(t, counting.n.Load(), before, "the Client's discovery")
	assert.Same(t, counting, oauth2.StoredHTTPClient(client).Transport, "its exchange, refresh and JWKS requests")

	connector, err := oauth2.NewConnector(oauth2.NewMemoryStateStore(), oauth2.WithConnectorHTTPClient(callers))
	require.NoError(t, err)
	assert.Same(t, counting, oauth2.StoredHTTPClient(connector).Transport, "token and refresh requests")
}

package oauth2_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	xoauth2 "golang.org/x/oauth2"

	"github.com/bds421/rho-kit/auth/oauth2/v2"
	"github.com/bds421/rho-kit/auth/oauth2/v2/oauth2test"
	"github.com/bds421/rho-kit/core/v2/secret"
)

const connectorResource = "https://mcp.example.com/mcp"

func connectorProvider(iss *oauth2test.Issuer, clientSecret string) oauth2.Provider {
	p := oauth2.Provider{
		Issuer: iss.URL(), AuthURL: iss.URL() + "/authorize", TokenURL: iss.URL() + "/token",
		ClientID: "app", RedirectURL: flowCallback, Scopes: []string{"files.read"}, Resource: connectorResource,
	}
	if clientSecret != "" {
		p.ClientSecret = secret.NewFromString(clientSecret)
	}
	return p
}

func newConnector(t *testing.T, iss *oauth2test.Issuer, opts ...oauth2.ConnectorOption) *oauth2.Connector {
	t.Helper()
	c, err := oauth2.NewConnector(oauth2.NewMemoryStateStore(), append([]oauth2.ConnectorOption{oauth2.WithConnectorHTTPClient(iss.Client())}, opts...)...)
	require.NoError(t, err)
	return c
}

// connectorAnswer starts a sign-in and follows the server's redirect,
// returning the authorization URL and the answer.
func connectorAnswer(t *testing.T, iss *oauth2test.Issuer, c *oauth2.Connector, p oauth2.Provider) (*url.URL, oauth2.Answer) {
	t.Helper()
	authURL, err := c.Start(t.Context(), oauth2.ConnectStart{Provider: p, Binding: "user-1/session-1", Data: "connection-7"})
	require.NoError(t, err)
	noFollow := iss.Client()
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noFollow.Get(authURL)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusFound, resp.StatusCode)
	back, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	asked, err := url.Parse(authURL)
	require.NoError(t, err)
	return asked, oauth2.AnswerFrom(back.Query())
}

func resolveTo(p oauth2.Provider) oauth2.ProviderResolver {
	return func(_ context.Context, data string) (oauth2.Provider, error) {
		if data != "connection-7" {
			return oauth2.Provider{}, errors.New("unknown connection")
		}
		return p, nil
	}
}

func TestConnector_PublicClientSignsInWithPKCEAndResource(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "", flowCallback)
	iss.SendIssuer(true)
	c := newConnector(t, iss)
	p := connectorProvider(iss, "")
	p.IssParameter = true

	asked, answer := connectorAnswer(t, iss, c, p)
	q := asked.Query()
	assert.Equal(t, "S256", q.Get("code_challenge_method"))
	assert.NotEmpty(t, q.Get("code_challenge"))
	assert.Equal(t, connectorResource, q.Get("resource"))
	assert.Equal(t, "files.read", q.Get("scope"))

	got, err := c.Finish(t.Context(), "user-1/session-1", answer, resolveTo(p))
	require.NoError(t, err)
	assert.Equal(t, "connection-7", got.Data)
	assert.NotEmpty(t, got.Token.AccessToken)
	assert.NotEmpty(t, got.Token.RefreshToken)
	assert.Equal(t, connectorResource, iss.Resource())

	_, err = c.Finish(t.Context(), "user-1/session-1", answer, resolveTo(p))
	assert.ErrorIs(t, err, oauth2.ErrStateNotFound, "a state is taken once")
}

func TestConnector_ConfidentialClient(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	c := newConnector(t, iss)
	p := connectorProvider(iss, "s3cret")
	p.AuthStyle = xoauth2.AuthStyleInHeader
	_, answer := connectorAnswer(t, iss, c, p)
	_, err := c.Finish(t.Context(), "user-1/session-1", answer, resolveTo(p))
	require.NoError(t, err)

	_, answer = connectorAnswer(t, iss, c, p)
	wrong := connectorProvider(iss, "other")
	wrong.AuthStyle = xoauth2.AuthStyleInHeader
	_, err = c.Finish(t.Context(), "user-1/session-1", answer, resolveTo(wrong))
	assert.ErrorIs(t, err, oauth2.ErrCodeExchange)
	var cause *oauth2.ExchangeError
	require.ErrorAs(t, err, &cause)
	assert.Equal(t, oauth2.ExchangeError{Status: http.StatusUnauthorized, Code: "invalid_client"}, *cause)
}

func TestConnector_RefusesWhatItDidNotStart(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "", flowCallback)
	now := time.Now()
	c := newConnector(t, iss, oauth2.WithConnectorClock(func() time.Time { return now }), oauth2.WithConnectorStateTTL(time.Minute))
	p := connectorProvider(iss, "")

	_, answer := connectorAnswer(t, iss, c, p)
	_, err := c.Finish(t.Context(), "user-2/session-9", answer, resolveTo(p))
	assert.ErrorIs(t, err, oauth2.ErrStateMismatch, "another caller's sign-in")
	_, err = c.Finish(t.Context(), "user-1/session-1", answer, resolveTo(p))
	assert.ErrorIs(t, err, oauth2.ErrStateNotFound, "a refused answer used its state")

	_, err = c.Finish(t.Context(), "user-1/session-1", oauth2.Answer{State: "forged", Code: "x"}, resolveTo(p))
	assert.ErrorIs(t, err, oauth2.ErrStateNotFound)

	_, answer = connectorAnswer(t, iss, c, p)
	now = now.Add(2 * time.Minute)
	_, err = c.Finish(t.Context(), "user-1/session-1", answer, resolveTo(p))
	assert.ErrorIs(t, err, oauth2.ErrStateNotFound, "expired")

	iss.Deny(true)
	_, answer = connectorAnswer(t, iss, c, p)
	_, err = c.Finish(t.Context(), "user-1/session-1", answer, resolveTo(p))
	assert.ErrorIs(t, err, oauth2.ErrProviderError)
}

func TestConnector_RefusesAnotherIssuer(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "", flowCallback)
	c := newConnector(t, iss)
	p := connectorProvider(iss, "")
	p.IssParameter = true

	for name, tamper := range map[string]func(*oauth2.Answer, *oauth2.Provider){
		"missing where announced": func(*oauth2.Answer, *oauth2.Provider) {},
		"another in the answer":   func(a *oauth2.Answer, _ *oauth2.Provider) { a.Iss = "https://evil.example.com" },
		"another resolved": func(a *oauth2.Answer, q *oauth2.Provider) {
			a.Iss, q.Issuer = "https://evil.example.com", "https://evil.example.com"
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, answer := connectorAnswer(t, iss, c, p)
			resolved := p
			tamper(&answer, &resolved)
			_, err := c.Finish(t.Context(), "user-1/session-1", answer, resolveTo(resolved))
			assert.ErrorIs(t, err, oauth2.ErrIssuerMismatch)
		})
	}

	unannounced := connectorProvider(iss, "")
	_, answer := connectorAnswer(t, iss, c, unannounced)
	answer.Iss = "https://evil.example.com"
	_, err := c.Finish(t.Context(), "user-1/session-1", answer, resolveTo(unannounced))
	assert.ErrorIs(t, err, oauth2.ErrIssuerMismatch, "an iss sent unannounced still counts")
}

func TestNewConnector_RefusesBadConfiguration(t *testing.T) {
	_, err := oauth2.NewConnector(nil)
	require.Error(t, err)
	_, err = oauth2.NewConnector(oauth2.NewMemoryStateStore(), oauth2.WithConnectorStateTTL(0))
	require.Error(t, err)
	c, err := oauth2.NewConnector(oauth2.NewMemoryStateStore())
	require.NoError(t, err)
	_, err = c.Start(t.Context(), oauth2.ConnectStart{Provider: oauth2.Provider{ClientID: "app"}, Binding: "b"})
	require.Error(t, err)
	_, err = c.Start(t.Context(), oauth2.ConnectStart{Provider: oauth2.Provider{AuthURL: "a", TokenURL: "t", ClientID: "c", RedirectURL: "r"}})
	require.Error(t, err, "a binding is required")
}

// tokenStore keeps one grant's token behind a lock, as a row lock would.
type tokenStore struct {
	lock    sync.Mutex
	mu      sync.Mutex
	token   *xoauth2.Token
	fail    error
	renewal bool
}

func (s *tokenStore) Token(context.Context) (*xoauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token, nil
}

func (s *tokenStore) UpdateToken(ctx context.Context, update func(*xoauth2.Token) (*xoauth2.Token, error)) (*xoauth2.Token, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.fail != nil {
		return nil, s.fail
	}
	stored, _ := s.Token(ctx)
	next, err := update(stored)
	if err != nil || next == nil {
		return stored, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = next
	return next, nil
}

// renewingStore also asks for renewal of a valid token.
type renewingStore struct{ *tokenStore }

func (s renewingStore) RenewalDue(*xoauth2.Token) bool { return s.renewal }

// signedIn returns a connector, its provider and a store holding the
// tokens of a finished sign-in.
func signedIn(t *testing.T, iss *oauth2test.Issuer, opts ...oauth2.ConnectorOption) (*oauth2.Connector, oauth2.Provider, *tokenStore) {
	t.Helper()
	c := newConnector(t, iss, opts...)
	p := connectorProvider(iss, "")
	_, answer := connectorAnswer(t, iss, c, p)
	got, err := c.Finish(t.Context(), "user-1/session-1", answer, resolveTo(p))
	require.NoError(t, err)
	return c, p, &tokenStore{token: got.Token}
}

func TestConnector_FreshRefreshesAheadOfExpiryOnly(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "", flowCallback)
	c, p, store := signedIn(t, iss, oauth2.WithConnectorRefreshAhead(time.Minute))
	current := store.token

	same, err := c.Fresh(t.Context(), p, current, store)
	require.NoError(t, err)
	assert.Same(t, current, same)
	assert.Zero(t, iss.Refreshes())

	current.Expiry = time.Now().Add(30 * time.Second)
	fresh, err := c.Fresh(t.Context(), p, current, store)
	require.NoError(t, err)
	assert.NotEqual(t, current.AccessToken, fresh.AccessToken)
	assert.NotEqual(t, current.RefreshToken, fresh.RefreshToken, "the server rotates")
	assert.Same(t, fresh, store.token)
	assert.Equal(t, 1, iss.Refreshes())
	assert.Equal(t, connectorResource, iss.Resource(), "the refresh names the resource")
}

func TestConnector_FreshKeepsTheRefreshTokenWithoutANewOne(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "", flowCallback)
	iss.OmitRefreshToken(true)
	c, p, store := signedIn(t, iss)
	p.Resource = ""
	current := store.token
	current.Expiry = time.Now()
	fresh, err := c.Fresh(t.Context(), p, current, store)
	require.NoError(t, err)
	assert.Equal(t, current.RefreshToken, fresh.RefreshToken)
	assert.Empty(t, iss.Resource())
}

func TestConnector_FreshRefreshesOnceAcrossCallers(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "", flowCallback)
	c, p, store := signedIn(t, iss)
	store.token.Expiry = time.Now()
	current := store.token

	var wg sync.WaitGroup
	tokens := make([]*xoauth2.Token, 4)
	for i := range tokens {
		wg.Go(func() {
			tok, err := c.Fresh(context.Background(), p, current, store)
			assert.NoError(t, err)
			tokens[i] = tok
		})
	}
	wg.Wait()
	assert.Equal(t, 1, iss.Refreshes(), "the rotating refresh token is redeemed once")
	for _, tok := range tokens {
		assert.Equal(t, tokens[0].AccessToken, tok.AccessToken)
	}
}

func TestConnector_FreshFailures(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "", flowCallback)
	c, p, store := signedIn(t, iss)
	current := *store.token
	current.Expiry = time.Now()
	current.RefreshToken = "unknown"
	store.token = &current
	_, err := c.Fresh(t.Context(), p, &current, store)
	require.ErrorIs(t, err, oauth2.ErrGrantRefused)

	p.TokenURL = "https://127.0.0.1:1/token"
	store.token = &current
	_, err = c.Fresh(t.Context(), p, &current, store)
	require.ErrorIs(t, err, oauth2.ErrTokenRefresh)
}

func TestConnector_FreshUsesTokensStoredMeanwhile(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "", flowCallback)
	c, p, store := signedIn(t, iss)
	current := *store.token
	current.Expiry = time.Now()
	other := &xoauth2.Token{AccessToken: "stored-by-another", RefreshToken: "r", Expiry: time.Now().Add(time.Hour)}
	store.token, store.fail = other, errors.New("lock wait timed out")

	got, err := c.Fresh(t.Context(), p, &current, store)
	require.NoError(t, err)
	assert.Same(t, other, got)

	store.token = &current
	_, err = c.Fresh(t.Context(), p, &current, store)
	require.ErrorIs(t, err, store.fail, "nothing stored meanwhile: the failure")
}

func TestConnector_FreshRenewsWhenTheStoreAsks(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "", flowCallback)
	c, p, store := signedIn(t, iss)
	renewing := renewingStore{store}
	current := store.token
	_, err := c.Fresh(t.Context(), p, current, renewing)
	require.NoError(t, err)
	assert.Zero(t, iss.Refreshes())

	store.renewal = true
	fresh, err := c.Fresh(t.Context(), p, current, renewing)
	require.NoError(t, err)
	assert.NotEqual(t, current.AccessToken, fresh.AccessToken)
	assert.Equal(t, 1, iss.Refreshes())
}

func TestConnector_FreshRefusalIsAFinal4xx(t *testing.T) {
	for status, want := range map[int]error{
		http.StatusBadRequest: oauth2.ErrGrantRefused, http.StatusUnauthorized: oauth2.ErrGrantRefused,
		http.StatusRequestTimeout: oauth2.ErrTokenRefresh, http.StatusTooManyRequests: oauth2.ErrTokenRefresh,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			}))
			t.Cleanup(endpoint.Close)
			c, err := oauth2.NewConnector(oauth2.NewMemoryStateStore(), oauth2.WithConnectorHTTPClient(endpoint.Client()))
			require.NoError(t, err)
			p := oauth2.Provider{AuthURL: endpoint.URL, TokenURL: endpoint.URL, ClientID: "app", RedirectURL: flowCallback}
			current := &xoauth2.Token{AccessToken: "a", RefreshToken: "r", Expiry: time.Now()}
			_, err = c.Fresh(t.Context(), p, current, &tokenStore{token: current})
			require.ErrorIs(t, err, want)
		})
	}
}

func TestConnector_AuthParamsJoinTheAuthorizationRequest(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "", flowCallback)
	c := newConnector(t, iss)
	p := connectorProvider(iss, "")
	p.AuthParams = url.Values{"access_type": {"offline"}, "prompt": {"consent"}}

	asked, answer := connectorAnswer(t, iss, c, p)
	q := asked.Query()
	assert.Equal(t, "offline", q.Get("access_type"))
	assert.Equal(t, "consent", q.Get("prompt"))
	assert.Equal(t, "S256", q.Get("code_challenge_method"))
	assert.Equal(t, iss.URL()+"/authorize", asked.Scheme+"://"+asked.Host+asked.Path)

	_, err := c.Finish(t.Context(), "user-1/session-1", answer, resolveTo(p))
	require.NoError(t, err)
}

func TestConnector_AuthParamsCannotReplaceTheFlows(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "", flowCallback)
	c := newConnector(t, iss)
	for _, name := range []string{"state", "Code_Challenge", "redirect_uri", "client_id", "response_type", "scope", "resource", "code_challenge_method"} {
		p := connectorProvider(iss, "")
		p.AuthParams = url.Values{name: {"x"}}
		_, err := c.Start(t.Context(), oauth2.ConnectStart{Provider: p, Binding: "user-1/session-1"})
		assert.Error(t, err, name)
	}
}

// A refused exchange names the token endpoint's status and error value,
// or that no answer came, and nothing else of the answer or the request.
func TestConnector_ExchangeErrorNamesTheAnswerOnly(t *testing.T) {
	for name, c := range map[string]struct {
		answer func(http.ResponseWriter)
		want   oauth2.ExchangeError
	}{
		"a used code": {func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"code abc123 was redeemed","error_uri":"https://example.com/e"}`))
		}, oauth2.ExchangeError{Status: http.StatusBadRequest, Code: "invalid_grant"}},
		"a server error without a body": {func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadGateway)
		}, oauth2.ExchangeError{Status: http.StatusBadGateway}},
		"an answer without a token": {func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token_type":"Bearer"}`))
		}, oauth2.ExchangeError{Status: http.StatusOK}},
		"an error value outside the syntax": {func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid grant <script>"}`))
		}, oauth2.ExchangeError{Status: http.StatusBadRequest}},
		"no answer": {nil, oauth2.ExchangeError{}},
	} {
		t.Run(name, func(t *testing.T) {
			iss := oauth2test.NewIssuer(t, "app", "", flowCallback)
			tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { c.answer(w) }))
			if c.answer == nil {
				tokens.Close()
			} else {
				t.Cleanup(tokens.Close)
			}
			conn := newConnector(t, iss, oauth2.WithConnectorHTTPClient(&http.Client{Timeout: 5 * time.Second}))
			p := connectorProvider(iss, "")
			_, answer := connectorAnswer(t, iss, conn, p)
			p.TokenURL = tokens.URL + "/token"
			_, err := conn.Finish(t.Context(), "user-1/session-1", answer, resolveTo(p))
			require.ErrorIs(t, err, oauth2.ErrCodeExchange)
			var cause *oauth2.ExchangeError
			require.ErrorAs(t, err, &cause)
			assert.Equal(t, c.want, *cause)
			for _, leak := range []string{answer.Code, "abc123", "example.com/e", "script"} {
				assert.NotContains(t, err.Error(), leak)
			}
		})
	}
}

package oauth2

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	xoauth2 "golang.org/x/oauth2"

	"github.com/bds421/rho-kit/core/v2/redact"
	"github.com/bds421/rho-kit/core/v2/secret"
)

// Connector runs the authorization code flow with PKCE (S256) of an
// application that is the OAuth client of a third party, to call its API on
// a person's behalf: an MCP server, a meeting tool, a calendar. It signs
// nobody in (no OpenID Connect, no ID token) and holds no tokens; the caller
// stores the tokens [Connector.Finish] returns and keeps them fresh with
// [Connector.Fresh].
//
// The [Provider] is given per call, so authorization servers found by
// discovery at runtime (RFC 8414, RFC 9728) work as well as fixed ones.
// Pending sign-ins live in a [StateStore] (auth/oauth2/redis, or one of the
// caller's own, such as a Postgres table); each is bound to a caller key and
// taken once. Connector is safe for concurrent use.
type Connector struct {
	state        StateStore
	httpClient   *http.Client
	stateTTL     time.Duration
	refreshAhead time.Duration
	now          func() time.Time
}

// ConnectorOption configures a [Connector].
type ConnectorOption func(*Connector)

// WithConnectorHTTPClient sets the client for token requests, for example
// one whose dialer refuses private addresses (the egress guard is the
// injected client's transport). A client without a transport gets the
// module's bounded shared transport (dial and TLS handshake timeouts, idle
// limits, proxy from the environment) and keeps its own Timeout,
// CheckRedirect and Jar. Default: a 10-second timeout on that transport.
func WithConnectorHTTPClient(c *http.Client) ConnectorOption {
	return func(cn *Connector) { cn.httpClient = c }
}

// WithConnectorStateTTL bounds how long a started sign-in may take (default
// 10 minutes).
func WithConnectorStateTTL(d time.Duration) ConnectorOption {
	return func(cn *Connector) { cn.stateTTL = d }
}

// WithConnectorRefreshAhead sets how long before its expiry an access token
// counts as stale and is refreshed (default one minute).
func WithConnectorRefreshAhead(d time.Duration) ConnectorOption {
	return func(cn *Connector) { cn.refreshAhead = d }
}

// WithConnectorClock replaces time.Now, for tests.
func WithConnectorClock(now func() time.Time) ConnectorOption {
	return func(cn *Connector) { cn.now = now }
}

// NewConnector returns a Connector keeping its pending sign-ins in state.
// Use a shared store when several replicas serve the callback.
func NewConnector(state StateStore, opts ...ConnectorOption) (*Connector, error) {
	if state == nil {
		return nil, errors.New("oauth2: NewConnector requires a StateStore")
	}
	c := &Connector{state: state, stateTTL: 10 * time.Minute, refreshAhead: time.Minute, now: time.Now}
	for _, opt := range opts {
		if opt == nil {
			return nil, errors.New("oauth2: connector option must not be nil")
		}
		opt(c)
	}
	c.httpClient = boundedClient(c.httpClient)
	if c.stateTTL <= 0 || c.refreshAhead < 0 || c.now == nil {
		return nil, errors.New("oauth2: connector state TTL must be positive, refresh ahead not negative")
	}
	return c, nil
}

// Provider is the authorization server a [Connector] is the client of.
type Provider struct {
	// Issuer is the authorization server's issuer identifier (RFC 8414), or
	// empty when it publishes none. An answer naming another issuer in its
	// iss parameter is refused (RFC 9207).
	Issuer string
	// IssParameter says the server always sends iss with its answer
	// (authorization_response_iss_parameter_supported); an answer without
	// it is then refused.
	IssParameter bool
	// AuthURL and TokenURL are the authorization and token endpoints.
	AuthURL  string
	TokenURL string
	// ClientID is the application's client identifier at the server.
	ClientID string
	// ClientSecret is a confidential client's secret, nil for a public
	// client, which then sends its client_id in the form.
	ClientSecret *secret.String
	// AuthStyle is how a confidential client authenticates at the token
	// endpoint. The zero value tries the Authorization header, then the
	// form.
	AuthStyle xoauth2.AuthStyle
	// RedirectURL is the application's registered callback URL.
	RedirectURL string
	// Scopes are requested at the authorization endpoint, when any.
	Scopes []string
	// Resource is the resource indicator (RFC 8707) sent with the
	// authorization, token and refresh requests, when set; MCP requires it.
	Resource string
	// AuthParams are further parameters of the authorization request that
	// the server needs, such as access_type=offline for a refresh token.
	// They cannot replace the flow's own (response_type, client_id,
	// redirect_uri, scope, state, code_challenge, code_challenge_method,
	// resource): a Provider naming one of those is refused.
	AuthParams url.Values
}

// flowParams are the authorization request's parameters the Connector
// sets itself.
var flowParams = []string{
	"response_type", "client_id", "redirect_uri", "scope", "state", "code_challenge", "code_challenge_method", "resource",
}

func (p Provider) check() error {
	if p.AuthURL == "" || p.TokenURL == "" || p.ClientID == "" || p.RedirectURL == "" {
		return errors.New("oauth2: Provider needs AuthURL, TokenURL, ClientID and RedirectURL")
	}
	for name := range p.AuthParams {
		if slices.Contains(flowParams, strings.ToLower(name)) {
			return fmt.Errorf("oauth2: Provider.AuthParams may not set the flow's %q", name)
		}
	}
	return nil
}

// authURL is the authorization URL with AuthParams added.
func (p Provider) authURL(state string, opts ...xoauth2.AuthCodeOption) (string, error) {
	raw := p.config().AuthCodeURL(state, opts...)
	if len(p.AuthParams) == 0 {
		return raw, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("oauth2: authorization URL: %w", err)
	}
	q := u.Query()
	for name, values := range p.AuthParams {
		for _, v := range values {
			q.Add(name, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (p Provider) config() *xoauth2.Config {
	cfg := &xoauth2.Config{
		ClientID:    p.ClientID,
		RedirectURL: p.RedirectURL,
		Scopes:      p.Scopes,
		Endpoint:    xoauth2.Endpoint{AuthURL: p.AuthURL, TokenURL: p.TokenURL, AuthStyle: p.AuthStyle},
	}
	if p.ClientSecret != nil && !p.ClientSecret.IsEmpty() {
		cfg.ClientSecret = p.ClientSecret.RevealString()
	} else {
		cfg.Endpoint.AuthStyle = xoauth2.AuthStyleInParams
	}
	return cfg
}

// resource is the resource indicator option, or none.
func (p Provider) resource() []xoauth2.AuthCodeOption {
	if p.Resource == "" {
		return nil
	}
	return []xoauth2.AuthCodeOption{xoauth2.SetAuthURLParam("resource", p.Resource)}
}

// ConnectStart is one sign-in to begin.
type ConnectStart struct {
	// Provider is the authorization server to sign in at.
	Provider Provider
	// Binding is the caller key the answer must come back with, such as the
	// user and browser session that start the sign-in. Required.
	Binding string
	// Data is kept with the state and given to the [ProviderResolver] and
	// back in [Connected], for example which connection the sign-in makes
	// and the endpoints discovery found. Keep it small; it holds no secret.
	Data string
}

// Start begins a sign-in: it stores state and PKCE verifier with the binding
// and the data, and returns the authorization URL the browser goes to (the
// code flow with the S256 challenge, the resource indicator when set, and
// the provider's AuthParams).
func (c *Connector) Start(ctx context.Context, req ConnectStart) (string, error) {
	if err := req.Provider.check(); err != nil {
		return "", err
	}
	if req.Binding == "" {
		return "", errors.New("oauth2: ConnectStart needs a Binding")
	}
	state, err := generateRandomToken()
	if err != nil {
		return "", err
	}
	verifier := xoauth2.GenerateVerifier()
	entry := StateEntry{
		CodeVerifier: verifier, CreatedAt: c.now(), Key: req.Binding, Data: req.Data, Issuer: req.Provider.Issuer,
	}
	if err := c.state.Put(ctx, state, entry, c.stateTTL); err != nil {
		return "", redact.WrapError("oauth2: store state", err)
	}
	opts := append([]xoauth2.AuthCodeOption{xoauth2.S256ChallengeOption(verifier)}, req.Provider.resource()...)
	return req.Provider.authURL(state, opts...)
}

// Answer is what the authorization server sent back to the callback.
type Answer struct {
	State string
	Code  string
	// Iss is the RFC 9207 iss parameter, empty when none was sent.
	Iss string
	// Error is the OAuth error parameter, empty on success.
	Error string
}

// AnswerFrom reads an [Answer] from the callback's query.
func AnswerFrom(q url.Values) Answer {
	return Answer{State: q.Get("state"), Code: q.Get("code"), Iss: q.Get("iss"), Error: q.Get("error")}
}

// ProviderResolver returns the provider a sign-in started with, from the
// [ConnectStart.Data] it stored, for example with its client secret looked
// up again. An error ends the sign-in and is returned by [Connector.Finish]
// as it is.
type ProviderResolver func(ctx context.Context, data string) (Provider, error)

// Connected is a finished sign-in: the data it started with and the tokens.
type Connected struct {
	Data  string
	Token *xoauth2.Token
}

// Finish completes a sign-in: it takes the answer's state once, checks it
// is bound to binding and unexpired, that the answer carries a code and
// comes from the issuer the sign-in started with (RFC 9207: an iss naming
// another issuer, or none where the provider announces one, is refused
// before the code goes anywhere), and exchanges the code with the PKCE
// verifier and the resource indicator. Its errors are [ErrStateNotFound]
// (unknown, used or expired), [ErrStateMismatch] (another caller's),
// [ErrProviderError], [ErrIssuerMismatch] and [ErrCodeExchange], or the
// resolver's. Only [ErrCodeExchange] carries what the server said: an
// [ExchangeError] with its status and error value, nothing else.
func (c *Connector) Finish(ctx context.Context, binding string, a Answer, resolve ProviderResolver) (Connected, error) {
	if resolve == nil {
		return Connected{}, errors.New("oauth2: Finish requires a ProviderResolver")
	}
	entry, err := takeState(ctx, c.state, a.State)
	if err != nil {
		return Connected{}, err
	}
	switch {
	case binding == "" || subtle.ConstantTimeCompare([]byte(binding), []byte(entry.Key)) != 1:
		return Connected{}, ErrStateMismatch
	case c.now().Sub(entry.CreatedAt) > c.stateTTL:
		return Connected{}, ErrStateNotFound
	case a.Error != "" || a.Code == "":
		return Connected{}, ErrProviderError
	}
	p, err := resolve(ctx, entry.Data)
	if err != nil {
		return Connected{}, err
	}
	if err := p.check(); err != nil {
		return Connected{}, err
	}
	if p.Issuer != entry.Issuer || (a.Iss != p.Issuer && (p.IssParameter || a.Iss != "")) {
		return Connected{}, ErrIssuerMismatch
	}
	opts := append([]xoauth2.AuthCodeOption{xoauth2.VerifierOption(entry.CodeVerifier)}, p.resource()...)
	client, answered := recording(c.httpClient)
	tok, err := p.config().Exchange(context.WithValue(ctx, xoauth2.HTTPClient, client), a.Code, opts...)
	if err != nil || !bearer(tok) {
		return Connected{}, answered.failed(err)
	}
	return Connected{Data: entry.Data, Token: tok}, nil
}

// bearer reports whether tok is a bearer access token.
func bearer(tok *xoauth2.Token) bool {
	return tok != nil && tok.AccessToken != "" && strings.EqualFold(tok.Type(), "bearer")
}

// takeState consumes a single-use state: atomically when the store can
// ([StateStore] with Take), else Get then Delete, refusing a state whose
// Delete failed, since it could be replayed.
func takeState(ctx context.Context, store StateStore, state string) (StateEntry, error) {
	if state == "" {
		return StateEntry{}, ErrStateNotFound
	}
	if taker, ok := store.(stateTaker); ok {
		return taker.Take(ctx, state)
	}
	entry, err := store.Get(ctx, state)
	if err != nil {
		return StateEntry{}, err
	}
	if err := store.Delete(ctx, state); err != nil {
		return StateEntry{}, redact.WrapError("oauth2: delete state", err)
	}
	return entry, nil
}

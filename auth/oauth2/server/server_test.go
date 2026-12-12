package server_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bds421/rho-kit/auth/oauth2/server/v2"
)

const (
	issuer   = "https://as.example.com"
	resource = "https://as.example.com/mcp"
	redirect = "https://app.example.com/callback"
)

// grants is the application's side in tests.
type grants struct {
	mu    sync.Mutex
	live  map[string]server.Grant
	ended map[string]server.EndReason
}

func (g *grants) Live(_ context.Context, id, _ string, now time.Time) (server.Grant, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	gr, ok := g.live[id]
	if !ok || !now.Before(gr.ExpiresAt) {
		return server.Grant{}, server.ErrGrantEnded
	}
	return gr, nil
}

func (g *grants) End(_ context.Context, id string, reason server.EndReason) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.live[id]; ok {
		delete(g.live, id)
		g.ended[id] = reason
	}
	return nil
}

func (g *grants) endedBy(id string) server.EndReason {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ended[id]
}

type world struct {
	s      *server.Server
	store  *server.MemoryStore
	grants *grants
	now    time.Time
}

func newWorld(t *testing.T, opts ...server.Option) *world {
	t.Helper()
	w := &world{store: server.NewMemoryStore(), now: time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)}
	w.grants = &grants{live: map[string]server.Grant{}, ended: map[string]server.EndReason{}}
	opts = append([]server.Option{server.WithClock(func() time.Time { return w.now })}, opts...)
	s, err := server.New(server.Config{
		Issuer: issuer, Resource: resource, AuthorizationEndpoint: issuer + "/connect", TokenEndpoint: issuer + "/oauth/token",
		RevocationEndpoint: issuer + "/oauth/revoke", RegistrationEndpoint: issuer + "/oauth/register", Scopes: []string{"chat:read", "chat:write"},
		AccessPrefix: "t_oat_", RefreshPrefix: "t_ort_", CodePrefix: "t_oac_", ClientSecretPrefix: "t_ocs_",
	}, w.store, w.grants, opts...)
	if err != nil {
		t.Fatal(err)
	}
	w.s = s
	if err := w.store.SaveClient(t.Context(), server.Client{ID: "app", Name: "App", RedirectURIs: []string{redirect}, Source: server.SourceRegistered}); err != nil {
		t.Fatal(err)
	}
	if err := w.store.SaveClient(t.Context(), server.Client{ID: "other", Name: "Other", RedirectURIs: []string{"https://other.example.com/cb"}, Source: server.SourceRegistered}); err != nil {
		t.Fatal(err)
	}
	return w
}

func verifier(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// code runs the authorization request for client app and approves it as
// grant g; it returns the code and its verifier.
func (w *world) code(t *testing.T, grant string) (string, string) {
	t.Helper()
	v := verifier(t)
	req, err := w.s.Authorize(t.Context(), url.Values{
		"response_type": {"code"}, "client_id": {"app"}, "redirect_uri": {redirect}, "state": {"s1"},
		"code_challenge": {server.S256(v)}, "code_challenge_method": {"S256"}, "resource": {resource}, "scope": {"chat:write chat:read chat:read"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(req.Scopes, []string{"chat:read", "chat:write"}) {
		t.Fatalf("scopes %v", req.Scopes)
	}
	w.grants.live[grant] = server.Grant{ID: grant, Scopes: []string{"chat:read"}, ExpiresAt: w.now.Add(90 * 24 * time.Hour)}
	to, err := w.s.Approve(t.Context(), req, grant, "request-1")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(to)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("state") != "s1" || q.Get("iss") != issuer || q.Get("code") == "" {
		t.Fatalf("redirect %s lacks state, iss or code", to)
	}
	return q.Get("code"), v
}

func (w *world) exchange(t *testing.T, client, code, v string) (server.Tokens, error) {
	t.Helper()
	return w.s.Exchange(t.Context(), server.TokenRequest{GrantType: server.GrantCode, Code: code, CodeVerifier: v, ClientID: client, RedirectURI: redirect})
}

func (w *world) refresh(t *testing.T, refresh string) (server.Tokens, error) {
	t.Helper()
	return w.s.Exchange(t.Context(), server.TokenRequest{GrantType: server.GrantRefresh, RefreshToken: refresh, ClientID: "app"})
}

func invalidGrant(err error) bool {
	var perr *server.Error
	return errors.As(err, &perr) && perr.Code == server.CodeInvalidGrant
}

func TestACodeBecomesAnHourOfAccessAndARefreshToken(t *testing.T) {
	w := newWorld(t)
	code, v := w.code(t, "g1")
	got, err := w.exchange(t, "app", code, v)
	if err != nil || got.ExpiresIn != 3600 || got.Scope != "chat:read" || got.TokenType != "Bearer" {
		t.Fatalf("got %+v, %v", got, err)
	}
	tok, err := w.s.AccessToken(t.Context(), got.AccessToken)
	if err != nil || tok.GrantID != "g1" || tok.ClientID != "app" {
		t.Fatalf("access token stands for %+v, %v", tok, err)
	}
	w.now = w.now.Add(time.Hour)
	_, err = w.s.AccessToken(t.Context(), got.AccessToken)
	if !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("an access token over its hour: %v", err)
	}
}

func TestAWrongVerifierLeavesTheCodeForItsClient(t *testing.T) {
	w := newWorld(t)
	code, v := w.code(t, "g1")
	_, err := w.exchange(t, "app", code, verifier(t))
	if !invalidGrant(err) {
		t.Fatalf("wrong verifier: %v", err)
	}
	_, err = w.exchange(t, "app", code, v)
	if err != nil {
		t.Fatalf("the right verifier after a wrong one: %v", err)
	}
}

func TestACodeUsedTwiceByItsClientEndsTheGrant(t *testing.T) {
	w := newWorld(t)
	code, v := w.code(t, "g1")
	first, err := w.exchange(t, "app", code, v)
	if err != nil {
		t.Fatal(err)
	}
	_, err = w.exchange(t, "app", code, v)
	if !invalidGrant(err) || w.grants.endedBy("g1") != server.EndCodeReuse {
		t.Fatalf("second use: %v, ended by %q", err, w.grants.endedBy("g1"))
	}
	_, err = w.s.AccessToken(t.Context(), first.AccessToken)
	if !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("the first tokens outlive the grant: %v", err)
	}
}

func TestAnotherClientPresentingACodeEndsNothing(t *testing.T) {
	w := newWorld(t)
	code, v := w.code(t, "g1")
	if _, err := w.exchange(t, "app", code, v); err != nil {
		t.Fatal(err)
	}
	_, err := w.exchange(t, "other", code, v)
	if !invalidGrant(err) || w.grants.endedBy("g1") != "" {
		t.Fatalf("another client's replay: %v, ended by %q", err, w.grants.endedBy("g1"))
	}
}

func TestARefreshRetryWithinAMinuteGetsTheSameAnswer(t *testing.T) {
	w := newWorld(t)
	code, v := w.code(t, "g1")
	first, err := w.exchange(t, "app", code, v)
	if err != nil {
		t.Fatal(err)
	}
	second, err := w.refresh(t, first.RefreshToken)
	if err != nil || second.RefreshToken == first.RefreshToken {
		t.Fatalf("rotate: %+v, %v", second, err)
	}
	w.now = w.now.Add(30 * time.Second)
	retry, err := w.refresh(t, first.RefreshToken)
	if err != nil || retry.AccessToken != second.AccessToken || retry.RefreshToken != second.RefreshToken || retry.ExpiresIn != 3570 {
		t.Fatalf("retry: %+v, %v", retry, err)
	}
	if w.grants.endedBy("g1") != "" {
		t.Fatal("a retry ended the grant")
	}
}

func TestARefreshTokenUsedAfterTheGraceEndsTheGrant(t *testing.T) {
	w := newWorld(t)
	code, v := w.code(t, "g1")
	first, err := w.exchange(t, "app", code, v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.refresh(t, first.RefreshToken); err != nil {
		t.Fatal(err)
	}
	w.now = w.now.Add(61 * time.Second)
	_, err = w.refresh(t, first.RefreshToken)
	if !invalidGrant(err) || w.grants.endedBy("g1") != server.EndRefreshReuse {
		t.Fatalf("late reuse: %v, ended by %q", err, w.grants.endedBy("g1"))
	}
}

func TestRefreshingNeverOutlivesTheGrant(t *testing.T) {
	w := newWorld(t)
	code, v := w.code(t, "g1")
	first, err := w.exchange(t, "app", code, v)
	if err != nil {
		t.Fatal(err)
	}
	w.now = w.now.Add(90*24*time.Hour - 10*time.Minute)
	got, err := w.refresh(t, first.RefreshToken)
	if err != nil || got.ExpiresIn != 600 {
		t.Fatalf("near the end: %+v, %v", got, err)
	}
	w.now = w.now.Add(10 * time.Minute)
	_, err = w.refresh(t, got.RefreshToken)
	if !invalidGrant(err) {
		t.Fatalf("after the end: %v", err)
	}
}

func TestRevokingEndsOnlyTheClientsOwnGrant(t *testing.T) {
	w := newWorld(t)
	code, v := w.code(t, "g1")
	tokens, err := w.exchange(t, "app", code, v)
	if err != nil {
		t.Fatal(err)
	}
	err = w.s.Revoke(t.Context(), tokens.RefreshToken, "other", "")
	if err != nil || w.grants.endedBy("g1") != "" {
		t.Fatalf("another client revoked: %v, %q", err, w.grants.endedBy("g1"))
	}
	err = w.s.Revoke(t.Context(), tokens.AccessToken, "app", "")
	if err != nil || w.grants.endedBy("g1") != server.EndClient {
		t.Fatalf("own revoke: %v, %q", err, w.grants.endedBy("g1"))
	}
	_, err = w.refresh(t, tokens.RefreshToken)
	if !invalidGrant(err) {
		t.Fatalf("refresh after revoke: %v", err)
	}
}

func TestAuthorizeSendsErrorsBackOnlyToATrustedRedirect(t *testing.T) {
	w := newWorld(t)
	base := url.Values{"response_type": {"code"}, "client_id": {"app"}, "redirect_uri": {redirect}, "code_challenge_method": {"S256"}, "code_challenge": {server.S256(verifier(t))}}
	with := func(k, v string) url.Values {
		q := url.Values{}
		for key, vals := range base {
			q[key] = slices.Clone(vals)
		}
		q.Set(k, v)
		return q
	}
	for name, tc := range map[string]struct {
		q         url.Values
		untrusted server.Untrusted
		code      string
	}{
		"unknown client":    {q: with("client_id", "nobody"), untrusted: server.UntrustedClient},
		"unlisted redirect": {q: with("redirect_uri", "https://evil.example.com/cb"), untrusted: server.UntrustedRedirect},
		"no PKCE":           {q: with("code_challenge_method", "plain"), code: server.CodeInvalidRequest},
		"other resource":    {q: with("resource", "https://elsewhere.example.com/"), code: server.CodeInvalidTarget},
		"implicit":          {q: with("response_type", "token"), code: server.CodeUnsupportedResponse},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := w.s.Authorize(t.Context(), tc.q)
			var aerr *server.AuthorizeError
			if !errors.As(err, &aerr) {
				t.Fatalf("got %v", err)
			}
			if tc.untrusted != "" {
				if aerr.Redirect != "" || aerr.Untrusted != tc.untrusted {
					t.Fatalf("got %+v", aerr)
				}
				return
			}
			u, err := url.Parse(aerr.Redirect)
			if err != nil || u.Query().Get("error") != tc.code || u.Query().Get("iss") != issuer {
				t.Fatalf("redirect %q", aerr.Redirect)
			}
		})
	}
}

func TestAClosedGateStopsTheFlowButKeepsTheGrant(t *testing.T) {
	closed := false
	w := newWorld(t, server.WithClientGate(func(context.Context, server.Client) error {
		if closed {
			return server.ErrClosed
		}
		return nil
	}))
	code, v := w.code(t, "g1")
	tokens, err := w.exchange(t, "app", code, v)
	if err != nil {
		t.Fatal(err)
	}
	closed = true
	_, err = w.refresh(t, tokens.RefreshToken)
	var perr *server.Error
	if !errors.As(err, &perr) || perr.Code != server.CodeUnauthorizedClient || w.grants.endedBy("g1") != "" {
		t.Fatalf("closed: %v", err)
	}
	_, err = w.s.Authorize(t.Context(), url.Values{"client_id": {"app"}})
	var aerr *server.AuthorizeError
	if !errors.As(err, &aerr) || aerr.Untrusted != server.UntrustedClosed {
		t.Fatalf("authorize while closed: %v", err)
	}
}

func TestAConsentPageShowsTheHostTheCodeGoesTo(t *testing.T) {
	w := newWorld(t)
	if err := w.store.SaveClient(t.Context(), server.Client{ID: "two", Source: server.SourceDynamic, RedirectURIs: []string{"https://trusted.example.com/cb", "https://evil.example.com/cb"}}); err != nil {
		t.Fatal(err)
	}
	req, err := w.s.Authorize(t.Context(), url.Values{"response_type": {"code"}, "client_id": {"two"}, "redirect_uri": {"https://evil.example.com/cb"}, "code_challenge_method": {"S256"}, "code_challenge": {server.S256(verifier(t))}})
	if err != nil || req.ProvenHost() != "evil.example.com" {
		t.Fatalf("shown %q, %v", req.ProvenHost(), err)
	}
	req.RedirectURI = "https://elsewhere.example.com/cb"
	if _, _, err := w.s.NewCode(req, "g1", ""); err == nil {
		t.Fatal("a code for a redirect URI the client does not list")
	}
}

func TestAGrantWithoutAnEndGivesNoTokens(t *testing.T) {
	w := newWorld(t)
	code, v := w.code(t, "g1")
	w.grants.live["g1"] = server.Grant{ID: "g1", Scopes: []string{"chat:read"}}
	_, err := w.exchange(t, "app", code, v)
	if !invalidGrant(err) {
		t.Fatalf("got %v", err)
	}
}

func TestTheTokenRequestNamesTheRedirectOfTheCode(t *testing.T) {
	w := newWorld(t)
	code, v := w.code(t, "g1")
	_, err := w.s.Exchange(t.Context(), server.TokenRequest{GrantType: server.GrantCode, Code: code, CodeVerifier: v, ClientID: "app", RedirectURI: "https://app.example.com/other"})
	if !invalidGrant(err) {
		t.Fatalf("another redirect: %v", err)
	}
	_, err = w.s.Exchange(t.Context(), server.TokenRequest{GrantType: server.GrantCode, Code: code, CodeVerifier: v, ClientID: "app"})
	if err != nil {
		t.Fatalf("left out for the only redirect: %v", err)
	}
}

func TestNewRefusesAnIssuerThatOnlyLooksLocal(t *testing.T) {
	for _, issuer := range []string{"http://localhost.example.com", "http://localhostx", "https://as.example.com/?x=1", "as.example.com"} {
		_, err := server.New(server.Config{Issuer: issuer, Resource: resource, AuthorizationEndpoint: "x", TokenEndpoint: "y"}, server.NewMemoryStore(), &grants{})
		if err == nil {
			t.Errorf("%s accepted", issuer)
		}
	}
}

func TestSweepDeletesWhatIsOverAndUnclaimedClients(t *testing.T) {
	w := newWorld(t)
	if err := w.store.SaveClient(t.Context(), server.Client{ID: "lone", Source: server.SourceDynamic, RedirectURIs: []string{redirect}, CreatedAt: w.now}); err != nil {
		t.Fatal(err)
	}
	code, v := w.code(t, "g1")
	tokens, err := w.exchange(t, "app", code, v)
	if err != nil {
		t.Fatal(err)
	}
	w.now = w.now.Add(25 * time.Hour)
	n, err := w.s.Sweep(t.Context())
	if err != nil || n != 1 {
		t.Fatalf("swept %d, %v", n, err)
	}
	_, err = w.store.Token(t.Context(), server.Hash(tokens.AccessToken))
	if !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("an access token over its hour stays: %v", err)
	}
	_, err = w.store.Token(t.Context(), server.Hash(tokens.RefreshToken))
	if err != nil {
		t.Fatalf("a refresh token of a live grant went: %v", err)
	}
}

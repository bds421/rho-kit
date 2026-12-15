package oauth2_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bds421/rho-kit/auth/oauth2/v2"
	"github.com/bds421/rho-kit/auth/oauth2/v2/oauth2test"
	"github.com/bds421/rho-kit/core/v2/redact"
)

func TestFlow_VerifyLogoutToken(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	flow := newFlow(t, iss)
	cfg := flowConfig(iss, "s3cret")
	ctx := context.Background()

	raw := iss.LogoutToken(t, map[string]any{"sub": "abc", "sid": "idp-1"})
	tok, err := flow.VerifyLogoutToken(ctx, cfg, raw)
	require.NoError(t, err)
	assert.Equal(t, oauth2.LogoutToken{Issuer: iss.URL(), Subject: "abc", SID: "idp-1"}, tok)

	_, err = flow.VerifyLogoutToken(ctx, cfg, raw)
	require.ErrorIs(t, err, oauth2.ErrLogoutTokenReplayed, "a jti is used once")

	tok, err = flow.VerifyLogoutToken(ctx, cfg, iss.LogoutToken(t, map[string]any{"sid": "idp-2"}))
	require.NoError(t, err)
	assert.Equal(t, oauth2.LogoutToken{Issuer: iss.URL(), SID: "idp-2"}, tok, "sid alone")
}

func TestFlow_VerifyLogoutTokenRefuses(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	other := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	cfg := flowConfig(iss, "s3cret")
	cases := map[string]string{
		"other client":          iss.LogoutToken(t, map[string]any{"sub": "abc", "aud": "other"}),
		"other provider's key":  other.LogoutToken(t, map[string]any{"sub": "abc", "iss": iss.URL()}),
		"expired":               iss.LogoutToken(t, map[string]any{"sub": "abc", "exp": time.Now().Add(-time.Minute).Unix()}),
		"no events":             iss.LogoutToken(t, map[string]any{"sub": "abc", "events": nil}),
		"events without logout": iss.LogoutToken(t, map[string]any{"sub": "abc", "events": map[string]any{"urn:example:other": map[string]any{}}}),
		"nonce":                 iss.LogoutToken(t, map[string]any{"sub": "abc", "nonce": "n"}),
		"no sub and no sid":     iss.LogoutToken(t, nil),
		"no jti":                iss.LogoutToken(t, map[string]any{"sub": "abc", "jti": nil}),
		"no iat":                iss.LogoutToken(t, map[string]any{"sub": "abc", "iat": nil}),
		"iat too old":           iss.LogoutToken(t, map[string]any{"sub": "abc", "iat": time.Now().Add(-10 * time.Minute).Unix()}),
		"iat ahead":             iss.LogoutToken(t, map[string]any{"sub": "abc", "iat": time.Now().Add(10 * time.Minute).Unix()}),
		"not a token":           "not-a-jwt",
		"empty":                 "",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			// A flow per case: an unknown key right after another fetch is busy, not invalid.
			flow := newFlow(t, iss)
			_, err := flow.VerifyLogoutToken(context.Background(), cfg, raw)
			require.ErrorIs(t, err, oauth2.ErrLogoutTokenInvalid)
		})
	}
}

type failingReplay struct{}

func (failingReplay) Remember(context.Context, string, time.Duration) (bool, error) {
	return false, errors.New("cache down")
}

func (failingReplay) Forget(context.Context, string) error { return errors.New("cache down") }

func TestFlow_VerifyLogoutTokenFailsClosed(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	flow := newFlow(t, iss, oauth2.WithFlowReplayCache(failingReplay{}))
	_, err := flow.VerifyLogoutToken(context.Background(), flowConfig(iss, "s3cret"), iss.LogoutToken(t, map[string]any{"sub": "abc"}))
	require.Error(t, err)
	assert.NotErrorIs(t, err, oauth2.ErrLogoutTokenInvalid, "a cache failure is not the token's fault")
	assert.Panics(t, func() { oauth2.WithFlowReplayCache(nil) })
}

// An admission refused after verification forgets the jti, so the
// provider's next delivery of the same token is admitted; neither a
// forged nor a replayed token reaches the admission.
func TestFlow_VerifyLogoutTokenAdmitsVerifiedTokensOnly(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	other := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	flow := newFlow(t, iss)
	cfg := flowConfig(iss, "s3cret")
	full := errors.New("budget spent")
	var admitted []oauth2.LogoutToken
	admit := func(refuse bool) func(context.Context, oauth2.LogoutToken) error {
		return func(_ context.Context, tok oauth2.LogoutToken) error {
			admitted = append(admitted, tok)
			if refuse {
				return full
			}
			return nil
		}
	}
	_, err := flow.VerifyLogoutToken(context.Background(), cfg, other.LogoutToken(t, map[string]any{"sub": "abc", "iss": iss.URL()}), admit(false))
	require.ErrorIs(t, err, oauth2.ErrLogoutTokenInvalid)
	assert.Empty(t, admitted, "a forged token reached the admission")

	raw := iss.LogoutToken(t, map[string]any{"sub": "abc"})
	_, err = flow.VerifyLogoutToken(context.Background(), cfg, raw, admit(true))
	require.ErrorIs(t, err, full)
	tok, err := flow.VerifyLogoutToken(context.Background(), cfg, raw, admit(false))
	require.NoError(t, err, "a refused admission recorded the jti")
	assert.Equal(t, "abc", tok.Subject)
	_, err = flow.VerifyLogoutToken(context.Background(), cfg, raw, admit(false))
	require.ErrorIs(t, err, oauth2.ErrLogoutTokenReplayed)
	assert.Len(t, admitted, 2, "a replayed token reached the admission")
}

// Forged logout tokens make the provider's keys be fetched at most once a
// refetch interval, and a valid token still verifies from the cached keys.
func TestFlow_LogoutTokensBoundKeyFetches(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	forger := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	now := time.Now()
	flow := newFlow(t, iss, oauth2.WithFlowClock(func() time.Time { return now }), oauth2.WithFlowKeyRefetchInterval(time.Minute))
	cfg := flowConfig(iss, "s3cret")
	ctx := context.Background()
	_, err := flow.VerifyLogoutToken(ctx, cfg, iss.LogoutToken(t, map[string]any{"sub": "abc"}))
	require.NoError(t, err)
	require.Equal(t, 1, iss.KeyFetches())
	for range 20 {
		_, err := flow.VerifyLogoutToken(ctx, cfg, forger.LogoutToken(t, map[string]any{"sub": "abc", "iss": iss.URL()}))
		busy, ok := errors.AsType[*oauth2.LogoutKeysBusyError](err)
		require.True(t, ok, "a token whose keys may not be fetched yet: %v", err)
		require.ErrorIs(t, err, oauth2.ErrLogoutKeysBusy)
		assert.Equal(t, time.Minute, busy.RetryAfter)
	}
	assert.Equal(t, 1, iss.KeyFetches(), "forged tokens fetched the keys again")
	_, err = flow.VerifyLogoutToken(ctx, cfg, iss.LogoutToken(t, map[string]any{"sub": "abc"}))
	require.NoError(t, err, "a valid token after the flood")
	now = now.Add(time.Minute)
	_, _ = flow.VerifyLogoutToken(ctx, cfg, forger.LogoutToken(t, map[string]any{"sub": "abc", "iss": iss.URL()}))
	assert.Equal(t, 2, iss.KeyFetches(), "a fetch once the interval passed")

	_, err = oauth2.NewFlow(oauth2.NewMemoryStateStore(), oauth2.WithFlowKeyRefetchInterval(0))
	require.Error(t, err)
}

// heldTransport holds each key set (JWKS) request until the test sends on
// release: nil lets it through, an error fails it. It says when one arrived,
// and a request whose context ends stops waiting.
type heldTransport struct {
	next    http.RoundTripper
	arrived chan struct{}
	release chan error
}

func newHeldTransport(next http.RoundTripper) *heldTransport {
	return &heldTransport{next: next, arrived: make(chan struct{}, 2), release: make(chan error)}
}

func (h *heldTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/jwks" {
		h.arrived <- struct{}{}
		select {
		case err := <-h.release:
			if err != nil {
				return nil, err
			}
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	return h.next.RoundTrip(r)
}

// askedCtx closes asked when a call first asks whether its context ended:
// a call whose key is not cached does so right before it waits for the key
// fetch another call runs.
type askedCtx struct {
	context.Context
	once  sync.Once
	asked chan struct{}
}

func newAskedCtx(ctx context.Context) *askedCtx {
	return &askedCtx{Context: ctx, asked: make(chan struct{})}
}

func (c *askedCtx) Done() <-chan struct{} {
	c.once.Do(func() { close(c.asked) })
	return c.Context.Done()
}

// heldFlow is a flow whose key fetches the test holds, with a clock that
// stands still.
func heldFlow(t *testing.T, iss *oauth2test.Issuer) (*oauth2.Flow, *heldTransport) {
	t.Helper()
	client := *iss.Client()
	held := newHeldTransport(client.Transport)
	client.Transport = held
	now := time.Now()
	return newFlow(t, iss, oauth2.WithFlowHTTPClient(&client), oauth2.WithFlowClock(func() time.Time { return now })), held
}

// verifyAsync runs VerifyLogoutToken in its own goroutine.
func verifyAsync(ctx context.Context, flow *oauth2.Flow, cfg oauth2.Config, raw string) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := flow.VerifyLogoutToken(ctx, cfg, raw)
		done <- err
	}()
	return done
}

// requireBusy checks err is a busy answer until the next fetch is allowed.
func requireBusy(t *testing.T, err error, what string) {
	t.Helper()
	busy, ok := errors.AsType[*oauth2.LogoutKeysBusyError](err)
	require.True(t, ok, "%s: %v", what, err)
	assert.Equal(t, time.Minute, busy.RetryAfter, what)
}

// A token with an unknown key that waited for a fetch another call started
// before it is busy, not invalid: those keys may predate a key rotation.
func TestFlow_LogoutTokenWaitingForAnEarlierFetchIsBusy(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	rotated := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	flow, held := heldFlow(t, iss)
	cfg := flowConfig(iss, "s3cret")
	first := verifyAsync(t.Context(), flow, cfg, iss.LogoutToken(t, map[string]any{"sub": "abc"}))
	<-held.arrived
	waiter := newAskedCtx(t.Context())
	second := verifyAsync(waiter, flow, cfg, rotated.LogoutToken(t, map[string]any{"sub": "abc", "iss": iss.URL()}))
	<-waiter.asked
	held.release <- nil
	require.NoError(t, <-first)
	requireBusy(t, <-second, "a token that waited for an earlier fetch")
	assert.Equal(t, 1, iss.KeyFetches())
}

// A token whose key the fetch it waited for brought verifies.
func TestFlow_LogoutTokenVerifiesWithTheKeysAnotherCallFetched(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	flow, held := heldFlow(t, iss)
	cfg := flowConfig(iss, "s3cret")
	first := verifyAsync(t.Context(), flow, cfg, iss.LogoutToken(t, map[string]any{"sub": "abc"}))
	<-held.arrived
	waiter := newAskedCtx(t.Context())
	second := verifyAsync(waiter, flow, cfg, iss.LogoutToken(t, map[string]any{"sub": "def"}))
	<-waiter.asked
	held.release <- nil
	require.NoError(t, <-first)
	require.NoError(t, <-second, "a token whose key the other call's fetch brought")
	assert.Equal(t, 1, iss.KeyFetches())
}

// A failed key fetch makes the call that ran it and the calls that waited
// for it busy: none of them saw the provider's current keys.
func TestFlow_LogoutTokensOfAFailedFetchAreBusy(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	flow, held := heldFlow(t, iss)
	cfg := flowConfig(iss, "s3cret")
	first := verifyAsync(t.Context(), flow, cfg, iss.LogoutToken(t, map[string]any{"sub": "abc"}))
	<-held.arrived
	waiter := newAskedCtx(t.Context())
	second := verifyAsync(waiter, flow, cfg, iss.LogoutToken(t, map[string]any{"sub": "def"}))
	<-waiter.asked
	reset := errors.New("connection reset")
	held.release <- reset
	for what, err := range map[string]error{"the call whose fetch failed": <-first, "a call that waited for a failed fetch": <-second} {
		requireBusy(t, err, what)
		require.ErrorIs(t, err, reset, "%s carries the cause", what)
		assert.Equal(t, "logout key set: fetch the key set", redact.SafeMessages(err), what)
		assert.NotContains(t, errors.Unwrap(err).Error(), "connection reset", "%s: the cause is redacted", what)
	}
}

// A key fetch cut short by its call's context makes that call and the
// calls that waited for it busy.
func TestFlow_LogoutTokensOfACancelledFetchAreBusy(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	flow, held := heldFlow(t, iss)
	cfg := flowConfig(iss, "s3cret")
	ctx, cancel := context.WithCancel(t.Context())
	first := verifyAsync(ctx, flow, cfg, iss.LogoutToken(t, map[string]any{"sub": "abc"}))
	<-held.arrived
	waiter := newAskedCtx(t.Context())
	second := verifyAsync(waiter, flow, cfg, iss.LogoutToken(t, map[string]any{"sub": "def"}))
	<-waiter.asked
	cancel()
	requireBusy(t, <-first, "the call whose fetch was cancelled")
	requireBusy(t, <-second, "a call that waited for a cancelled fetch")
}

// A call whose context ends while it waits for another call's key fetch is
// busy, not invalid.
func TestFlow_LogoutTokenWhoseWaitEndsIsBusy(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	flow, held := heldFlow(t, iss)
	cfg := flowConfig(iss, "s3cret")
	first := verifyAsync(t.Context(), flow, cfg, iss.LogoutToken(t, map[string]any{"sub": "abc"}))
	<-held.arrived
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := flow.VerifyLogoutToken(ctx, cfg, iss.LogoutToken(t, map[string]any{"sub": "def"}))
	requireBusy(t, err, "a call whose wait ended")
	held.release <- nil
	require.NoError(t, <-first)
}

// A key set larger than 1 MiB is not read to its end: the fetch fails and
// the token is busy.
func TestFlow_LogoutKeySetOverOneMiBIsRefused(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	var front *httptest.Server
	front = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issuer":"` + front.URL + `","authorization_endpoint":"` + front.URL + `/authorize","token_endpoint":"` + front.URL + `/token","jwks_uri":"` + front.URL + `/jwks","id_token_signing_alg_values_supported":["RS256"]}`))
		case "/jwks":
			resp, err := iss.Client().Get(iss.URL() + "/jwks")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			keys, _ := io.ReadAll(resp.Body)
			// The padding comes first, so the issuer's keys lie past the limit.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"padding":"` + strings.Repeat("a", 1<<20) + `",` + strings.TrimPrefix(string(keys), "{")))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(front.Close)
	now := time.Now()
	flow := newFlow(t, iss, oauth2.WithFlowClock(func() time.Time { return now }))
	cfg := oauth2.Config{Issuer: front.URL, ClientID: "app", RedirectURL: flowCallback}
	_, err := flow.VerifyLogoutToken(t.Context(), cfg, iss.LogoutToken(t, map[string]any{"sub": "abc", "iss": front.URL}))
	requireBusy(t, err, "a token whose key set is over the limit")
	assert.Equal(t, "logout key set: the key set is larger than 1 MiB", redact.SafeMessages(err))
	assert.Equal(t, 1, iss.KeyFetches(), "the key set was served")
}

// The logout key set keeps the caller's client: a jwks_uri that redirects
// elsewhere fails, busy, when the caller's redirect policy refuses it (an
// egress guard's), and followed when it allows it.
func TestFlow_LogoutKeysKeepTheClientsRedirectPolicy(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	var front *httptest.Server
	front = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issuer":"` + front.URL + `","authorization_endpoint":"` + front.URL + `/authorize","token_endpoint":"` + front.URL + `/token","jwks_uri":"` + front.URL + `/jwks","id_token_signing_alg_values_supported":["RS256"]}`))
		case "/jwks":
			http.Redirect(w, r, iss.URL()+"/jwks", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(front.Close)
	cfg := oauth2.Config{Issuer: front.URL, ClientID: "app", RedirectURL: flowCallback}
	token := func() string { return iss.LogoutToken(t, map[string]any{"sub": "abc", "iss": front.URL}) }

	guarded := *iss.Client() // a copy: the issuer hands out one client
	refused := errors.New("redirect refused")
	guarded.CheckRedirect = func(*http.Request, []*http.Request) error { return refused }
	refusing := newFlow(t, iss, oauth2.WithFlowHTTPClient(&guarded))
	_, err := refusing.VerifyLogoutToken(context.Background(), cfg, token())
	require.ErrorIs(t, err, oauth2.ErrLogoutKeysBusy)
	require.ErrorIs(t, err, refused, "the busy answer carries the refused redirect")
	assert.Equal(t, "logout key set: fetch the key set", redact.SafeMessages(err))
	assert.Zero(t, iss.KeyFetches(), "the redirect was followed")

	following := newFlow(t, iss)
	_, err = following.VerifyLogoutToken(context.Background(), cfg, token())
	require.NoError(t, err, "the same redirect where the client allows it")
}

// countingTransport counts the requests that pass through it.
type countingTransport struct {
	next http.RoundTripper
	n    atomic.Int64
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return c.next.RoundTrip(r)
}

// The logout key fetch sends through the injected client's transport.
func TestFlow_LogoutKeysUseTheInjectedTransport(t *testing.T) {
	iss := oauth2test.NewIssuer(t, "app", "s3cret", flowCallback)
	client := *iss.Client()
	counting := &countingTransport{next: client.Transport}
	client.Transport = counting
	flow := newFlow(t, iss, oauth2.WithFlowHTTPClient(&client))
	cfg := oauth2.Config{Issuer: iss.URL(), ClientID: "app", RedirectURL: flowCallback}
	_, err := flow.VerifyLogoutToken(context.Background(), cfg, iss.LogoutToken(t, map[string]any{"sub": "abc"}))
	require.NoError(t, err)
	assert.Equal(t, 1, iss.KeyFetches())
	assert.GreaterOrEqual(t, counting.n.Load(), int64(2), "discovery and the key fetch")
}

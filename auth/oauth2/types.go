package oauth2

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/bds421/rho-kit/core/v2/secret"
)

// Config is the static configuration of an OAuth2/OIDC client.
type Config struct {
	// Issuer is the OIDC issuer URL (e.g. "https://login.example.com").
	// Required. The client fetches /.well-known/openid-configuration
	// from this URL to discover endpoints.
	Issuer string
	// ClientID is the client identifier registered with the issuer.
	// Required.
	ClientID string
	// ClientSecret is the confidential-client secret. May be nil for
	// public clients (mobile, SPA) — PKCE protects the flow when
	// absent. Wrapped in secret.String for zeroizable memory hygiene.
	ClientSecret *secret.String
	// RedirectURL is the absolute callback URL registered with the
	// issuer. Must match exactly (no path normalisation).
	RedirectURL string
	// Scopes requested from the issuer. "openid" is added
	// automatically; pass "profile", "email", or provider-specific
	// scopes as needed.
	Scopes []string
	// UserInfo makes [Flow.Finish] also ask this provider's userinfo
	// endpoint with the sign-in's access token and return its claims as
	// [Result.UserInfo], for a provider that keeps profile claims such as
	// picture out of its ID tokens. It costs one request per sign-in, so
	// set it only for the providers whose profile is needed. The answer is
	// used only when its sub is the ID token's (OpenID Connect Core 1.0
	// section 5.3.2); a provider without the endpoint, a failed request or
	// another sub leaves UserInfo nil and the sign-in succeeds on the ID
	// token alone. Only [Flow] reads it; [Client] ignores it.
	UserInfo bool
}

// Session is the post-authentication state stored per logged-in user.
type Session struct {
	// SessionID is the opaque identifier the session cookie carries.
	SessionID string
	// UserID is the subject claim ("sub") of the ID token.
	UserID string
	// AccessToken is the bearer token to call resource APIs. Wrapped
	// in secret.String so it's zeroed on session expiry.
	AccessToken *secret.String
	// RefreshToken is used to obtain new access tokens without a new
	// user login. Nil if the issuer didn't grant one. Also wrapped.
	RefreshToken *secret.String
	// IDToken is the raw verified ID token from the most recent token
	// response. It is sent as id_token_hint by [WithRPInitiatedLogout]. Nil
	// for sessions created before it was recorded.
	IDToken *secret.String
	// Expiry is the access token's expiration time.
	Expiry time.Time
	// Claims is the verified ID-token claim set. Includes "sub",
	// "email", "name", and provider-specific claims.
	Claims map[string]any
	// SID is the provider session identifier (the ID token's "sid" claim),
	// used by back-channel logout ([WithBackChannelLogout]). Empty when the
	// provider does not issue it.
	SID string
	// AuthTime is when the user last actively authenticated at the provider
	// (the ID token's "auth_time" claim). Zero when the provider did not
	// include it. Use it for step-up checks together with AMR.
	AuthTime time.Time
	// AMR lists the authentication methods used (the ID token's "amr"
	// claim, e.g. "pwd", "otp", "hwk"). Nil when the provider did not
	// include it.
	AMR []string
	// CreatedAt is when the login callback created the session. It bounds
	// [WithAbsoluteSessionLifetime]. Zero for sessions stored before it was
	// recorded.
	CreatedAt time.Time
	// LastActivity is the time of the most recent user-initiated request
	// recorded for the session (written at most once per minute). It drives
	// [WithIdleTimeout]. Zero for sessions stored before it was recorded.
	LastActivity time.Time
	// Attributes is application data attached at sign-in by [WithSignInHook],
	// for example the person's identifier in the application's own
	// directory. It is kept for the session's lifetime, across token refresh.
	Attributes map[string]string
	// Version is a write generation used for compare-and-set updates (see
	// [SessionUpdater]). The client sets it; stores persist it unchanged.
	Version uint64
}

// SessionStore is the kit's pluggable persistence for [Session].
// Implementations MUST be safe for concurrent use. Backends should
// honour TTL on Put (deleting expired entries) and zeroize stored
// secret bytes on Delete so credentials don't linger in memory.
type SessionStore interface {
	Put(ctx context.Context, sessionID string, sess Session, ttl time.Duration) error
	Get(ctx context.Context, sessionID string) (Session, error)
	Delete(ctx context.Context, sessionID string) error
}

// SessionUpdater is optionally implemented by a [SessionStore] that can
// replace a session atomically. Token refresh ([WithTokenRefresh]) uses it so
// a logout (Delete) or a concurrent refresh that lands between reading and
// writing a session cannot be overwritten: the refreshed session is
// discarded instead of resurrecting a deleted one.
//
// Update stores sess under sessionID only when a live entry exists and its
// Version equals expectedVersion; otherwise it returns false and a nil
// error. Stores without it fall back to Get-then-Put, which leaves a small
// window in which a concurrent logout can be undone by a refresh.
type SessionUpdater interface {
	Update(ctx context.Context, sessionID string, expectedVersion uint64, sess Session, ttl time.Duration) (bool, error)
}

// RefreshLocker is optionally implemented by a [SessionStore] shared between
// replicas. Token refresh ([WithTokenRefresh]) is single-flight per session
// within one process; with a RefreshLocker it is also serialized across
// processes, so two replicas do not redeem the same (possibly rotating)
// refresh token concurrently. auth/oauth2/redis implements it with SET NX
// PX; the memory store does not need it.
//
// TryLockRefresh takes the refresh lock for sessionID for at most ttl. It
// returns acquired=false and a nil error when another holder owns the lock.
// release frees the lock only while it is still held by this acquisition.
type RefreshLocker interface {
	TryLockRefresh(ctx context.Context, sessionID string, ttl time.Duration) (release func(context.Context) error, acquired bool, err error)
}

// SessionIndex is optionally implemented by a [SessionStore] that indexes
// sessions by subject (Session.UserID) and provider session (Session.SID).
// [Client.DeleteSessionsBySubject] and back-channel logout
// ([WithBackChannelLogout]) require it. The memory and auth/oauth2/redis
// stores implement it and maintain the index on Put, Update and Delete.
//
// The lookups may return IDs of sessions that expired or changed since they
// were indexed; the client re-reads each session and checks its subject or
// SID before deleting it.
type SessionIndex interface {
	SessionIDsBySubject(ctx context.Context, subject string) ([]string, error)
	SessionIDsBySID(ctx context.Context, sid string) ([]string, error)
}

// ReplayCache records one-time identifiers, such as back-channel logout
// token IDs (jti), for a bounded time. Implementations MUST be safe for
// concurrent use and atomic across the processes that share them.
//
// Remember records key for ttl and reports whether it was not recorded
// before (first=true). A key seen within its ttl returns first=false and a
// nil error. Forget removes key, so an identifier whose use was refused
// after it was recorded can come again.
type ReplayCache interface {
	Remember(ctx context.Context, key string, ttl time.Duration) (first bool, err error)
	Forget(ctx context.Context, key string) error
}

// StateStore persists the per-login CSRF state token + OIDC nonce so
// the callback can validate the redirect matches a freshly-issued
// login (i.e. block a CSRF-driven callback from logging the user into
// the attacker's account).
type StateStore interface {
	Put(ctx context.Context, state string, entry StateEntry, ttl time.Duration) error
	Get(ctx context.Context, state string) (StateEntry, error)
	Delete(ctx context.Context, state string) error
}

// StateEntry is one in-flight login. Holds the OIDC nonce + the PKCE
// code verifier (which is needed at code-exchange time and MUST stay
// on the server — the client only sends the SHA-256 code_challenge).
type StateEntry struct {
	Nonce        string
	CodeVerifier string
	RedirectTo   string // optional post-login deep link
	CreatedAt    time.Time
	// MaxAge is the max_age (seconds) requested at login, nil when none
	// was. The callback then requires auth_time no older than MaxAge
	// before CreatedAt.
	MaxAge *int `json:",omitempty"`
	// Key names the configuration a [Flow] sign-in started with, so the
	// callback verifies against the same provider. Empty for [Client].
	Key string `json:",omitempty"`
	// Data is the caller's own value of a [Flow] sign-in, opaque to the
	// kit and returned by [Flow.Finish]. Empty for [Client].
	Data string `json:",omitempty"`
	// Issuer is the issuer a [Flow] sign-in started with; the callback
	// refuses a configuration or an answer of another. Empty for [Client].
	Issuer string `json:",omitempty"`
}

// Sentinel errors.
var (
	// ErrSessionNotFound is returned by SessionStore.Get when the ID
	// is unknown or expired.
	ErrSessionNotFound = errors.New("oauth2: session not found")
	// ErrStateNotFound is returned by StateStore.Get when the state
	// token doesn't match a recent login (replay or CSRF attempt).
	ErrStateNotFound = errors.New("oauth2: state not found")
	// ErrIssuerDiscovery wraps any failure to fetch / parse the
	// issuer's well-known OIDC discovery document.
	ErrIssuerDiscovery = errors.New("oauth2: issuer discovery failed")
	// ErrStateMismatch names a callback whose state does not match one
	// issued to this browser. The callback no longer answers with it: it
	// restarts the sign-in instead (see the package documentation).
	ErrStateMismatch = errors.New("oauth2: state mismatch")
	// ErrNonceMismatch is returned when the ID token's nonce claim
	// doesn't match the one we issued.
	ErrNonceMismatch = errors.New("oauth2: id_token nonce mismatch")
	// ErrCodeExchange is a refused or failed code exchange. It wraps an
	// [*ExchangeError] naming the token endpoint's status and error value,
	// or that no answer came.
	ErrCodeExchange = errors.New("oauth2: code exchange failed")
	// ErrIDTokenInvalid is returned when the ID token fails verification or
	// claims decoding. Distinct from [ErrCodeExchange] so operators can
	// distinguish token-endpoint failures from ID-token validation failures
	// without reflecting verifier details to the client.
	ErrIDTokenInvalid = errors.New("oauth2: id_token invalid")
	// ErrProviderError is returned by the callback handler when the
	// issuer redirects back with an OAuth2 `error` parameter (RFC 6749
	// §4.1.2.1). The opaque, attacker-influenced `error`/`error_description`
	// query values are logged server-side rather than reflected to the
	// caller.
	ErrProviderError = errors.New("oauth2: provider returned an error")
	// ErrStaleAuthentication is returned by the callback handler when a
	// login requested max_age but the ID token's auth_time is missing or
	// older than allowed.
	ErrStaleAuthentication = errors.New("oauth2: authentication older than max_age")
	// ErrIssuerMismatch is returned by [Flow.Finish] when the answer is not
	// the provider's the sign-in started with: another issuer configured
	// for its key, another callback URL, or an RFC 9207 iss parameter that
	// is missing or names another issuer (a mix-up attack).
	ErrIssuerMismatch = errors.New("oauth2: the answer is not from the provider the sign-in started with")
	// ErrSessionIndexUnsupported is returned by
	// [Client.DeleteSessionsBySubject] when the session store does not
	// implement [SessionIndex].
	ErrSessionIndexUnsupported = errors.New("oauth2: session store does not implement SessionIndex")
	// ErrLogoutTokenInvalid is returned by [Flow.VerifyLogoutToken] for a
	// token that fails a check of OpenID Connect Back-Channel Logout 1.0
	// section 2.6. It does not carry what the token said.
	ErrLogoutTokenInvalid = errors.New("oauth2: logout token invalid")
	// ErrLogoutTokenReplayed is returned by [Flow.VerifyLogoutToken] for a
	// valid token whose jti was seen before.
	ErrLogoutTokenReplayed = errors.New("oauth2: logout token replayed")
)

// Handlers is the http.Handler returned by [Client.Handlers]. It serves
// the OAuth2 login, callback, and logout endpoints. Mount under a path
// prefix:
//
//	mux.Handle("/oauth/", oauthClient.Handlers())
//
// which exposes /oauth/login, /oauth/callback, /oauth/logout by default.
// WithPathPrefix changes this mount prefix.
//
// The concrete type is an opaque http.Handler (typically StripPrefix +
// ServeMux). Callers should depend only on the [http.Handler] methods.
type Handlers interface {
	http.Handler
}

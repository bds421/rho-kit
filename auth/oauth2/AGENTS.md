# auth/oauth2

## Purpose

OAuth2 / OIDC relying-party client. Companion to `security/jwtutil`
(which verifies inbound JWTs); this package handles the upstream-
provider side: login redirects, code exchange, refresh, session.

## Built on standard libraries

- **`golang.org/x/oauth2`** drives the OAuth2 dance: AuthCodeURL,
  Exchange, PKCE helpers (`GenerateVerifier` + `S256ChallengeOption`),
  refresh-token transport.
- **`github.com/coreos/go-oidc/v3`** drives OIDC: provider discovery
  with issuer-match validation (RFC 8414 §3.3), JWKS fetch + rotation,
  ID-token verification (signature, alg, exp, audience, issuer). For
  back-channel logout tokens the kit fetches the provider's keys itself
  (`logout_keys.go`, bounded and attributed to the call; see
  `VerifyLogoutToken`); go-oidc still checks the claims and
  `github.com/go-jose/go-jose/v4` the signatures.

The kit adds session/state persistence interfaces, sensible cookie
defaults, and the wrap-into-an-http.Handler ergonomics. Security-
critical primitives come from the audited libraries above, NOT
hand-rolled. `Client.OAuth2Config()` and `Client.Provider()` expose
the underlying types for callers needing refresh-token transports
or UserInfo without re-discovering endpoints.

## Public API

- `NewClient(ctx, cfg, opts...) (*Client, error)` — fetches well-known
  at construction, fails fast on bad config
- `Client.Handlers() http.Handler` — mount under a path prefix:
  `mux.Handle("/oauth/", client.Handlers())` exposes /login, /callback,
  /logout
- `SessionStore` / `StateStore` interfaces + in-memory backends:
  `NewMemorySessionStore()`, `NewMemoryStateStore()`
- Options: `WithSessionStore`, `WithStateStore`, `WithHTTPClient`,
  `WithLogger`, `WithSessionTTL`, `WithStateTTL`, `WithCookieName`,
  `WithCookieDomain`, `WithInsecureCookie`, `WithoutPKCE`,
  `WithPathPrefix` (default `/oauth`, including pending cookies and retry links),
  `WithTokenRefresh(leeway)` (transparent refresh in `SessionFromRequest`),
  `WithRPInitiatedLogout(postLogoutURI)` (logout answers 200 with a
  `LogoutResponse{LogoutURL}` instead of 204)
- `WithSignInHook(fn)`: runs after ID-token verification, before the session
  is stored; returns `Session.Attributes` (kept across refresh). Wrap
  `ErrSignInRefused` to refuse (403); other errors answer 502; either way no
  session is created
- `WithErrorPageBrand(ErrorPageBrand{Name, LogoSVG, Accent})`: brands the
  page shown when a sign-in cannot complete (English/German/Spanish from
  Accept-Language, link "Sign in again" with the original return URL);
  `WithErrorRenderer(func(w, r, Failure))` replaces the page: `Failure{Kind
  (FailureSignIn|FailureRefused|FailureUnavailable), Status, ReturnTo,
  RetryURL}`, the renderer writes headers, status and body
- `Session.IDToken` keeps the raw verified ID token for `id_token_hint`;
  `auth/oauth2/redis.WithEncryption` encrypts stored sessions/state
- `SessionUpdater` (optional store interface, `Update(ctx, id, expectedVersion,
  sess, ttl) (bool, error)`): compare-and-set used by token refresh so a
  logout during an in-flight refresh is never undone. Memory and Redis stores
  implement it; other stores fall back to re-check + Put (narrower race)
- Session lifetime: `WithAbsoluteSessionLifetime(d)` (cap at
  `Session.CreatedAt+d`; refresh/TTL never extend; sessions without
  CreatedAt fail closed), `WithIdleTimeout(d)` (`Session.LastActivity`,
  written at most once per minute via `SessionUpdater` only; `NewClient`
  fails without one). Background requests are marked with
  `WithBackgroundRequest(ctx)` or the `X-Background-Request: 1` header
  (`WithBackgroundRequestHeader(name)`); they may refresh but never extend
  the idle window
- `WithRefreshOutageGrace(d)`: transport, 408, 429 and 5xx refresh failures
  keep the session up to `Expiry+d`; any other 4xx (a refusal) ends it
  immediately
- `RefreshLocker` (optional store interface,
  `TryLockRefresh(ctx, id, ttl) (release, acquired, err)`): cross-replica
  refresh serialization; waiting replicas re-read and reuse the other
  replica's tokens up to `WithRefreshLockWait(d)` (default 5s). Redis
  implements it (SET NX PX + token-checked release); memory does not need it
- Back-channel logout: `WithBackChannelLogout()` adds
  `POST /oauth/backchannel-logout` (OIDC Back-Channel Logout 1.0: go-oidc
  verifier for signature/iss/aud/exp, iat within 5 min (+1 min skew), jti
  replay via `ReplayCache`, events claim, sid and/or sub, no nonce).
  Requires a `SessionIndex` store (`SessionIDsBySubject`,
  `SessionIDsBySID`; `Session.SID` from the ID token). Replay cache:
  `WithReplayCache`, else the session store if it implements `ReplayCache`
  (redis), else `NewMemoryReplayCache()`.
  `Client.DeleteSessionsBySubject(ctx, sub)` for app use;
  `WithSessionRevocationHook(fn)` runs once per affected subject
- Step-up: `Session.AMR`, `Session.AuthTime`; `GET /oauth/login` accepts
  allowlisted `prompt` (none|login|consent|select_account) and `max_age`
  (0..1y); with max_age the callback rejects an auth_time older than the
  login request minus max_age (`ErrStaleAuthentication`); a step-up sends
  the live session's `preferred_username` as `login_hint`
  (`WithStepUpHintClaim(name)`, empty for none)
- Sessions of the caller's own: `NewFlow(stateStore, opts...)` runs the same
  sign-in without kit sessions or session cookie. `Flow.Start(w, r,
  StartRequest{Config, Key, Data, RedirectTo, Prompt, MaxAge, LoginHint})`
  stores the state (with `Key` and `Data`, `StateEntry.Key`/`Data`), sets the
  browser binding cookie (`__Host-oidc_state_<hash prefix>`, Lax, path `/`;
  `WithFlowCookie(prefix, path)`, `WithFlowInsecureCookie()` for http tests)
  and returns the authorization URL. `Flow.Finish(w, r, resolver)` checks
  the binding, takes the state, asks the `Resolver` for the `Config` by
  `Key`, exchanges the code and returns `Result{Key, Data, RedirectTo,
  Issuer, Subject, SID, Claims, AMR, AuthTime}`, or a sentinel error; it writes
  no body. Before the exchange it refuses an answer of another provider
  (`ErrIssuerMismatch`, the RFC 9207 mix-up): the state keeps the issuer,
  the resolved `Config` must name it, the callback must come to the path of
  its `RedirectURL` (one per provider), and `iss` must equal the issuer when
  discovery announces `authorization_response_iss_parameter_supported` or
  one is sent. The `Config` is given per sign-in, so providers change at
  runtime; discovery is cached per issuer (`WithFlowDiscoveryTTL`, 1 h;
  `Flow.Forget(issuer)`). `WithFlowHTTPClient` for a guarded dialer,
  `WithFlowStateTTL` (10 min), `WithFlowClock`
- Back-channel logout with Flow: `Flow.VerifyLogoutToken(ctx, cfg, raw,
  admit...)` checks a posted `logout_token` against the provider of `cfg`
  (signature, iss, aud = client id, exp, iat at most 5 min old and 1 min
  ahead, the logout event, sid and/or sub, no nonce), records its jti (a replay
  fails before anything else), runs `admit` on the verified first delivery
  (its error forgets the jti again, so the provider may retry: a budget
  only verified, first deliveries spend), and returns
  `LogoutToken{Issuer, Subject, SID}`; the keys are fetched again at most
  once a `WithFlowKeyRefetchInterval` (1 min) per issuer, so forged tokens
  cannot make a fetch each (a token that would need one sooner fails with
  `*LogoutKeysBusyError{RetryAfter}`, `errors.Is` `ErrLogoutKeysBusy`: answer
  503 with `Retry-After`, so a provider that rotated its key retries); a token
  is invalid for its key only after a fetch that started after it arrived and
  succeeded, otherwise busy (a fetch too soon, a failed or cut-short fetch, a
  wait whose context ended; RetryAfter until the next fetch, at least 1 s;
  it unwraps to why the keys could not be fetched, redacted with safe
  messages: log it, so a failing key set URL is not taken for a rotation);
  keys another call's fetch brought are tried first; the key fetch uses the
  `WithFlowHTTPClient` client itself, so its `CheckRedirect` and timeout hold,
  and reads at most 1 MiB; errors `ErrLogoutTokenInvalid`, `ErrLogoutTokenReplayed`. The replay cache is the state store when it
  implements `ReplayCache` (`auth/oauth2/redis` does), else in-process;
  `WithFlowReplayCache` sets one. The caller ends its sessions by
  `Result.SID` or subject and answers 200, or 400 `{"error":"invalid_request"}`
- Client of a third party (MCP servers, meeting tools; no OpenID Connect):
  `NewConnector(stateStore, opts...)`. `Connector.Start(ctx,
  ConnectStart{Provider, Binding, Data})` stores state and PKCE verifier
  with the caller key `Binding` (user and session) and returns the
  authorization URL (S256 challenge, scopes, RFC 8707 `resource`, and
  `Provider.AuthParams` such as `access_type=offline`; one that names a
  parameter of the flow itself is refused).
  `Connector.Finish(ctx, binding, AnswerFrom(query), resolver)` takes the
  state once, refuses another binding (`ErrStateMismatch`), an expired or
  unknown state (`ErrStateNotFound`), an error answer (`ErrProviderError`)
  and an answer of another issuer (`ErrIssuerMismatch`: the resolved
  `Provider.Issuer` must be the one the start named, `iss` must equal it
  when sent or when `Provider.IssParameter`), then exchanges the code with
  verifier and resource and returns `Connected{Data, Token}`
  (`ErrCodeExchange`; bearer tokens only). The `ProviderResolver` rebuilds
  the `Provider{Issuer, IssParameter, AuthURL, TokenURL, ClientID,
  ClientSecret, AuthStyle, RedirectURL, Scopes, Resource, AuthParams}` from `Data`, so
  endpoints found by discovery and secrets looked up again work.
  `Connector.Fresh(ctx, provider, current, tokenStore)` refreshes a token
  that `Connector.Stale` (refresh token, expiry within
  `WithConnectorRefreshAhead`, 1 min) or the store's optional `RenewalDue`
  names, inside `TokenStore.UpdateToken` (the caller's cross-process lock)
  and only while the token stored under it is still due; an answer without
  a refresh token keeps the old one; a failed refresh returns tokens
  another process stored meanwhile (`TokenStore.Token`), else
  `ErrGrantRefused` (a 4xx other than 408 and 429: sign in again) or
  `ErrTokenRefresh` (transport, 408, 429, 5xx: transient). Both paths
  classify the status with `resilience/retry.RetryableStatus`.
  `WithConnectorHTTPClient`, `WithConnectorStateTTL` (10 min),
  `WithConnectorClock`
- `oauth2test.NewIssuer(t, clientID, clientSecret, redirectURIs...)`: a local
  OIDC provider for tests over https (discovery, JWKS, an authorize endpoint that signs
  `SetClaims` in at once or answers `access_denied` after `Deny(true)`, the
  RFC 9207 `iss` parameter after `SendIssuer(true)`, a token endpoint checking client, redirect URI and PKCE, RS256 ID tokens)

## Security defaults

- **PKCE on by default.** Public clients MUST use PKCE per RFC 7636;
  the default keeps confidential clients honest too. `WithoutPKCE()`
  is opt-out for providers that don't support it.
- **State + nonce CSRF guards.** Every login generates fresh state +
  nonce, persists them, and binds the state to the browser with a cookie
  keyed by the state (`<cookie>_state_<hash prefix>`, path `/oauth/`, at
  most five per browser). Single-use: state is deleted before code
  exchange so a replay can't succeed even on a slow exchange. A callback
  whose state is unbound, unknown or older than `WithStateTTL` exchanges
  nothing: with a valid session it redirects to the return URL, otherwise
  it restarts the sign-in once (`<cookie>_retry`, 2 min) and then shows the
  error page.
- **Cookie defaults:** HttpOnly, Secure, SameSite=Lax. Override Secure
  via `WithInsecureCookie()` only for local-dev over HTTP. A `__Host-`
  cookie name moves the flow's cookies to Path `/` and refuses a Domain or
  insecure cookies.
- **Issuer match.** Discovery rejects when the well-known doc's
  `issuer` field doesn't equal the configured Issuer (RFC 8414 §3.3).
- **Audited libraries.** Built on `golang.org/x/oauth2` (OAuth2 dance +
  PKCE helpers) and `github.com/coreos/go-oidc/v3` (OIDC discovery +
  ID-token verification). Security-critical primitives are not
  hand-rolled.

## ID-token verification

The kit performs **full** ID-token verification via go-oidc. At
construction it builds a verifier — `provider.Verifier(&oidc.Config{
ClientID: cfg.ClientID})` — and the callback handler calls
`verifier.Verify()` on the returned `id_token`, which validates the
signature, signing alg, `exp`, audience (`aud` == ClientID), and
issuer (`iss`). The kit then double-checks the OIDC `nonce` against the
value persisted at login. No transport-only trust shortcut is taken.

## Tests

`go test -race ./...`. Covers:

- Happy-path NewClient against a fake OIDC issuer
- Missing-field rejections (no Issuer / ClientID / RedirectURL)
- Missing-store rejections (no SessionStore / StateStore)
- Issuer-mismatch in well-known doc rejected
- Login handler issues 302 with state + nonce + code_challenge=S256
- End-to-end browser flow: login → /authorize redirect → callback →
  session cookie set + persisted Session with userID + access token
- Sign-in recovery: two tabs at once, expired state, stale tab after a
  session timeout, restart loop guard, foreign (CSRF) callback never
  exchanged, pending bound, branded translated error page
- Logout clears cookie (MaxAge=-1)
- Flow: verified identity with key, data and deep link; unbound browser,
  provider error, removed provider, wrong secret and expired state refused;
  single-use state; relative deep links only
- Flow back-channel logout: sub and sid, sid alone; replayed jti, other
  client, other key, expiry, events, nonce, jti, iat and missing sub and sid
  refused; a failing replay cache fails closed; a refused admission
  forgets the jti; a replay never reaches the admission; forged tokens
  fetch the keys at most once an interval
- Flow mix-up: an answer of another provider (another callback URL, an iss
  naming itself, a key naming another issuer now) and a missing or wrong
  iss where announced are refused before any code exchange
- Connector: public and confidential clients with PKCE, scopes and resource;
  another binding, used, forged and expired states, error answers and
  answers of another issuer refused; refresh ahead of expiry only, once
  across concurrent callers, rotation, a kept refresh token, refused and
  failing refreshes, tokens stored meanwhile, renewal the store asks for
- MemorySessionStore + MemoryStateStore TTL expiry
- Absolute lifetime cap (incl. refresh TTL cap), idle timeout with
  header/context background markers, activity write throttling, logout
  between read and activity write stays deleted
- Outage grace boundaries (5xx, transport error, 4xx); 400 and 401 refuse,
  408 and 429 are transient, in Client refresh and Connector.Fresh
- Back-channel logout token validation (valid, wrong aud/iss, bad
  signature, replayed jti, events, nonce, iat window, sid vs sub),
  `DeleteSessionsBySubject`, memory index consistency
- Step-up parameter validation, max_age/auth_time enforcement, amr/auth_time
  exposure; redis lock contention and index tests live in auth/oauth2/redis

## See also

- `security/jwtutil` — inbound JWT verification. Pair with this
  client for defence-in-depth signature checks on the id_token.
- `httpx/middleware/auth` — pulls verified identity off ctx.
- `security/csrf` — pair with the callback handler if your app uses
  HTML forms (the OAuth2 dance itself is GET-only; CSRF guards apply
  to the application-side endpoints the session unlocks).

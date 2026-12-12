# auth/oauth2/server

## Purpose

The protocol half of an OAuth 2.1 authorization server for one protected
resource, as the MCP authorization specification (2026-07-28, and
2025-11-25) asks of an MCP server. The application keeps its users, the
consent page, grants with their scopes, and the audit log; this package
never decides what a grant may do. Standard library only.

## Public API

- `New(Config, Store, Grants, opts...) (*Server, error)`. `Config`:
  `Issuer`, `Resource` (RFC 8707), `AuthorizationEndpoint` (the
  application's consent page), `TokenEndpoint`, `RevocationEndpoint`,
  `RegistrationEndpoint` (empty: no Dynamic Client Registration),
  `Scopes` (offered; the application decides what it grants), token
  prefixes, lifetimes (access 1 h, code 10 min, refresh grace 1 min,
  metadata documents 1 h, kept 24 h while unreachable, unclaimed dynamic
  clients 24 h by default). `New` refuses an issuer or resource that is
  not https (http only on localhost)
- Ports: `Store` (clients, codes, access tokens and one refresh `Family`
  per grant; each method atomic, `Redeem` and `RotateFamily`
  compare-and-set; `NewMemoryStore` for tests) and `Grants`
  (`Live`, which must give an end, and `End` with an `EndReason`:
  `code_reuse`, `refresh_reuse`, `client`; the set may grow). `Sweep`
  deletes what is over, previous refresh tokens and sealed answers past
  the grace (`ClearPrevious`) and unclaimed dynamic clients; run it from
  a cron job
- Options: `WithMetadataDocuments(*http.Client)` reads Client ID Metadata
  Documents; the client must guard the dial (`security/netutil`), since an
  https `client_id` names any host. Each fetch has 5 s, follows no
  redirect, needs JSON, and a failed one waits a minute; an unreachable
  document read before stays for `MetadataStale`, one that answers 4xx or
  no longer validates ends the client. `WithClientGate(fn)` refuses a client
  now (`ErrClosed`) without ending its grants. `WithEvents(fn)` for
  metrics (`registered`, `code_reuse`, `refresh_reuse`, `refresh_retry`,
  `refresh_race_lost`: a refresh refused without ending its grant
  because it lost the rotation to one already continued).
  `WithClock`, `WithRandom`
- Consent page: `Authorize(ctx, query)` checks the request and returns an
  `AuthorizationRequest` (client, redirect URI, scopes, state, PKCE
  challenge; keep it on the server) or an `*AuthorizeError`: with `Redirect` the browser goes
  back to the client, otherwise the page shows `Untrusted` (`client`,
  `redirect`, `closed`). After the person's answer, `Approve(ctx, req,
  grantID, ref)` or `Deny(req)` give the redirect, with `iss` (RFC 9207);
  `NewCode` returns the code to save in the application's own transaction
- Endpoints: `TokenHandler`, `RevocationHandler`, `RegistrationHandler`
  (rate-limit it: anyone may call it), `ServerMetadataHandler`,
  `ResourceMetadataHandler`; or `Exchange`, `Revoke`, `Register` directly
- Resource side: `AccessToken(ctx, token)` is the grant a live access
  token stands for; `Challenge()`, `InvalidToken()` and
  `InsufficientScope(scopes)` are the WWW-Authenticate values of a 401
  without and with a bad token and of a step-up 403
- Clients: `AuthorizationRequest.ProvenHost()` (a metadata document's
  host, else the host of the redirect URI the request uses) and `Client.Confirmed()` (false for dynamic registrations,
  loopback and private-use redirects, and metadata documents whose
  redirects leave their own host) are what a consent page shows
  (`Client.ProvenHost()` is for listings)
  instead of a name anyone can claim. `ClassifyRedirect`, `MatchRedirect`,
  `MetadataURL`, `NewClientSecret` for clients registered in advance

## Rules it keeps

- PKCE S256 only; code flow only; exact redirect match, except a loopback
  port (RFC 8252 section 7.3); the token request sends the code's
  redirect URI unless the client has only that one
- Redirect URIs: https, http on localhost, 127.0.0.1 or [::1], or a
  private-use scheme in reverse-domain form
- Opaque tokens stored as SHA-256 (no JWT access tokens: a revocation
  holds on the next call); an access token never outlives its grant, and
  refreshing never moves the grant's end
- A code is redeemed with its tokens in one step, so a failure leaves it
  for a retry. A code presented twice by its own client ends the grant; another
  client's attempt or a wrong verifier ends nothing and leaves the code
- A refresh token is `<prefix><family>.<secret>`: the family is a random
  128-bit value made with the grant's first tokens (stored only as its
  hash), the secret is new on every rotation, and the store keeps one
  `Family` per grant (current secret, previous secret with its use and
  sealed answer only for the grace). The previous token, used again
  within the grace by the same client, gets the same answer, sealed with a
  key derived from that token (HKDF, AES-GCM), so the store alone cannot
  read it; any other token of the family, at any age, ends the grant. An
  unknown family, a token without one, or another client's token ends
  nothing, so knowing a grant's or client's id ends no grant. Rotation is
  a compare-and-set on the current secret: of two refreshes at once one
  rotates and the other gets its answer again. Revoking with any refresh
  token of the family ends the grant. No part of a refresh token may be
  logged: the family is its first 22 characters after the prefix
- Errors go back to a redirect URI only once it is the client's own

## Out of scope

Users, consent UI, scopes and what they allow, client credentials, the
device grant, JWT access tokens, rate limits (the transport's).

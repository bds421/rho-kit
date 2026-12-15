# Security — Encryption, Signing, JWT, TLS, SSRF, ASVS

Packages: `crypto/encrypt`, `crypto/envelope`, `crypto/envelope/awskms`,
`crypto/envelope/azurekeyvault`, `crypto/envelope/gcpkms`,
`crypto/envelope/pgcolumn`, `crypto/envelope/vaulttransit`, `crypto/signing`,
`security/jwtutil`, `security/jwtutil/revocation`, `security/apikey`,
`data/apikey/postgres`, `httpx/middleware/apikey`, `app/apikey`,
`auth/oauth2`, `auth/oauth2/redis`, `auth/oauth2/server`, `auth/saml`, `security/identity`, `crypto/masking`,
`security/netutil`, `security/mtlsidentity`, `security/asvs`

Snippet status: Go and JavaScript blocks in this recipe are illustrative
fragments unless explicitly introduced as generated or executable code.
Buildable golden-path evidence lives in `cmd/kit-new` scaffold tests and
`examples/agentic-service`.

## When to Use

| Need | Package |
|---|---|
| Seal credentials and tokens in DB columns, bound to their record | `crypto/envelope` (`NewBox` over `kekstatic` or a KMS adapter) |
| Wrap data keys in a cloud KMS | `crypto/envelope/awskms` / `azurekeyvault` / `gcpkms` / `vaulttransit` |
| Encrypt files at rest | `storage/encryption` (see [storage.md](storage.md)) |
| Sign/verify webhooks | `crypto/signing` (HMAC-SHA256) |
| Sign service-to-service HTTP requests with replay protection | `httpx/sign` + `httpx/middleware/signedrequest` |
| Verify JWTs from a JWKS endpoint | `security/jwtutil` |
| Browser OIDC login across replicas | `auth/oauth2` + `auth/oauth2/redis` |
| SAML 2.0 sign-in as the service provider | `auth/saml` + `auth/saml/cache` |
| Act as the OAuth client of a third party (MCP server, meeting tool) and keep its tokens fresh | `auth/oauth2.Connector` (`Start`, `Finish`, `Fresh`) |
| Be the OAuth 2.1 authorization server of an MCP server (or one other resource): metadata, client registration, code and token exchange, rotation, revocation | `auth/oauth2/server` |
| Project a verified identity for HTTP/gRPC/audit | `security/identity` |
| Revoke JWTs after logout | `security/jwtutil/revocation` |
| Issue/verify opaque API keys for external/customer access | `security/apikey` + `httpx/middleware/apikey` + `app/apikey` |
| Persist API keys | `data/apikey/postgres` (or `apikey.NewMemoryRepository`) |
| mTLS between services | `security/netutil` |
| Normalize mTLS SAN/CN allowlists | `security/mtlsidentity` |
| Redact secrets in logs | `crypto/masking` |
| Prevent SSRF in user-supplied URLs | `security/netutil` |
| Inspect kit ASVS control manifests | `security/asvs` |

## Sealing Values at Rest (envelope encryption)

A credential, token or other value kept in a database column is sealed
with `crypto/envelope`: `envelope.NewBox(kek, purpose)` seals each value
under a fresh data key wrapped by the KEK, bound to the purpose and to
what it belongs to, so a value copied to another record, tenant or purpose
fails to open. The KEK is a `kekstatic.KEK` of keys the service holds, a
`kekhpke` KEK where one process seals and another opens, or one of the
KMS adapters below.

```go
kek, err := kekstatic.NewKEK("k1", key32) // the key that seals
box := envelope.NewBox(kek, "accounts/directory-grant/v1")

sealed, err := box.Seal(ctx, token, orgID, connectionID)   // bound to both
token, err := box.Open(ctx, sealed, orgID, connectionID)   // same binding
sealed, err := envelope.SealJSON(ctx, box, card, orgID)    // a typed value
```

`Open` fails with `envelope.ErrAuthFailed` for a wrong binding or a
tampered value, `ErrMalformed`/`ErrTruncated`/`ErrUnsupportedVer` for a
value that is not a current blob, and the KEK's error (such as
`kekstatic.ErrUnknownKeyID`) for a key the KEK no longer holds.

### Rotating a Sealing Key

Add the new key, make it the one that seals, and re-wrap what the old key
still holds before removing it. `envelope.KeyID` names the key a stored
value is under; `Encryptor.Rewrap` moves a value to the sealing key without
opening it, so it needs neither the purpose nor the binding.

`envelope.RewrapColumn` does that for a stored column: it reads the values
in batches, skips those under the current key, and replaces each only
where its row still holds the value read. A run is idempotent, a run that
stopped half-way is finished by the next, and a value a writer sealed
meanwhile is kept. `crypto/envelope/pgcolumn` is the PostgreSQL column,
read in the order of a unique key column; every name is quoted as an
identifier.

```go
kek, err := kekstatic.NewKEK("k1", oldKey32)
err = kek.AddKey("k2", newKey32)
err = kek.Rotate("k2")                       // k2 seals, k1 still opens

column, err := pgcolumn.New(pool.Querier(ctx), pgcolumn.Spec{
    Schema: "accounts", Table: "connections", Key: "id", Value: "sealed_token",
})
n, err := envelope.RewrapColumn(ctx, column, kek) // n.Rewrapped, n.Current, n.Changed, n.Failed
err = kek.RemoveKey("k1")                    // once every column ran without error
```

A value whose key the KEK does not hold counts as failed and does not stop
the others; the run then returns an error, and the old key stays until a
run passes.

A column whose rows are sealed under different KEKs is re-wrapped one part
at a time: `Spec.Where` is the program's own SQL condition that limits the
statements to those rows. To move values to another kind of KEK, open them
with `envelope.WithOlder(current, older...)`, which wraps with `current` and
unwraps with the first KEK that opens a wrap.

### Sealing in One Process, Opening in Another

`crypto/envelope/kekhpke` wraps each DEK with HPKE (the key's KEM: X-Wing
for keys made in Go, X25519 or a NIST curve for PEM keys made with openssl;
HKDF-SHA256, AES-256-GCM) to a public key. The process that only seals holds a
`kekhpke.Sealer` of the public key and opens nothing, not even what it
sealed (`ErrSealOnly`); the process that opens holds a `kekhpke.KEK` of
the private keys, which also seals and rotates as `kekstatic` does.

```go
priv, err := hpke.MLKEM768X25519().GenerateKey() // or kekhpke.ParsePrivateKeyPEM of an openssl X25519 key
sealer, err := kekhpke.NewSealer("k1", priv.PublicKey()) // the process that seals
opener, err := kekhpke.NewKEK("k1", priv)                // the process that opens
kek := envelope.WithOlder(opener, oldStaticKEK)  // and opens what a symmetric key sealed
```

### Byte Encryption

`crypto/encrypt` is the AES-256-GCM primitive over bytes; it binds nothing
and rotates nothing, so values at rest use a Box instead. Objects in storage
use `infra/storage/encryption`, a streaming AEAD with a key per object.

```go
gcm, err := encrypt.NewGCM(key32) // tink.AEAD
sealed, err := encrypt.EncryptBytesAAD(gcm, plaintext, aad) // nonce || ciphertext || tag
opened, err := encrypt.DecryptBytesAAD(gcm, sealed, aad)
```

### Rotating Audit Log Keys

`auditlog.WithChainKeys` takes `ChainKey{ID, Key}` values, newest first. The
newest key seals new events with its ID bound into the HMAC; older keys only
verify. The Logger appends a rotation marker sealed by the new key before its
first event (`Logger.RecordRotation` at startup writes it at once).
Verification refuses an event sealed by a key older than the latest marker.
Appends never seal with a key older than the chain head's, so replicas sharing
a store roll in two steps: first every replica gets the new key through
`WithNextChainKeys(new)` (it verifies with it and follows a head sealed by it),
then every replica seals with it. A replica that does not know the head's key
refuses to append (`auditlog.ErrChainHeadUnknown`); see
[credential-rotation.md](credential-rotation.md).
`WithCursorKeys(newest, older...)` accepts cursors of older cursor keys.

```go
logger := auditlog.New(store,
    auditlog.WithChainKeys(auditlog.ChainKey{ID: "2", Key: k2}, auditlog.ChainKey{ID: "1", Key: k1}),
    auditlog.WithCursorKeys(cursorKey2, cursorKey1), // drop cursorKey1 once old cursors expired
)
_ = logger.RecordRotation(ctx)
record, err := store.RetentionRecord(ctx, retentionKey) // sealed by the sweeps (Logger.Prune or ApplyCut)
v := record.Verification(period, minimum, time.Now())
v.Anchor = lastHead
head, err := logger.Verify(ctx, v)
// keep the whole head (head.MarshalText: events:keyID:hmac:at) as the next anchor, out of reach of whoever writes the store
```

Without an anchor, verification shows only that the stored events form one
chain under the listed keys: deleting the newest events is not detected, and
whoever holds any listed key can replace the tail from a point that key
sealed (a retired key: from before its rotation marker). With an anchor, the
anchored event and everything before it are fixed, and no event from it on
may carry a key older than the anchored one: take an anchor right
after every rotation, and verify with the anchor before every retention run:
once retention removed the anchored event and later ones, verification
returns `auditlog.ErrAnchorPruned`, since the anchor no longer proves the
tail. The sealed `auditlog.RetentionRecord` gives the watermark, `Removed`
(positions then count from the first event ever, and a gone anchor past the
removed events fails with `auditlog.ErrChainBroken`, as a cut tail) and
`PrunedBefore` (the earlier of the recorded cut and now minus the longer of
period and minimum, so a gone anchor written since fails the same way).
Retention runs as `logger.Prune(ctx, retentionKey, period, minimum, now)`
where one role holds the chain keys and may delete, or as `ComputeCut` plus
`Cut.Encode` in the verifying role and `DecodeCut` plus `ApplyCut` in the
removing one.
Operator tooling that holds only the chain keys verifies with
`auditlog.VerifyStore`. Keep a retired chain key listed while events it
sealed are kept.

## Envelope Encryption

`crypto/envelope` seals each value under its own DEK, wrapped by a KEK.
A service that holds its keys itself uses `crypto/envelope/kekstatic`, or
`crypto/envelope/kekhpke` when the process that seals must not open;
cloud KMS KEKs live in split modules so services only pull the SDK they
use: `crypto/envelope/awskms`, `crypto/envelope/azurekeyvault`,
`crypto/envelope/gcpkms`, and `crypto/envelope/vaulttransit`.

Credential rotation across DB, Redis, brokers, storage, CSRF, signed requests,
JWT, PASETO, and KMS/Vault is summarized in
[credential-rotation.md](credential-rotation.md).

Per-backend constructors are named `NewKEK` (each backend ships its own
type, so the verb stays explicit at the call site). Wrap an Encryptor
around any KEK with `envelope.NewEncryptor(kek)`.

Azure support uses Azure Key Vault or Managed HSM `WrapKey`/`UnwrapKey`.
Configure the Azure `azkeys.Client` with the deployment's credential, vault
URL, retry policy, and transport, then construct
`azurekeyvault.NewKEK(client, azurekeyvault.Config{KeyName: "orders-dek"})`.
Leave `KeyVersion` empty to wrap with the current primary key version; the
envelope records Azure's version-qualified KID so old records unwrap with the
exact version that produced them.

Vault support is specifically HashiCorp Vault Transit. Configure the Vault
client with address, token, namespace/TLS/retry policy, then construct
`vaulttransit.NewKEK(client, vaulttransit.Config{KeyName: "orders-dek"})`.
Optional `Config.Context` maps to Vault Transit `context`, so the Transit key
must be `derived=true` when that field is set.

The blob format is v3: keyID length is uint16 and the body AAD is
`domainSep || varint(len(callerAAD)) || callerAAD`; it is the only one that
opens.

## HMAC Webhook Signing

Stripe-model webhook signatures:

```go
// Sender:
secret := signing.NewSecret([]byte("0123456789abcdef0123456789abcdef"))
sig, ts, err := signing.Sign(secret, body)
// sig = "sha256=<hex>", ts = unix timestamp
req.Header.Set("X-Signature", sig)
req.Header.Set("X-Timestamp", strconv.FormatInt(ts, 10))

// Receiver:
secret := signing.NewSecret([]byte("0123456789abcdef0123456789abcdef"))
tsHeaders := r.Header.Values("X-Timestamp")
sigHeaders := r.Header.Values("X-Signature")
if len(tsHeaders) != 1 || len(sigHeaders) != 1 {
    httpx.WriteError(w, 401, "invalid signature")
    return
}
ts, err := strconv.ParseInt(strings.TrimSpace(tsHeaders[0]), 10, 64)
if err != nil {
    httpx.WriteError(w, 401, "invalid signature")
    return
}
if err := signing.Verify(secret, body, ts, strings.TrimSpace(sigHeaders[0]), signing.DefaultSignatureMaxAge); err != nil {
    httpx.WriteError(w, 401, "invalid signature")
    return
}
```

`DefaultSignatureMaxAge` = 5 minutes. Constant-time comparison. No nonce — add external nonce store if within-window replay prevention is needed.

## Signed HTTP Requests (Replay-Protected)

Use `httpx/sign` with `httpx/middleware/signedrequest` for machine-to-machine
HTTP calls that need body, host, path, timestamp, nonce, and selected header
binding. Verification requires a `NonceStore`; use the in-memory store only for
single-instance deployments and a shared store such as Redis for multi-replica
services.

```go
// Receiver:
nonceStore := signedrequest.NewMemoryNonceStore(10 * time.Minute) // single instance
verifyMW := signedrequest.Middleware(keyResolver, nonceStore,
    signedrequest.WithRequiredHeaders("X-Tenant-ID"),
)

// Sender:
base := httpx.NewHTTPClient(10*time.Second, tlsConfig)
client := &http.Client{
    Transport: sign.Wrap(base.Transport, hmacKey, "key-2026-05",
        sign.WithIncludeHeaders("X-Tenant-ID"),
    ),
    Timeout: 10 * time.Second,
}
```

For outbound key rotation, pass a reloading key store to `sign.WrapKeyStore`
instead of rebuilding the HTTP client:

```go
client.Transport = sign.WrapKeyStore(base.Transport, keyStore,
    sign.WithIncludeHeaders("X-Tenant-ID"),
)
```

Pinned canonical headers must be singleton valid HTTP header values. The signer
and verifier reject duplicate values and control characters in `Content-Type`,
signature headers, and any headers listed in `WithIncludeHeaders` /
`WithRequiredHeaders`.
Nonce generation failures are returned as signing errors so callers can fail the
request without reusing or downgrading the nonce.
Key IDs used by `crypto/signing.StaticKeyStore` and `httpx/sign` must be
non-empty bounded header-safe tokens; rotate by adding a new safe ID and making
it current, not by changing the bytes under an unsafe or ambiguous ID.
Use `httpx/sign` with `httpx/middleware/signedrequest` for all service-to-service
HTTP signing. The legacy `httpx/reqsign` package was removed in v2.0.0.

## JWT Verification (JWKS)

Auto-refreshing JWKS provider for asymmetric JWT verification:

```go
// Setup (in Builder, jwt.Module does this automatically):
provider := jwtutil.NewProvider(
    cfg.JWKSURL,
    httpx.NewHTTPClient(5*time.Second, nil),
    10*time.Minute, // refresh interval
    jwtutil.WithExpectedIssuer(cfg.JWTIssuer),
    jwtutil.WithExpectedAudience("my-service"),
)
go func() {
    if err := provider.Run(ctx); err != nil {
        logger.Error("jwt provider stopped", "err", err)
    }
}() // retries initial fetch indefinitely; one Run per provider

// In middleware (automatic via auth.JWT):
claims, err := provider.VerifyContext(r.Context(), tokenString, time.Now())
// claims.ID, claims.Subject, claims.Permissions, claims.Scopes
```

Pass `nil` for the HTTP client to use jwtutil's default JWKS client
(5s timeout, 64 KiB response-header cap, TLS 1.2+ floor). Use a custom
client only when you need service-mesh routing or additional transport
instrumentation. JWKS URLs must be absolute `https://` URLs without
embedded credentials; local `http://` endpoints require the explicit
`jwtutil.WithAllowInsecureURL()` opt-in.
`Provider.Run` returns an error for nil contexts, nil receivers, and duplicate
starts. Treat providers as one-shot lifecycle components; construct a new
provider instead of restarting a stopped one.

### Explicit additional JWT strings at issuance

Use the maintained `jwtutil.SigningProvider` for rotating asymmetric issuance.
Configure `WithSigningStringClaims("sid", "sv")` when an application requires
signed session bindings, then call `SignWithStringClaims(ctx, claims, fields)`.
Verifier extraction remains `WithStringClaims("sid", "sv")`; it is not an issuer
policy. Existing `Sign`/`SignContext` always omit extra verified strings.

The frozen allowlist defaults empty, accepts up to 16 unique ASCII identifiers
(1..64 bytes), and rejects registered JWT, kit permissions/scopes and JWS header
names. Additional values must be nonempty control-free UTF-8 up to 2048 bytes;
total name/value bytes are limited to 8192. The encoded token must also fit the
maintained verifier's 16 KiB limit before issued-JTI recording. Invalid extras
produce `ErrSigningStringClaims` without disclosing their names or values.

Each call snapshots its map before signing; do not concurrently mutate the map
during that initial read. Issuer/audience, key rotation/kid, expiry/JTI, recorder,
stale/closed behavior remain the same maintained path. These are issuance
primitives, not an authorization decision; consumers check context and
current authority before and after releasing credentials and validate their own
claim semantics. Do not place secrets in claims: JWT payloads are only encoded.

### JWT Revocation

Use a shared cache backend when a service needs logout / admin-revoke semantics.
The revocation key is based on `iss` + `jti` and expires with the token.

```go
revocations := revocation.New(cacheBackend) // data/cache.Cache-compatible
provider := jwtutil.NewProvider(
    cfg.JWKSURL,
    httpx.NewHTTPClient(5*time.Second, nil),
    10*time.Minute,
    jwtutil.WithExpectedIssuer(cfg.JWTIssuer),
    jwtutil.WithExpectedAudience("my-service"),
    jwtutil.WithRevocationChecker(revocations),
)

// Logout / admin revoke:
claims, err := provider.VerifyContext(r.Context(), tokenString, time.Now())
if err == nil {
    err = revocations.Revoke(r.Context(), claims)
}
```

Tokens must carry a `jti` claim to participate in revocation. When a
revocation checker is configured, missing `jti` fails closed.

**Env vars:**
| Variable | Default | Notes |
|---|---|---|
| `JWKS_URL` | unset | Required by services that register `jwt.Module(jwksURL, ...)` or construct a `jwtutil.Provider` |
| `JWT_CACHE_TTL_MINUTES` | `5` | Key cache TTL |

### Testing JWTs

```go
// ParseKeySetFromPEM takes the PEM-encoded verification (public) key.
ks, _ := jwtutil.ParseKeySetFromPEM(testPubKeyPEM, "test-kid")
// NewProviderWithKeySet panics unless an issuer policy AND an audience
// policy are supplied (RFC 7519 confused-deputy guard). In tests use the
// explicit allow-any opt-outs or pin the expected values.
provider := jwtutil.NewProviderWithKeySet(ks, // no HTTP fetch
    jwtutil.WithExpectedIssuer("https://issuer.test"),
    jwtutil.WithExpectedAudience("test-audience"),
)
```

## Browser OIDC and Canonical Principal

For a browser/BFF service, use `app/oidc` plus `auth/oauth2/redis` for the
standards flow, server-side session, and callback state. `app/oidc` rejects
memory session/state stores unless `WithInMemoryStoresForTesting()` is passed
explicitly, so a production browser deployment cannot accidentally lose login
state during replica changes. This works with generic OIDC providers such as Auth0, Keycloak/Ory,
Cognito, and Google without provider SDKs. Firebase browser sign-in is a
client-SDK flow; verify the Firebase-issued JWT at an API boundary with the
normal JWKS path instead of treating it as an OIDC browser RP.

An application that keeps its own sessions (its own cookie and session
table), or whose providers are configured at runtime, uses `oauth2.Flow`
instead: `Start` returns the authorization URL for a `Config` given per
sign-in, `Finish` returns the verified issuer, subject and claims, and the
application mints its session itself. Give each provider its own callback URL:
`Finish` refuses an answer at another provider's URL, from another issuer
than the state holds, or with a missing or wrong `iss` where the provider
announces it (RFC 9207), before any code is exchanged. `auth/oauth2/redis` `Store.States()`
holds the state and consumes it with GETDEL. For back-channel logout, `Flow.VerifyLogoutToken(ctx, cfg, raw, admit...)`
checks the posted `logout_token` against that provider, records its jti (in
the same Redis store; a replay fails here) and runs `admit` (for example a
budget per provider that only verified first deliveries spend; a refusal
forgets the jti); forged tokens make the provider's keys
be fetched at most once a minute, through the guarded client itself (its redirect policy holds;
at most 1 MiB). A token is invalid for its key only after a fetch that started after it
arrived and succeeded; otherwise it fails with `LogoutKeysBusyError` (a fetch too soon, a
failed fetch, a wait whose context ended): answer 503 with `Retry-After` and log the error
(`redact.Error`, `redact.ErrorMessage`): it unwraps to why the keys could not be fetched; the application ends the sessions it recorded for
`Result.SID`, or for the subject when the token has no sid. Tests run against
`auth/oauth2/oauth2test.NewIssuer`, a local provider.

```go
flow, _ := oauth2.NewFlow(redisStore.States(), oauth2.WithFlowHTTPClient(guarded))
url, err := flow.Start(w, r, oauth2.StartRequest{Config: cfg, Key: providerID})
// callback:
res, err := flow.Finish(w, r, func(ctx context.Context, key string) (oauth2.Config, error) { return load(ctx, key) })
```

## SAML 2.0 Service Provider

`auth/saml.Flow` is the SAML counterpart of `oauth2.Flow` for applications
that keep their own sessions. `Start` signs an AuthnRequest (RSA-SHA256,
HTTP-Redirect) for a `Config` given per sign-in, keeps it under a random
RelayState in a `RequestStore` for 10 minutes and sets a `__Host-` binding
cookie (SameSite=None: the identity provider posts back cross-site).
`Finish` reads the posted answer (at most 256 KiB), checks the cookie
against the stored request before taking it once (a leaked RelayState
cannot use up another browser's sign-in), requires the configuration's ACS
path and identity provider, and verifies the answer:

- Before signatures are checked, every shape that signature wrapping
  (XSW 1 to 8) or comment truncation needs is refused: exactly one
  Assertion in the whole document, a child of the Response, signed itself;
  a Signature only as the Assertion's or the Response's child, one each,
  with one Reference to its parent's ID and only enveloped-signature plus
  exclusive c14n; no ds:Object, comment, directive, processing
  instruction, repeated or prefixed ID or encrypted element; SHA-256 or
  better only; at most 32 levels deep.
- gosaml2 and goxmldsig then verify that assertion, trying the provider's
  certificates one at a time, so a rotation with two certificates works
  without KeyInfo. Keys under RSA 2048 or P-256 are refused in the
  `Config` and the metadata. A signed Response does not make an unsigned
  assertion acceptable.
- On the verified data: Destination and Recipient are the ACS URL, the
  Audience is the SP entity ID, both InResponseTo name the stored request,
  the confirmation is bearer, NotBefore/NotOnOrAfter hold with 2 minutes
  skew, both IssueInstants are at most 5 minutes old, and the NameID has
  the configured format (persistent by default).
- The signed assertion's ID is recorded in the `ReplayCache` until
  NotOnOrAfter; a second use fails with `ErrReplay`.
- `StartRequest.ForceAuthn` asks the provider to authenticate the user
  again (a recent sign-in before a sensitive change). `Finish` then
  refuses an assertion whose AuthnInstant is missing or more than a minute
  older than the request (auth/oauth2's skew for auth_time) with
  `ErrNotReauthenticated`: a provider that reused its session. Every
  `Result` carries `AuthnInstant`.

`Result.Attributes` are keyed by Name, the key to read; `FriendlyNames`,
which a provider chooses freely, are kept apart. An answer without
RelayState (IdP-initiated) fails with `ErrIdPInitiated`. Encrypted
assertions, single logout and the artifact binding are not supported.
`auth/saml/cache.New(backend, prefix)` implements both stores on
`data/cache` (`rediscache` takes requests with GETDEL, Redis 6.2 or later,
and records replays with SET NX). `saml.Metadata` publishes the SP's
metadata with the signing certificate only; it checks only `SPEntityID`,
`ACSURL`, `SPKey` and `SPCertificate`, so the SP publishes it before its
identity provider is set up (the provider is configured from it).
`saml.ParseIdPMetadata` reads one provider's EntityDescriptor and checks
neither its signature nor validUntil: the metadata must come over a
trusted channel (pasted by an administrator, or verified https from the
provider's host). Tests run against `auth/saml/samltest`, a local identity
provider that also writes the malformed answers.

```go
store := samlcache.New(redisCache, "saml:")
flow := saml.NewFlow(store, store)
url, err := flow.Start(w, r, saml.StartRequest{Config: cfg, Key: providerID})
// ACS:
res, err := flow.Finish(w, r, func(ctx context.Context, key string) (saml.Config, error) { return load(ctx, key) })
```

An application that calls a third party's API on a person's behalf (an MCP
server, a meeting tool) is that party's OAuth client, not a relying party:
`oauth2.Connector` runs the code flow with PKCE (S256) and the resource
indicator (RFC 8707) without OpenID Connect. `Start` takes the `Provider`
(endpoints from discovery or configuration, and `AuthParams` the server
needs in the authorization request, such as `access_type=offline`), a caller key (`Binding`, such
as user and session) and the caller's `Data`; `Finish` takes the state once,
refuses another binding and an answer of another issuer (RFC 9207), and
exchanges the code. The caller seals the returned tokens with
`crypto/envelope` and keeps them fresh with `Fresh`, which refreshes ahead
of expiry under the caller's lock (`TokenStore.UpdateToken`), so a rotating
refresh token is redeemed once across processes.

```go
c, _ := oauth2.NewConnector(redisStore.States(), oauth2.WithConnectorHTTPClient(guarded))
url, err := c.Start(ctx, oauth2.ConnectStart{Provider: p, Binding: userID + "/" + sessionID, Data: connectionJSON})
// callback:
got, err := c.Finish(ctx, userID+"/"+sessionID, oauth2.AnswerFrom(r.URL.Query()), resolve)
// before each call:
tok, err := c.Fresh(ctx, p, stored, connectionTokens) // ErrGrantRefused: connect again
```

```go
redisStore := oauth2redis.New(redisClient, oauth2redis.WithPrefix("orders:oidc:"))
oidcModule := appoidc.Module(oauth2.Config{
    Issuer: "https://issuer.example.com", ClientID: cfg.OIDCClientID,
    ClientSecret: secret.NewFromString(cfg.OIDCClientSecret),
    RedirectURL: "https://app.example.com/oauth/callback",
},
    appoidc.WithSessionStore(redisStore.SessionStore()),
    appoidc.WithStateStore(redisStore.States()),
)
app.New("orders", version, base).With(oidcModule).Router(...).Run()
```

`security/identity.Principal` is the provider-neutral object stamped by the
HTTP and gRPC authentication paths. Build a `MappingProfile` to opt in to
specific verified provider claims; the zero profile maps only the verified
subject. It never exposes an unbounded raw claim map or a bearer token to
business handlers. Set `MappingProfile.AllowMissingClaims` when selected
claims are optional: absent claims stay empty instead of answering 401, while
malformed present claims still fail closed. Keep Redis protected with
TLS/authentication, enable `oauth2redis.WithEncryption(keys...)` (an `envelope.Box` over the keys,
first key encrypts, all keys decrypt) and never log stored session values.

Browser-session extras, all opt-in:

- `appoidc.WithClientOption(oauth2.WithTokenRefresh(leeway))` refreshes an
  access token that expires within `leeway` when the session holds a refresh
  token (single-flight per session, re-read before refresh, persisted). A
  provider rejection (a 4xx other than 408 and 429) or invalid refreshed ID
  token deletes the session; a transport, 408, 429 or 5xx failure keeps serving the session until the access token
  expires.
- `appoidc.WithClientOption(oauth2.WithRPInitiatedLogout(postLogoutURI))`
  makes `POST /oauth/logout` answer `200 {"logout_url": ...}` (the provider
  `end_session_endpoint` with `client_id`, `id_token_hint`,
  `post_logout_redirect_uri`) instead of 204. The frontend navigates there.
- `appoidc.SessionClaims(ctx)` / `appoidc.DecodeSessionClaims(ctx, &dst)` read
  the verified ID-token claims of the session, including object/array claims
  that a string-only `Principal` cannot carry.
- `oauth2.WithAbsoluteSessionLifetime(d)` caps a session at creation+d
  (refresh and sliding TTL never extend it). `oauth2.WithIdleTimeout(d)` ends
  sessions without user-initiated requests for d; send
  `X-Background-Request: 1` (or set `oauth2.WithBackgroundRequest(ctx)` in
  middleware) on polling and realtime-token renewal so they do not count.
  Idle timeout requires a store with compare-and-set (memory, redis).
- `oauth2.WithRefreshOutageGrace(d)` keeps sessions up to d past access-token
  expiry while refresh fails with transport, 408, 429 or 5xx errors; another
  4xx still logs out.
- With `auth/oauth2/redis`, token refresh is serialized across replicas
  (per-session SET NX PX lock); a waiting replica reuses the other's tokens.
- `appoidc.WithBackChannelLogout()` mounts `POST /oauth/backchannel-logout`
  (register as `backchannel_logout_uri`). Logout tokens are verified
  (signature, iss, aud, exp, iat window, jti replay, events, sid/sub, no
  nonce) and the matching sessions deleted. `client.DeleteSessionsBySubject(ctx,
  sub)` revokes a user's sessions (e.g. membership removal);
  `oauth2.WithSessionRevocationHook(fn)` lets the app disconnect realtime
  connections of that subject.
- Step-up: `appoidc.SessionAuthentication(ctx)` returns `amr` and
  `auth_time`; redirect to `/oauth/login?prompt=login&max_age=0` for a fresh
  login. The callback rejects an `auth_time` older than the request allows
  (`prompt=login` alone is not verifiable; always pair it with `max_age`).

```go
appoidc.Module(cfg,
    appoidc.WithSessionStore(redisStore.SessionStore()),
    appoidc.WithStateStore(redisStore.States()),
    appoidc.WithBackChannelLogout(),
    appoidc.WithClientOption(oauth2.WithTokenRefresh(time.Minute)),
    appoidc.WithClientOption(oauth2.WithAbsoluteSessionLifetime(12*time.Hour)),
    appoidc.WithClientOption(oauth2.WithIdleTimeout(30*time.Minute)),
    appoidc.WithClientOption(oauth2.WithRefreshOutageGrace(10*time.Minute)),
    appoidc.WithClientOption(oauth2.WithSessionRevocationHook(disconnectRealtime)),
)
```

```go
var c struct {
    Roles map[string]map[string]string `json:"urn:example:roles"`
}
if err := appoidc.DecodeSessionClaims(r.Context(), &c); err != nil { ... }
```

### Service-to-service OAuth

Use `oauth2.NewClientCredentials` for outbound OAuth client-credentials
tokens. It caches a token until shortly before expiry and serializes refresh
work, so concurrent callers do not stampede the token endpoint. Register it
as a `runtime/lifecycle.Component` to refresh independently of request load;
`HealthCheck()` is a critical readiness dependency. It emits bounded
cache-hit, refresh-success, refresh-failure, and refresh-latency metrics and
never labels them with client IDs or token material.

```go
tokens, err := oauth2.NewClientCredentials(oauth2.ClientCredentialsConfig{
    TokenURL: cfg.TokenURL, ClientID: cfg.ClientID,
    ClientSecret: secret.NewFromString(cfg.ClientSecret),
    Scopes: []string{"orders.write"},
})
if err != nil { return err }
token, err := tokens.Token(ctx) // refresh observes ctx deadline/cancellation
req.Header.Set("Authorization", token.Type()+" "+token.AccessToken)
```

## OAuth 2.1 Authorization Server (MCP)

`auth/oauth2/server` lets an MCP client (or any OAuth client of one
resource) sign in with the MCP authorization specification instead of a
pasted API key. The service is its own authorization server: it signs
people in, shows a consent page and keeps grants; the package does the
protocol.

```go
srv, err := server.New(server.Config{
    Issuer:                "https://example.com",
    Resource:              "https://example.com/mcp",
    AuthorizationEndpoint: "https://example.com/connect", // the consent page
    TokenEndpoint:         "https://example.com/oauth/token",
    RevocationEndpoint:    "https://example.com/oauth/revoke",
    RegistrationEndpoint:  "https://example.com/oauth/register",
    Scopes:                []string{"items:read", "items:write"},
    AccessPrefix: "ex_oat_", RefreshPrefix: "ex_ort_", CodePrefix: "ex_oac_",
}, store, grants, server.WithMetadataDocuments(guardedClient))

mux.Handle("POST /oauth/token", srv.TokenHandler())
mux.Handle("POST /oauth/revoke", srv.RevocationHandler())
mux.Handle("POST /oauth/register", limiter(srv.RegistrationHandler()))
mux.Handle("GET "+server.ServerMetadataPath, srv.ServerMetadataHandler())
mux.Handle("GET "+server.ResourceMetadataPath+"/mcp", srv.ResourceMetadataHandler())
```

The consent page calls `srv.Authorize(ctx, r.URL.Query())`, keeps the
request on the server, shows `req.ProvenHost()` and warns when `!req.Client.Confirmed()`,
creates the grant on yes and redirects to `srv.Approve(ctx, req,
grantID, ref)` (or `srv.Deny(req)`). The resource answers a call
without a token with 401 and `WWW-Authenticate: srv.Challenge()`, looks
up a token with `srv.AccessToken`, then checks the grant and its scopes
itself; a call that needs more scopes gets 403 with
`srv.InsufficientScope(needed)`.

`Grants.End` is where the application revokes: it is called for a code
or refresh token used twice and for RFC 7009 revocation, so audit and
queued work follow the application's own rules. A refresh token is
`<prefix><family>.<secret>`; the store keeps one `Family` per grant, so
storage stays bounded however often a grant refreshes, and a copy of any
earlier token of the family ends the grant at any age (RFC 9700 section
4.14.2). A retry of the previous token within `RefreshGrace` gets the
same answer instead of ending the grant; an unknown family ends nothing.
Run `srv.Sweep(ctx)` from a cron job: it deletes what is over, the
previous tokens and sealed answers past the grace, and dynamic clients no
grant names.

## API Keys (Opaque, External-Facing)

Use opaque API keys for external/customer/AI-agent access — the convention
OpenAI, Anthropic, Stripe and GitHub all use. Prefer these over JWTs when the
credential is long-lived and must be **revocable on demand**; prefer JWTs (above)
for your own short-lived sessions where statelessness matters.

A key is a high-entropy random secret shown to the owner **exactly once**; only
its SHA-256 hash is stored. The token format is `<prefix>_<id>_<secret>` — the
public `id` is an indexed lookup key, so verification is one indexed read plus
one constant-time hash compare. SHA-256 (not argon2/bcrypt) is correct here:
the secret already carries 256 bits of entropy, so a slow KDF buys nothing and
its per-row salt would make lookup-by-hash impossible.

```go
// Issue (privileged side — behind an authenticated admin endpoint):
mgr := apikey.NewManager(repo) // repo: apikey.Repository (postgres or in-memory)
key, token, err := mgr.Issue(ctx, apikey.IssueOptions{
    Owner:     "tenant-1",
    Scopes:    []string{string(scopeOrdersRead)}, // strings; validated at the edge
    ExpiresAt: time.Now().Add(90 * 24 * time.Hour),
})
// Deliver token.RevealString() to the owner ONCE; never log or store it.
// Only `key` (with the hash) is persisted by Issue.
```

```go
// Authenticate (request path) — wire via the app module at PhaseAuth:
return app.New("my-service", version, base).
    With(apikey.Module(repo)). // app/apikey: extracts, verifies, attaches scopes
    Router(...).Run()

// Or inline with the middleware package directly:
h = apikeymw.Middleware(apikeymw.Config{Repository: repo})(
    apikeymw.RequireScopes(scopeOrdersRead)(next), // 403 if the key lacks it
)
// In handlers: apikeymw.OwnerFromContext(r), KeyIDFromContext(r), ScopesFromContext(r)
```

The middleware reads `Authorization: Bearer <token>` (or `X-API-Key`), returns
401 for missing/malformed/expired/revoked/unknown keys (never revealing which
ids exist), and 403 when a required scope is absent. `RequireScopes` validates
its scopes against the shared authz registry at **construction**, so a typo
panics at startup instead of silently rejecting every request.

**Rotation with overlap** — issue a replacement while the old key keeps working
for a grace window, so clients can migrate without an outage:

```go
newKey, newToken, err := mgr.Rotate(ctx, oldKeyID, 24*time.Hour)
// old key stays valid for 24h, then stops; new key inherits owner/scopes/kind.
mgr.Revoke(ctx, keyID) // immediate kill
```

Rotation needs no special storage: `Rotate` schedules the old key's revocation
at `now + overlap`, and `Verify` treats a future `RevokedAt` as "still valid
until then."

**Key kinds:** `apikey.KindAPI` (default) authenticates requests;
`apikey.KindRoot` marks keys permitted to manage other keys — gate your
issuance endpoint on it.

**Testing:** `apikey.NewMemoryRepository()` is a drop-in `Repository` for unit
tests; the Postgres implementation lives in `data/apikey/postgres` (embed
`postgres.Migrations`). See `examples/api-gateway` (`/api/keys-demo` route) for
end-to-end wiring.

## mTLS

```go
// Load from env (TLS_CA_CERT, TLS_CERT, TLS_KEY):
tlsCfg := netutil.LoadTLS()
if err := tlsCfg.Validate(); err != nil { return err }

// Server: TLS 1.3, requires verified client certificates by default
serverTLS, _ := tlsCfg.ServerTLS()

// Gateway-fronted services can explicitly downgrade to verify-if-present:
gatewayTLS, _ := tlsCfg.ServerTLS(netutil.WithOptionalClientCert())
serverLog := slog.NewLogLogger(logger.Handler(), slog.LevelWarn)
srv := httpx.NewServer(addr, handler, httpx.WithTLSConfig(serverTLS), httpx.WithErrorLog(serverLog))

// Client: presents client cert, verifies server against CA
clientTLS, _ := tlsCfg.ClientTLS()
client := httpx.NewHTTPClient(10*time.Second, clientTLS)
```

Set all three env vars together. If any is empty, TLS is disabled.

To alert before a certificate ends, register
`netutil.NewCertificateMetricsCollector(src, "internal")` over the
`CertificateSource` (`infra.TLSCertSource` under the Builder). On every
scrape it reads the source, so a reload shows at once, and reports
`tls_certificate_expiry_timestamp_seconds{source, certificate}` for the
leaf (`certificate="leaf"`: the server certificate, or the client
certificate of a source without one) and for the trusted CA its chain ends
in (`certificate="ca"`), also after either has ended. Alert on
`tls_certificate_expiry_timestamp_seconds - time() < 14 * 86400`. The name is
a static label value, one per source: a second collector of that name over
another source is an error.

`httpx/middleware/auth` and `grpcx/interceptor` both use
`security/mtlsidentity` to normalize allowed SAN/CN identities. Use the same
package for custom transports so DNS SANs, URI SANs, empty entries, and invalid
identity errors behave consistently across HTTP and gRPC.

## Masking (Log Sanitization)

```go
masking.MaskURL(url)         // "https://example.com/***"
masking.MaskString(apiKey, 4) // "sk-p****" or "[REDACTED]" if too short
masking.MaskMapValues(m)      // copy with all values = "***"
```

## SSRF Prevention

```go
// Validate user-supplied URL doesn't resolve to private IP:
ip, err := netutil.ResolveAndValidate(ctx, userHost, nil)
if err != nil {
    return apperror.NewValidation("URL resolves to private network")
}

// Full SSRF-safe HTTP transport (prevents DNS rebinding):
transport, resolvedIP, err := netutil.SSRFSafeTransport(ctx, userHost, nil)
if err != nil { return err }
client := &http.Client{Transport: transport, Timeout: 10*time.Second}
resp, err := client.Get("https://" + userHost + "/webhook")
```

`IsPrivateIP` covers: RFC 1918, loopback, link-local, CGNAT, Teredo, 6to4, NAT64.
The transport tries every permitted address, IPv6 and IPv4 alternating, the
next when one does not answer; on an IPv6-only host `WithNAT64(prefix)` accepts
DNS64 answers, and `WithSynthesizedNAT64()` also reaches IPv4-only names
through the gateway without DNS64.

A client that is not net/http dials through `SSRFSafeDialer(resolver, ...opts)`, a
DialContext that checks the target on every call; a refusal wraps `ErrBlocked`, an
unresolved name `ErrUnresolved` (retry it), so test them with `errors.Is`.

**Important:** Create a new `SSRFSafeTransport` per request — the resolved addresses may go stale.
The transport is pinned to the host it resolved at construction and rejects
later requests that try to dial a different host through the same client.

Use `SSRFSafeClientFollowRedirects(maxHops, ...)` only when redirects are part
of the upstream contract. It validates the initial request URL and every
redirect hop, then re-resolves each dial through the SSRF guard.

### Egress to addresses callers name, with a host allowlist

For calls to URLs a user or an admin names (webhooks, an identity provider's
discovery and tokens, a file URL), `NewEgressClient(opts...)` returns one
long-lived `*http.Client` whose dialer resolves through the system and judges
every address in `net.Dialer.Control`, at connect time, so neither a redirect
nor DNS rebinding reaches a private network. Public addresses pass, over https
only. `WithEgressHosts(func(ctx, host, port) (bool, error))` lists hosts and
ports an admin allowed: such a host may use http and reach
`DefaultInternalRanges` (loopback, RFC 1918, unique-local, CGNAT;
`WithEgressInternalRanges` replaces them). Link-local and the cloud metadata
addresses inside those ranges are never reachable. No proxy is taken from the
environment. Redirects are bounded (`WithEgressMaxRedirects`, 3), never go
from https to http, never lead from a host not listed into a listed one, and
drop the headers named by `WithEgressStripOnRedirect(prefixes...)` on another
host. `WithEgressMaxResponse(n)` fails a body read past n bytes with
`ErrEgressResponseTooLarge`; every refusal wraps `ErrEgressRefused`.
`WithEgressBreaker(netutil.EgressBreaker{Threshold, Cooldown, MaxHosts, Key, Slow})`
keeps a circuit breaker per host (`circuitbreaker.Keyed`; defaults 5 failures
in a row, one minute, 1024 hosts): no answer or a 408 or 5xx is a failure; a
429, a refused call and a canceled one are not; while a host's breaker is open
its calls fail at once with `ErrEgressHostDown` (also
`circuitbreaker.ErrCircuitOpen`). `Key` replaces the host and port as what a
breaker guards (an owner and URL from the request's context, so one owner's
failing endpoint on a shared host pauses no one else's; empty: no breaker).
`Slow` counts an answer whose headers took longer as a failure too, so a
receiver that answers only near the caller's timeout is paused as well.
`EgressDialer(opts...)` is the guarded DialContext alone. In tests,
`WithEgressNetworks(127.0.0.0/8)` lets a loopback server stand for a public
host and `WithEgressRootCAs` trusts its certificate.

```go
client := netutil.NewEgressClient(
    netutil.WithEgressHosts(allowlist.Allowed), // host and port an admin listed
    netutil.WithEgressStripOnRedirect("X-Example-"),
    netutil.WithEgressBreaker(netutil.EgressBreaker{}), // pause a host that keeps failing
)
```

### Internal networks and NAT64

`WithAllowedNetworks(prefixes...)` opens only the listed private networks.
Validate configured networks with `ValidateAllowedNetwork(p)` first: it
returns a log-safe error saying what is accepted (no wider than /8 or /48,
no IPv6 ranges that carry IPv4 addresses), where `WithAllowedNetworks`
panics.

On IPv6-only networks, `WithNAT64(prefix)` checks an address in the NAT64
prefix (DNS64 answers, or `prefix.Embed(v4)` for IPv4 literals) as the IPv4
address it carries: public IPv4 passes, private, loopback, link-local,
CGNAT, documentation and multicast do not. `ParseNAT64Prefix` accepts the
RFC 6052 lengths /32, /40, /48, /56, /64 and /96; `WellKnownNAT64` is
64:ff9b::/96.

### Dev Mode (localhost / private IPs)

During local development, services often talk to each other over localhost or
Docker-internal networks. Pass `WithAllowPrivateIPs()` to skip private-IP filtering:

```go
client, ip, err := netutil.SSRFSafeClient(ctx, "localhost", nil, netutil.WithAllowPrivateIPs())
```

A `slog.Warn` is emitted every time this option is active.

**Never use `WithAllowPrivateIPs` in production** — it completely disables SSRF protection.

## CSRF Protection (Double-Submit Cookie)

The `httpx/middleware/csrf` package implements the double-submit cookie pattern with
HMAC-signed tokens:

1. On every request, the middleware sets a `__csrf` cookie with a random token
   signed by a server-side HMAC secret (`HttpOnly=false`, `SameSite=Lax`,
   `Secure=true` by default).
2. The frontend reads the cookie via JavaScript and sends it back as the
   `X-CSRF-Token` header on mutating requests (POST, PUT, PATCH, DELETE).
3. The middleware verifies: (a) constant-time comparison of cookie and header
   values, and (b) the HMAC signature is valid (token was issued by this server).
4. Safe methods (GET, HEAD, OPTIONS) are exempt.

```go
csrfMiddleware := csrf.New(
    csrf.WithSecrets(cfg.CSRFSecret, cfg.PreviousCSRFSecrets...),
    csrf.WithAllowedOrigins("https://app.example.com"),
)
mux.Handle("/api/", csrfMiddleware(apiHandler))
```

For additional defense-in-depth, combine with `RequireJSONContentType`:
```go
csrfMiddleware := csrf.New(
    csrf.WithSecrets(cfg.CSRFSecret, cfg.PreviousCSRFSecrets...),
    csrf.WithAllowedOrigins("https://app.example.com"),
)
mux.Handle("/api/", csrfMiddleware(csrf.RequireJSONContentType(apiHandler)))
```

The frontend must include the token header on every mutating request:
```javascript
const csrfToken = document.cookie.match(/(?:^|;\s*)__csrf=([^;]*)/)?.[1];
fetch('/api/resource', {
    method: 'POST',
    headers: { 'X-CSRF-Token': csrfToken, 'Content-Type': 'application/json' },
    credentials: 'same-origin',
    body: JSON.stringify(data),
});
```

Options:
- `WithSecret(key)` — Required HMAC key (min 32 bytes).
- `WithSecrets(current, previous...)` — Zero-downtime rotation; signs new cookies with `current` and accepts previous secrets until the overlap window ends.
- `WithDevSecret()` — Local-development-only random per-process secret.
- `WithoutSecureCookieForLocalHTTP()` — Explicit local plain-HTTP opt-out; default is `Secure=true`.
- `WithAllowedOrigins(origin...)` — Origin/Referer allowlist; each entry must be a full `http(s)://host[:port]` origin with no path, query, fragment, userinfo, or trailing slash.
- `WithCookieName(name)` — Custom cookie name (default: `__csrf`).
- `WithHeaderName(name)` — Custom header name (default: `X-CSRF-Token`).
- `WithSameSite(mode)` — SameSite attribute (default: `Lax`).

**Note:** Use `csrf.New()` (cookie + signed-token double-submit with
Origin/Referer checks) for all new code. For defense-in-depth, wrap handlers
with `csrf.RequireJSONContentType` so simple-request forms cannot smuggle
state-changing payloads.

## Anti-Patterns

- **Never** hardcode encryption keys — use env vars or a KMS adapter.
- **Never** use encryption keys shorter than 32 bytes — `kekstatic.NewKEK` and `encrypt.NewGCM` reject them.
- **Never** log decrypted values — use `crypto/masking` to sanitize before logging.
- **Never** trust `X-User-Id` / `x-user-id` identity metadata without mTLS verification and an impersonation guard — use `auth.RequireS2SAuth` or `grpcx/interceptor.MTLSAuthUnary`.
- **Never** reuse `SSRFSafeTransport` across requests — DNS can change.
- **Never** skip SSRF validation on user-supplied webhook URLs.
- **Never** rely on a header-presence-only CSRF check for browser flows — use `csrf.New(...)` (signed double-submit token + Origin/Referer allowlist) with a shared secret.
- **Never** store API-key plaintext or log it — persist only the SHA-256 hash; `apikey.Generate`/`Manager.Issue` return the token once.
- **Never** run API keys through `crypto/passhash` (argon2) — that's for low-entropy passwords; high-entropy keys use the SHA-256 lookup hash in `security/apikey`.
- **Never** distinguish "unknown key" from "wrong secret" in responses — both are 401, as `httpx/middleware/apikey` does, so endpoints don't leak which key ids exist.

// Package saml is the kit's SAML 2.0 service provider for applications
// that keep their own sessions and configure identity providers at
// runtime, as [auth/oauth2.Flow] is for OpenID Connect.
//
// [Flow.Start] sends the browser to the identity provider with an
// AuthnRequest signed by the service provider's key (HTTP-Redirect
// binding), keeps the request under a random RelayState in a
// [RequestStore] and binds it to the browser with a cookie. [Flow.Finish]
// verifies what the provider posts to the ACS: the browser must hold the
// request's cookie before the request is taken once, and the answer must
// carry exactly one assertion, signed itself, that passes every check
// below; its ID is kept in a [ReplayCache] while it is valid.
//
// Signatures are checked by github.com/russellhaering/gosaml2 and
// goxmldsig. Before they run, the kit refuses every document shape that
// signature wrapping (XSW 1 to 8) or comment truncation need: a second
// assertion anywhere, an assertion that is not the Response's child or
// not signed itself, comments, directives, repeated IDs, SHA-1 and
// encrypted content. After them it checks what gosaml2 leaves to its
// caller or only warns about: Destination, Recipient, Audience,
// InResponseTo of response and confirmation, the validity period with a
// clock skew, IssueInstant's age and the NameID format. A response the
// provider sends unasked (IdP-initiated) is refused.
//
// [Metadata] is the service provider's metadata for an identity provider
// to import; it needs only the service provider's side of a Config, so it
// is published before the identity provider is set up.
// [ParseIdPMetadata] reads an identity provider's.
// The cache sub-package stores requests and used assertions in a
// data/cache backend (Redis for several replicas); samltest is a local
// identity provider for tests.
//
// # Do NOT use this package for
//
//   - Single logout, artifact binding, or an identity provider.
//   - Encrypted assertions: they are refused.
package saml

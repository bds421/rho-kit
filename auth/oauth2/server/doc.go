// Package server is the protocol half of an OAuth 2.1 authorization
// server for one protected resource, as the MCP authorization
// specification (2026-07-28 and 2025-11-25) asks of an MCP server:
// Authorization Server Metadata (RFC 8414), Protected Resource Metadata
// (RFC 9728), the authorization code grant with PKCE S256 only and the
// issuer in every authorization response (RFC 9207), resource indicators
// (RFC 8707), Client ID Metadata Documents, Dynamic Client Registration
// (RFC 7591), refresh-token rotation with reuse detection at any age in
// one record per grant (refresh-token families, RFC 9700 section
// 4.14.2), and revocation (RFC 7009).
//
// The application keeps what is its own: users, the consent page,
// grants and the scopes they carry, and the audit log. It answers the
// [Grants] port; this package never decides what a grant may do. Tokens
// are opaque and stored only as SHA-256 hashes (like security/apikey),
// so a revoked grant stops on the next call: there are no JWT access
// tokens.
//
// The package is transport-light: [Server] holds the protocol logic and
// [Server.TokenHandler], [Server.RevocationHandler] and
// [Server.RegistrationHandler] are the net/http endpoints. Persistence
// is the [Store] port; [NewMemoryStore] is for tests and single-process
// tools.
package server

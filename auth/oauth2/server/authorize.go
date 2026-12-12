package server

import (
	"context"
	"errors"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// challengePattern is an S256 code challenge: base64url of a SHA-256
// (RFC 7636 section 4.2), 43 characters.
var challengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// AuthorizationRequest is a checked authorization request, for the
// consent page to show and keep until the person answers. Keep it on the
// server (by an id the page holds), never in the browser: Approve trusts
// its client and redirect URI.
type AuthorizationRequest struct {
	Client      Client
	RedirectURI string
	// Scopes are what the client asked for, sorted, without duplicates;
	// empty when it named none.
	Scopes        []string
	State         string
	CodeChallenge string
}

// ProvenHost is where the code of this request is proven to go, the part
// a consent page shows beside the name anyone can claim: the host of a
// metadata document's URL, else the host (or private-use scheme) of the
// redirect URI this request uses, not of another the client lists.
func (r AuthorizationRequest) ProvenHost() string {
	if r.Client.Source == SourceMetadata {
		return redirectHost(r.Client.ID)
	}
	return redirectHost(r.RedirectURI)
}

// Untrusted is why a request cannot even go back to its client: the
// consent page shows it instead of redirecting.
type Untrusted string

const (
	// UntrustedClient: the client is unknown or its document unreadable.
	UntrustedClient Untrusted = "client"
	// UntrustedRedirect: the redirect URI is not one the client lists.
	UntrustedRedirect Untrusted = "redirect"
	// UntrustedClosed: the client gate refused the client.
	UntrustedClosed Untrusted = "closed"
)

// AuthorizeError is a refused authorization request. With Redirect set
// the browser goes there (the client's redirect URI with the error);
// otherwise the page shows Untrusted.
type AuthorizeError struct {
	Untrusted Untrusted
	Redirect  string
}

func (e *AuthorizeError) Error() string {
	if e.Redirect != "" {
		return "oauth2 server: authorization refused, sent back to the client"
	}
	return "oauth2 server: authorization refused: " + string(e.Untrusted)
}

// Authorize checks the query of an authorization request (RFC 6749
// section 4.1.1 with PKCE S256 and RFC 8707). Errors go back to the
// client only once its redirect URI is known to be its own (section
// 4.1.2.1); before that they are an [*AuthorizeError] without Redirect.
func (s *Server) Authorize(ctx context.Context, q url.Values) (AuthorizationRequest, error) {
	c, err := s.client(ctx, q.Get("client_id"))
	switch {
	case errors.Is(err, ErrNotFound):
		return AuthorizationRequest{}, &AuthorizeError{Untrusted: UntrustedClient}
	case errors.Is(err, ErrClosed):
		return AuthorizationRequest{}, &AuthorizeError{Untrusted: UntrustedClosed}
	case err != nil:
		return AuthorizationRequest{}, err
	}
	redirect, ok := MatchRedirect(c.RedirectURIs, q.Get("redirect_uri"))
	if !ok {
		return AuthorizationRequest{}, &AuthorizeError{Untrusted: UntrustedRedirect}
	}
	state := q.Get("state")
	back := func(code, description string) error {
		return &AuthorizeError{Redirect: s.respond(redirect, state, url.Values{"error": {code}, "error_description": {description}})}
	}
	switch {
	case q.Get("response_type") != "code":
		return AuthorizationRequest{}, back(CodeUnsupportedResponse, "response_type must be code")
	case q.Get("code_challenge_method") != challengeMethodS256 || !challengePattern.MatchString(q.Get("code_challenge")):
		return AuthorizationRequest{}, back(CodeInvalidRequest, "PKCE with code_challenge_method S256 is required")
	case !s.resource(q["resource"]):
		return AuthorizationRequest{}, back(CodeInvalidTarget, "the only resource is "+s.cfg.Resource)
	}
	scopes := slices.Compact(slices.Sorted(slices.Values(strings.Fields(q.Get("scope")))))
	if len(scopes) > maxScopes {
		return AuthorizationRequest{}, back(CodeInvalidScope, "too many scopes")
	}
	if scopes == nil {
		scopes = []string{}
	}
	return AuthorizationRequest{Client: c, RedirectURI: redirect, Scopes: scopes, State: state, CodeChallenge: q.Get("code_challenge")}, nil
}

// resource reports whether the resource parameters name this server's
// resource, or none.
func (s *Server) resource(asked []string) bool {
	for _, r := range asked {
		if strings.TrimSuffix(r, "/") != strings.TrimSuffix(s.cfg.Resource, "/") {
			return false
		}
	}
	return len(asked) <= 1
}

// Approve issues the code of an approved request for the application's
// grantID, and returns where the browser goes: the client's redirect URI
// with code, state and iss (RFC 9207). ref is kept with the code
// ([Code.Ref]).
func (s *Server) Approve(ctx context.Context, r AuthorizationRequest, grantID, ref string) (string, error) {
	code, to, err := s.NewCode(r, grantID, ref)
	if err != nil {
		return "", err
	}
	if err := s.store.SaveCode(ctx, code); err != nil {
		return "", err
	}
	return to, nil
}

// NewCode is Approve for an application that saves the code itself, in
// the transaction that creates the grant: the code to save
// ([Store.SaveCode]) and where the browser goes once it is saved.
func (s *Server) NewCode(r AuthorizationRequest, grantID, ref string) (Code, string, error) {
	if _, ok := MatchRedirect(r.Client.RedirectURIs, r.RedirectURI); !ok || grantID == "" {
		return Code{}, "", errors.New("oauth2 server: the request's redirect URI is not its client's, or no grant")
	}
	code, hash, err := NewToken(s.random, s.cfg.CodePrefix)
	if err != nil {
		return Code{}, "", err
	}
	now := s.now()
	c := Code{
		Hash: hash, GrantID: grantID, ClientID: r.Client.ID, RedirectURI: r.RedirectURI, CodeChallenge: r.CodeChallenge,
		Ref: ref, CreatedAt: now, ExpiresAt: now.Add(s.cfg.CodeLifetime),
	}
	return c, s.respond(r.RedirectURI, r.State, url.Values{"code": {code}}), nil
}

// Deny is where the browser goes when the person says no.
func (s *Server) Deny(r AuthorizationRequest) string {
	return s.respond(r.RedirectURI, r.State, url.Values{"error": {CodeAccessDenied}, "error_description": {"the person did not allow it"}})
}

// respond is the redirect URI with values, state and iss.
func (s *Server) respond(redirect, state string, values url.Values) string {
	u, err := url.Parse(redirect)
	if err != nil { // the redirect URI was parsed when the client listed it
		return redirect
	}
	q := u.Query()
	maps.Copy(q, values)
	if state != "" {
		q.Set("state", state)
	}
	q.Set("iss", s.cfg.Issuer)
	u.RawQuery = q.Encode()
	return u.String()
}

// CodeLifetime is how long a request may wait for its code to be used;
// the application keeps a pending consent no longer.
func (s *Server) CodeLifetime() time.Duration { return s.cfg.CodeLifetime }

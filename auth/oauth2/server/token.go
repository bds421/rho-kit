package server

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// TokenRequest is a request to the token endpoint, its client
// credentials already read from the header or the form.
type TokenRequest struct {
	GrantType, Code, RedirectURI, CodeVerifier, RefreshToken string
	ClientID, ClientSecret                                   string
	Resource                                                 []string
}

// Tokens is the token endpoint's answer (RFC 6749 section 5.1).
type Tokens struct {
	AccessToken  string   `json:"access_token"`
	TokenType    string   `json:"token_type"`
	ExpiresIn    int64    `json:"expires_in"`
	RefreshToken string   `json:"refresh_token"`
	Scopes       []string `json:"-"`
	Scope        string   `json:"scope,omitempty"`
	// AccessUntil is when the access token ends, kept in a sealed
	// successor so a retry answers the same expires_in.
	AccessUntil time.Time `json:"-"`
}

// Exchange answers the token endpoint: a code once, with its PKCE
// verifier, or a refresh token, which rotates. A protocol failure is an
// [*Error].
func (s *Server) Exchange(ctx context.Context, r TokenRequest) (Tokens, error) {
	if !s.resource(r.Resource) {
		return Tokens{}, protocolError(CodeInvalidTarget, "the only resource is "+s.cfg.Resource)
	}
	switch r.GrantType {
	case GrantCode:
		return s.exchangeCode(ctx, r)
	case GrantRefresh:
		return s.refresh(ctx, r)
	}
	return Tokens{}, protocolError(CodeUnsupportedGrantType, "grant_type: authorization_code or refresh_token")
}

func (s *Server) exchangeCode(ctx context.Context, r TokenRequest) (Tokens, error) {
	if r.Code == "" || r.CodeVerifier == "" {
		return Tokens{}, protocolError(CodeInvalidRequest, "code and code_verifier are required")
	}
	c, err := s.authenticate(ctx, r.ClientID, r.ClientSecret)
	if err != nil {
		return Tokens{}, err
	}
	gone := protocolError(CodeInvalidGrant, "the code is unknown, used or over")
	hash := Hash(r.Code)
	code, err := s.store.Code(ctx, hash)
	switch {
	case errors.Is(err, ErrNotFound):
		return Tokens{}, gone
	case err != nil:
		return Tokens{}, err
	// Another client's code says nothing about the code's own grant: it
	// is refused before the code is taken for a copy.
	case code.ClientID != c.ID:
		return Tokens{}, gone
	case !verifies(r.CodeVerifier, code.CodeChallenge):
		return Tokens{}, protocolError(CodeInvalidGrant, "code_verifier does not match the code challenge")
	case code.UsedAt != nil:
		return Tokens{}, s.reused(ctx, code.GrantID, c.ID, EndCodeReuse, gone)
	case expired(code.ExpiresAt, s.now()):
		return Tokens{}, gone
	case !sameRedirect(r.RedirectURI, code.RedirectURI, c.RedirectURIs):
		return Tokens{}, protocolError(CodeInvalidGrant, "redirect_uri does not match the authorization request")
	}
	g, err := s.live(ctx, code.GrantID, c.ID)
	if err != nil {
		return Tokens{}, err
	}
	out, access, f, err := s.first(g, c.ID)
	if err != nil {
		return Tokens{}, err
	}
	switch err := s.store.Redeem(ctx, hash, f.CreatedAt, access, f); {
	case errors.Is(err, ErrUsed): // redeemed at the same moment by another request
		return Tokens{}, s.reused(ctx, code.GrantID, c.ID, EndCodeReuse, gone)
	case errors.Is(err, ErrNotFound): // the grant ended meanwhile
		return Tokens{}, gone
	case err != nil:
		return Tokens{}, fmt.Errorf("oauth2 server: redeem: %w", err)
	}
	return out, nil
}

// first makes the first tokens of g and the refresh family they start.
func (s *Server) first(g Grant, clientID string) (Tokens, Token, Family, error) {
	family, err := newFamily(s.random)
	if err != nil {
		return Tokens{}, Token{}, Family{}, err
	}
	out, access, err := s.mint(g, clientID, family)
	if err != nil {
		return Tokens{}, Token{}, Family{}, err
	}
	return out, access, Family{
		Hash: Hash(family), GrantID: g.ID, ClientID: clientID, CreatedAt: access.CreatedAt, ExpiresAt: g.ExpiresAt,
		CurrentHash: Hash(out.RefreshToken),
	}, nil
}

// sameRedirect reports whether the token request's redirect_uri is the
// authorization request's: sent and equal, or left out where the client
// has only that one URI (a loopback URI's port differs each time, so it
// is always sent).
func sameRedirect(sent, code string, registered []string) bool {
	if sent != "" {
		return sent == code
	}
	return len(registered) == 1 && registered[0] == code
}

// reused ends a grant whose code or refresh token came back: only a copy
// is used twice.
func (s *Server) reused(ctx context.Context, grantID, clientID string, reason EndReason, answer error) error {
	s.onEvent(Event{Kind: string(reason), ClientID: clientID})
	if err := s.end(ctx, grantID, reason); err != nil {
		return err
	}
	return answer
}

func (s *Server) end(ctx context.Context, grantID string, reason EndReason) error {
	if err := s.grants.End(ctx, grantID, reason); err != nil {
		return fmt.Errorf("oauth2 server: end grant: %w", err)
	}
	return s.store.DeleteGrantTokens(ctx, grantID)
}

// live is the grant if it still holds for the client.
func (s *Server) live(ctx context.Context, grantID, clientID string) (Grant, error) {
	g, err := s.grants.Live(ctx, grantID, clientID, s.now())
	switch {
	// A grant without an end, or with one passed, has ended: every token
	// would be born expired.
	case errors.Is(err, ErrGrantEnded), errors.Is(err, ErrNotFound), err == nil && !g.ExpiresAt.After(s.now()):
		return Grant{}, protocolError(CodeInvalidGrant, "the grant has ended")
	case err != nil:
		return Grant{}, err
	}
	return g, nil
}

func (s *Server) refresh(ctx context.Context, r TokenRequest) (Tokens, error) {
	if r.RefreshToken == "" {
		return Tokens{}, protocolError(CodeInvalidRequest, "refresh_token is required")
	}
	c, err := s.authenticate(ctx, r.ClientID, r.ClientSecret)
	if err != nil {
		return Tokens{}, err
	}
	invalid := protocolError(CodeInvalidGrant, "the refresh token is unknown, used or over")
	// A token without a family is refused and ends nothing: only a token
	// of a known family says which grant a copy came from.
	family, ok := refreshFamily(s.cfg.RefreshPrefix, r.RefreshToken)
	if !ok {
		return Tokens{}, invalid
	}
	hash := Hash(family)
	f, err := s.store.Family(ctx, hash)
	switch {
	case errors.Is(err, ErrNotFound):
		return Tokens{}, invalid
	case err != nil:
		return Tokens{}, err
	// Another client's token says nothing about the grant, as with a code.
	case f.ClientID != c.ID || expired(f.ExpiresAt, s.now()):
		return Tokens{}, invalid
	case !equalHash(r.RefreshToken, f.CurrentHash):
		return s.again(ctx, f, r.RefreshToken, invalid)
	}
	return s.rotate(ctx, f, family, r.RefreshToken, invalid)
}

// rotate answers the current token of family f with the next one.
func (s *Server) rotate(ctx context.Context, f Family, family, refresh string, invalid error) (Tokens, error) {
	g, err := s.live(ctx, f.GrantID, f.ClientID)
	if err != nil {
		return Tokens{}, err
	}
	out, access, err := s.mint(g, f.ClientID, family)
	if err != nil {
		return Tokens{}, err
	}
	sealed, err := seal(s.random, refresh, out)
	if err != nil {
		return Tokens{}, err
	}
	switch err := s.store.RotateFamily(ctx, f.Hash, f.CurrentHash, s.now(), Hash(out.RefreshToken), sealed, access); {
	case errors.Is(err, ErrNotFound): // the grant ended meanwhile
		return Tokens{}, invalid
	case errors.Is(err, ErrUsed): // rotated at the same moment by another request
		f, err := s.store.Family(ctx, f.Hash)
		switch {
		case errors.Is(err, ErrNotFound):
			return Tokens{}, invalid
		case err != nil:
			return Tokens{}, err
		// The token was current when this request read the family: a
		// rotation it lost is no copy, even when the winner's client has
		// already rotated again.
		case !equalHash(refresh, f.PreviousHash):
			s.onEvent(Event{Kind: "refresh_race_lost", ClientID: f.ClientID})
			return Tokens{}, invalid
		}
		return s.again(ctx, f, refresh, invalid)
	case err != nil:
		return Tokens{}, fmt.Errorf("oauth2 server: rotate: %w", err)
	}
	return out, nil
}

// again answers a token of family f that is not its current one: the
// previous one within the grace gets the answer it got (a retry after a
// lost response); any other, at any age, is a copy and ends the grant.
func (s *Server) again(ctx context.Context, f Family, refresh string, invalid error) (Tokens, error) {
	if f.PreviousUsedAt != nil && s.now().Sub(*f.PreviousUsedAt) <= s.cfg.RefreshGrace && f.Successor != nil &&
		equalHash(refresh, f.PreviousHash) {
		if out, err := open(refresh, f.Successor); err == nil {
			if _, err := s.live(ctx, f.GrantID, f.ClientID); err != nil {
				return Tokens{}, err
			}
			s.onEvent(Event{Kind: "refresh_retry", ClientID: f.ClientID})
			out.ExpiresIn = max(0, int64(out.AccessUntil.Sub(s.now()).Seconds()))
			return out, nil
		}
	}
	return Tokens{}, s.reused(ctx, f.GrantID, f.ClientID, EndRefreshReuse, invalid)
}

// mint makes a new access token of g and the next refresh token of
// family.
func (s *Server) mint(g Grant, clientID, family string) (Tokens, Token, error) {
	access, accessHash, err := NewToken(s.random, s.cfg.AccessPrefix)
	if err != nil {
		return Tokens{}, Token{}, err
	}
	refresh, err := newRefresh(s.random, s.cfg.RefreshPrefix, family)
	if err != nil {
		return Tokens{}, Token{}, err
	}
	now := s.now()
	until := now.Add(s.cfg.AccessTokenLifetime)
	if g.ExpiresAt.Before(until) {
		until = g.ExpiresAt
	}
	out := Tokens{
		AccessToken: access, TokenType: "Bearer", ExpiresIn: int64(until.Sub(now).Seconds()), RefreshToken: refresh,
		Scopes: g.Scopes, Scope: joinScopes(g.Scopes), AccessUntil: until,
	}
	return out, Token{Hash: accessHash, GrantID: g.ID, ClientID: clientID, CreatedAt: now, ExpiresAt: until}, nil
}

func joinScopes(scopes []string) string { return strings.Join(scopes, " ") }

// sealed is what a successor holds.
type sealed struct {
	Access      string    `json:"a"`
	Refresh     string    `json:"r"`
	Scopes      []string  `json:"s"`
	AccessUntil time.Time `json:"u"`
}

const successorInfo = "rho-kit oauth2 server refresh successor"

// successorKey derives the key that seals a refresh token's successor
// from the refresh token itself: whoever holds the store but not the
// token cannot read the successor.
func successorKey(refresh string) ([]byte, error) {
	return hkdf.Key(sha256.New, []byte(refresh), nil, successorInfo, 32)
}

func seal(random io.Reader, refresh string, t Tokens) ([]byte, error) {
	key, err := successorKey(refresh)
	if err != nil {
		return nil, err
	}
	aead, err := gcm(key)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(sealed{Access: t.AccessToken, Refresh: t.RefreshToken, Scopes: t.Scopes, AccessUntil: t.AccessUntil})
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(random, nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, plain, nil), nil
}

func open(refresh string, box []byte) (Tokens, error) {
	key, err := successorKey(refresh)
	if err != nil {
		return Tokens{}, err
	}
	aead, err := gcm(key)
	if err != nil {
		return Tokens{}, err
	}
	if len(box) < aead.NonceSize() {
		return Tokens{}, errors.New("successor too short")
	}
	plain, err := aead.Open(nil, box[:aead.NonceSize()], box[aead.NonceSize():], nil)
	if err != nil {
		return Tokens{}, err
	}
	var v sealed
	if err := json.Unmarshal(plain, &v); err != nil {
		return Tokens{}, err
	}
	return Tokens{
		AccessToken: v.Access, TokenType: "Bearer", RefreshToken: v.Refresh, Scopes: v.Scopes, Scope: joinScopes(v.Scopes),
		AccessUntil: v.AccessUntil,
	}, nil
}

func gcm(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Revoke ends the grant of a token at its client's request (RFC 7009):
// an access token, or a refresh token of any age of the grant's family.
// A token that is unknown or another client's is left alone without an
// error, as the RFC asks.
func (s *Server) Revoke(ctx context.Context, token, clientID, secret string) error {
	c, err := s.authenticate(ctx, clientID, secret)
	if err != nil {
		return err
	}
	var grantID, owner string
	if family, ok := refreshFamily(s.cfg.RefreshPrefix, token); ok {
		f, err := s.store.Family(ctx, Hash(family))
		switch {
		case errors.Is(err, ErrNotFound):
			return nil
		case err != nil:
			return err
		}
		grantID, owner = f.GrantID, f.ClientID
	} else {
		t, err := s.store.Token(ctx, Hash(token))
		switch {
		case errors.Is(err, ErrNotFound):
			return nil
		case err != nil:
			return err
		}
		grantID, owner = t.GrantID, t.ClientID
	}
	if owner != c.ID {
		return nil
	}
	return s.end(ctx, grantID, EndClient)
}

// AccessToken is the grant an access token stands for, if the token is
// live; the application then checks the grant itself (revoked, expired)
// and its scopes. [ErrNotFound] for an unknown or expired token, and for
// one that is no access token: a refresh token by its prefix or form, or a
// stored token that lives longer than [Config.AccessTokenLifetime] and a
// minute (a refresh token of v2.95.0 a store still holds lives as long
// as its grant). Lowering the lifetime therefore refuses access tokens issued
// before at once; their clients refresh.
func (s *Server) AccessToken(ctx context.Context, token string) (Token, error) {
	if _, ok := refreshFamily(s.cfg.RefreshPrefix, token); ok || s.refreshPrefixed(token) {
		return Token{}, ErrNotFound
	}
	t, err := s.store.Token(ctx, Hash(token))
	if err != nil {
		return Token{}, err
	}
	if expired(t.ExpiresAt, s.now()) || t.ExpiresAt.Sub(t.CreatedAt) > s.cfg.AccessTokenLifetime+lifetimeSlack {
		return Token{}, ErrNotFound
	}
	return t, nil
}

// lifetimeSlack lets a store round or stamp CreatedAt and ExpiresAt apart
// a little; a v2.95.0 refresh token lives as long as its grant, days.
const lifetimeSlack = time.Minute

// refreshPrefixed reports whether token carries the refresh prefix and
// not the access prefix, where the two differ.
func (s *Server) refreshPrefixed(token string) bool {
	r, a := s.cfg.RefreshPrefix, s.cfg.AccessPrefix
	return r != a && r != "" && strings.HasPrefix(token, r) && (a == "" || !strings.HasPrefix(token, a))
}

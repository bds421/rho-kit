package oauth2

import (
	"context"
	"errors"

	xoauth2 "golang.org/x/oauth2"

	"github.com/bds421/rho-kit/core/v2/redact"
)

var (
	// ErrGrantRefused is returned by [Connector.Fresh] when the token
	// endpoint refused the refresh token (a 4xx answer such as
	// invalid_grant, other than 408 and 429): the person must sign in again.
	ErrGrantRefused = errors.New("oauth2: the authorization server refused the refresh token")
	// ErrTokenRefresh is returned by [Connector.Fresh] when the refresh did
	// not complete (transport failure, 408, 429, 5xx, an answer without a
	// bearer token): it may be tried again.
	ErrTokenRefresh = errors.New("oauth2: token refresh failed")
)

// TokenStore is the caller's storage of one grant's tokens, for
// [Connector.Fresh]. Implementations seal the tokens at rest (crypto/envelope).
type TokenStore interface {
	// Token reads the stored token, without the lock.
	Token(ctx context.Context) (*xoauth2.Token, error)
	// UpdateToken holds the grant's lock, shared by every process that
	// refreshes it (a row lock, an advisory lock, data/lock), calls update
	// with the token as stored under the lock, stores the token update
	// returns unless it is nil, and returns the token stored afterwards.
	// An error of update is returned as it is and stores nothing.
	UpdateToken(ctx context.Context, update func(stored *xoauth2.Token) (*xoauth2.Token, error)) (*xoauth2.Token, error)
}

// RenewalDue is optionally implemented by a [TokenStore] whose grant must be
// renewed although its access token is still valid, for example because the
// provider lets a refresh token lapse after weeks unused. [Connector.Fresh]
// then also refreshes a token RenewalDue reports.
type RenewalDue interface {
	RenewalDue(stored *xoauth2.Token) bool
}

// Stale reports whether tok can and should be refreshed: it has a refresh
// token and an expiry within the refresh-ahead window
// ([WithConnectorRefreshAhead]).
func (c *Connector) Stale(tok *xoauth2.Token) bool {
	return tok != nil && tok.RefreshToken != "" && !tok.Expiry.IsZero() &&
		!c.now().Add(c.refreshAhead).Before(tok.Expiry)
}

// Fresh returns current, or, when it is stale (or its store reports
// [RenewalDue]), refreshed tokens. The refresh runs under the store's lock
// and only while the token stored under it is still stale, so of two
// processes at once one refreshes and the other uses its tokens: a rotating
// refresh token is never redeemed twice, which a server that detects reuse
// answers by revoking the grant. An answer without a refresh token keeps
// the old one. When the refresh fails but another process stored other
// tokens meanwhile, those are returned. Errors are [ErrGrantRefused],
// [ErrTokenRefresh] or the store's.
func (c *Connector) Fresh(ctx context.Context, p Provider, current *xoauth2.Token, store TokenStore) (*xoauth2.Token, error) {
	if !c.due(current, store) {
		return current, nil
	}
	tok, err := store.UpdateToken(ctx, func(stored *xoauth2.Token) (*xoauth2.Token, error) {
		if !c.due(stored, store) {
			return nil, nil
		}
		return c.refresh(ctx, p, stored.RefreshToken)
	})
	if err == nil {
		return tok, nil
	}
	if since, readErr := store.Token(ctx); readErr == nil && since != nil && since.AccessToken != current.AccessToken {
		return since, nil
	}
	return nil, err
}

func (c *Connector) due(tok *xoauth2.Token, store TokenStore) bool {
	if c.Stale(tok) {
		return true
	}
	r, ok := store.(RenewalDue)
	return ok && tok != nil && tok.RefreshToken != "" && r.RenewalDue(tok)
}

// refresh redeems the refresh token at p's token endpoint. x/oauth2's
// refresh sends no extra parameters, so with a resource indicator it is the
// Exchange request with the refresh grant; its empty code parameter counts
// as omitted (RFC 6749 section 3.2).
func (c *Connector) refresh(ctx context.Context, p Provider, refreshToken string) (*xoauth2.Token, error) {
	cfg := p.config()
	ctx = context.WithValue(ctx, xoauth2.HTTPClient, c.httpClient)
	var (
		tok *xoauth2.Token
		err error
	)
	if p.Resource == "" {
		tok, err = cfg.TokenSource(ctx, &xoauth2.Token{RefreshToken: refreshToken}).Token()
	} else {
		cfg.RedirectURL = ""
		tok, err = cfg.Exchange(ctx, "", append(p.resource(),
			xoauth2.SetAuthURLParam("grant_type", "refresh_token"),
			xoauth2.SetAuthURLParam("refresh_token", refreshToken))...)
	}
	switch {
	case refreshRejected(err):
		return nil, ErrGrantRefused
	case err != nil:
		return nil, errors.Join(ErrTokenRefresh, redact.WrapError("oauth2: token endpoint", err))
	case !bearer(tok):
		return nil, ErrTokenRefresh
	}
	if tok.RefreshToken == "" {
		tok.RefreshToken = refreshToken
	}
	return tok, nil
}

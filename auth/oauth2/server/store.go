package server

import (
	"context"
	"strings"
	"time"
)

// ClientSource is how a client became known.
type ClientSource string

const (
	// SourceRegistered: registered in advance by the application's admin.
	SourceRegistered ClientSource = "registered"
	// SourceMetadata: read from its Client ID Metadata Document.
	SourceMetadata ClientSource = "metadata"
	// SourceDynamic: Dynamic Client Registration (RFC 7591), by anyone.
	SourceDynamic ClientSource = "dynamic"
)

// Client is a client the server knows.
type Client struct {
	ID           string
	Name         string
	RedirectURIs []string
	Source       ClientSource
	// SecretHash is set for a confidential client ([Hash] of its secret).
	SecretHash []byte
	CreatedAt  time.Time
	// FetchedAt is when a metadata client's document was read.
	FetchedAt time.Time
}

// ProvenHost is where the client is proven to live, for a listing: the
// host of a metadata document's URL, else the host (or private-use
// scheme) of its first redirect URI. A consent page shows
// [AuthorizationRequest.ProvenHost], the host the code goes to.
func (c Client) ProvenHost() string {
	if c.Source == SourceMetadata {
		return redirectHost(c.ID)
	}
	if len(c.RedirectURIs) == 0 {
		return ""
	}
	return redirectHost(c.RedirectURIs[0])
}

// Confirmed reports whether the server can tell which app this is: a
// client registered in advance, or a metadata client whose redirect URIs
// are all https on its document's host or a subdomain of it. Anyone can
// register dynamically, any program on a device can claim a loopback port
// or a private-use scheme, and a document naming another host vouches
// for a host the consent page does not show.
func (c Client) Confirmed() bool {
	switch c.Source {
	case SourceRegistered:
		return true
	case SourceMetadata:
		home := redirectHost(c.ID)
		for _, r := range c.RedirectURIs {
			host := redirectHost(r)
			if ClassifyRedirect(r) != RedirectHTTPS || (host != home && !strings.HasSuffix(host, "."+home)) {
				return false
			}
		}
		return len(c.RedirectURIs) > 0
	}
	return false
}

// Code is an authorization code as stored.
type Code struct {
	Hash          []byte
	GrantID       string
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	// Ref is the application's own reference (its consent request), kept
	// as given.
	Ref       string
	CreatedAt time.Time
	ExpiresAt time.Time
	UsedAt    *time.Time
}

// Token is an access token as stored. Refresh tokens live in their
// grant's [Family]. A store keeps CreatedAt and ExpiresAt as given (a
// minute of rounding apart is tolerated): a token that lives longer than
// the access-token lifetime is no access token.
type Token struct {
	Hash      []byte
	GrantID   string
	ClientID  string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// Family is the refresh state of one grant, one record for the grant's
// whole life however often it refreshes. A refresh token reads
// <prefix><family>.<secret>: the family is a random 128-bit value made
// with the grant's first tokens, the secret is new on every rotation. A
// token of a known family whose secret is neither the current one nor the
// previous one within the retry grace is a copy, at any age, and ends
// the grant; an unknown family ends nothing, so knowing a grant's or a
// client's id ends no one's grant. No part of a refresh token may be
// logged: the family is its first 22 characters after the prefix.
type Family struct {
	// Hash is the [Hash] of the family part; the family itself is only
	// in the tokens.
	Hash      []byte
	GrantID   string
	ClientID  string
	CreatedAt time.Time
	// ExpiresAt is the grant's end; refreshing never moves it.
	ExpiresAt time.Time
	// CurrentHash is the [Hash] of the refresh token that rotates next.
	CurrentHash []byte
	// PreviousHash, PreviousUsedAt and Successor are the token rotated
	// last, when, and its answer sealed with a key only that token gives,
	// so a retry within the grace gets it again and the store alone cannot
	// read it. [Store.ClearPrevious] removes them after the grace.
	PreviousHash   []byte
	PreviousUsedAt *time.Time
	Successor      []byte
}

// Store keeps the protocol's state. Implementations make each method
// atomic; the application's database implements it beside its grants,
// [NewMemoryStore] in memory. SaveClient never turns a client registered
// in advance into another kind: the server saves only metadata and
// dynamic clients.
type Store interface {
	// Client is the client of id; [ErrNotFound] if unknown.
	Client(ctx context.Context, id string) (Client, error)
	// SaveClient inserts or replaces a metadata or dynamic client.
	SaveClient(ctx context.Context, c Client) error

	SaveCode(ctx context.Context, c Code) error
	// Code is the code of hash, used or not; [ErrNotFound] if unknown.
	Code(ctx context.Context, hash []byte) (Code, error)
	// Redeem marks the code of hash used at at and stores access and the
	// grant's new refresh family, in one step: a compare-and-set on the
	// code being unused ([ErrUsed] when it was), so a failure leaves the
	// code unused and its client may retry. [ErrNotFound] when the code is
	// gone (its grant ended).
	Redeem(ctx context.Context, hash []byte, at time.Time, access Token, family Family) error

	// Token is the access token of hash; [ErrNotFound] if unknown. It
	// returns access tokens only: a store that still holds refresh tokens
	// of v2.95.0 filters or deletes them.
	Token(ctx context.Context, hash []byte) (Token, error)

	// Family is the refresh family of hash; [ErrNotFound] if unknown.
	Family(ctx context.Context, hash []byte) (Family, error)
	// RotateFamily moves the family of hash on and stores access, in one
	// step: a compare-and-set on its CurrentHash being current ([ErrUsed]
	// when another rotation moved it), after which PreviousHash is
	// current, PreviousUsedAt at, Successor successor and CurrentHash next.
	// [ErrNotFound] when the family is gone (its grant ended).
	RotateFamily(ctx context.Context, hash, current []byte, at time.Time, next, successor []byte, access Token) error
	// ClearPrevious removes PreviousHash, PreviousUsedAt and Successor of
	// every family rotated before before: past the grace a previous token
	// is a copy like any other, and the sealed answer is not kept longer
	// than it is needed.
	ClearPrevious(ctx context.Context, before time.Time) error

	// DeleteGrantTokens deletes every access token, code and refresh
	// family of a grant: once the grant ended there is nothing left to
	// detect.
	DeleteGrantTokens(ctx context.Context, grantID string) error
	// DeleteExpired deletes the codes, access tokens and families over at
	// now. A family stays until its grant's end, so a copy of any of its
	// tokens is seen.
	DeleteExpired(ctx context.Context, now time.Time) error
	// DeleteUnclaimedClients deletes the dynamically registered clients
	// created before before that no grant names, and says how many.
	DeleteUnclaimedClients(ctx context.Context, before time.Time) (int, error)
}

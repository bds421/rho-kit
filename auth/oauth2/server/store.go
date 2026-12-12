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

// Token is an access or refresh token as stored.
type Token struct {
	Hash      []byte
	GrantID   string
	ClientID  string
	Refresh   bool
	CreatedAt time.Time
	ExpiresAt time.Time
	// UsedAt and Successor are set when a refresh token is rotated:
	// Successor is the answer sealed with a key only the refresh token
	// gives, so a retry within the grace gets it again and the store
	// alone cannot read it.
	UsedAt    *time.Time
	Successor []byte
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
	// Redeem marks the code of hash used at at and stores access and
	// refresh, in one step: a compare-and-set on the code being unused
	// ([ErrUsed] when it was), so a failure leaves the code unused and its
	// client may retry. [ErrNotFound] when the code is gone (its grant
	// ended).
	Redeem(ctx context.Context, hash []byte, at time.Time, access, refresh Token) error

	// Token is the token of hash; [ErrNotFound] if unknown.
	Token(ctx context.Context, hash []byte) (Token, error)
	// Rotate marks the refresh token of hash used at at with successor and
	// stores access and refresh, in one step: a compare-and-set on UsedAt
	// being unset ([ErrUsed] when it was set). [ErrNotFound] when the token
	// is gone (its grant ended).
	Rotate(ctx context.Context, hash []byte, at time.Time, successor []byte, access, refresh Token) error
	// DeleteGrantTokens deletes every token and code of a grant, used ones
	// included: once the grant ended there is nothing left to detect.
	DeleteGrantTokens(ctx context.Context, grantID string) error
	// DeleteExpired deletes the codes and tokens over at now. A used
	// refresh token stays until then, so its reuse is seen.
	DeleteExpired(ctx context.Context, now time.Time) error
	// DeleteUnclaimedClients deletes the dynamically registered clients
	// created before before that no grant names, and says how many.
	DeleteUnclaimedClients(ctx context.Context, before time.Time) (int, error)
}

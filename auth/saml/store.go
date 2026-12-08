package saml

import (
	"context"
	"errors"
	"time"
)

// Request is one sign-in in flight, stored under its RelayState until the
// identity provider answers.
type Request struct {
	// ID is the AuthnRequest's ID; the answer must name it in InResponseTo.
	ID string `json:"id"`
	// Key names the configuration the sign-in started with.
	Key string `json:"key"`
	// IdPEntityID is the identity provider the request went to; an answer
	// resolved to another one is refused.
	IdPEntityID string `json:"idp"`
	// Data is the caller's own value, returned by [Flow.Finish].
	Data string `json:"data,omitempty"`
	// RedirectTo is where the caller sends the browser afterwards.
	RedirectTo string `json:"redirectTo,omitempty"`
	// Binding is the hash of the browser binding cookie's value.
	Binding   string    `json:"binding"`
	CreatedAt time.Time `json:"createdAt"`
	// ForceAuthn asked the identity provider to authenticate again.
	ForceAuthn bool `json:"forceAuthn,omitempty"`
}

// RequestStore keeps the requests in flight. Implementations MUST be safe
// for concurrent use and, across the processes that share them, Take MUST
// return a request at most once; Get reads it without taking it, so an
// answer from the wrong browser leaves the sign-in intact (the cache package takes it with GETDEL on Redis).
type RequestStore interface {
	Put(ctx context.Context, relayState string, r Request, ttl time.Duration) error
	// Get returns the request, or ErrRequestNotFound.
	Get(ctx context.Context, relayState string) (Request, error)
	// Take returns and removes the request, or ErrRequestNotFound.
	Take(ctx context.Context, relayState string) (Request, error)
}

// ReplayCache records the IDs of assertions used, for as long as they are
// valid. Its method set is auth/oauth2's ReplayCache, so one store serves
// both. Remember reports whether key was not recorded before.
type ReplayCache interface {
	Remember(ctx context.Context, key string, ttl time.Duration) (first bool, err error)
	Forget(ctx context.Context, key string) error
}

// ErrRequestNotFound is returned by RequestStore.Take for a RelayState that
// names no request in flight: unknown, expired or used.
var ErrRequestNotFound = errors.New("saml: request not found")

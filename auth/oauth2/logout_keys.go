package oauth2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// maxJWKSBytes bounds a provider's key set (JWKS) response.
const maxJWKSBytes = 1 << 20

// logoutKeySet is the key set (JWKS) of an issuer's logout tokens. A token
// whose signature does not verify against the cached keys fetches them
// again, at most once per interval; a token refused because the last fetch
// was too recent is busy, not invalid.
//
// It replaces go-oidc's remote key set, which decides by itself when a call
// joins a fetch: a call may get the keys of a fetch that started before it
// (it signals the waiters before it lets the next fetch start), so a token
// signed with a key the provider rotated in meanwhile was refused as
// invalid instead of busy. Here a call trusts only keys fetched after it
// read the cache.
type logoutKeySet struct {
	jwksURL string
	client  *http.Client
	every   time.Duration
	now     func() time.Time
	// fetching is held for a fetch and the decision to make one, so a call
	// sees every fetch that started before it decides.
	fetching chan struct{}

	mu      sync.Mutex
	keys    []jose.JSONWebKey
	fetches int       // fetches started
	last    time.Time // when the last fetch started
}

func newLogoutKeySet(jwksURL string, client *http.Client, every time.Duration, now func() time.Time) *logoutKeySet {
	return &logoutKeySet{jwksURL: jwksURL, client: client, every: every, now: now, fetching: make(chan struct{}, 1)}
}

// logoutCall carries a VerifyLogoutToken call's refusal out of the key set:
// go-oidc does not wrap the key set's error.
type logoutCall struct{ busy *LogoutKeysBusyError }

type logoutCallKey struct{}

// VerifySignature implements oidc.KeySet.
func (s *logoutKeySet) VerifySignature(ctx context.Context, raw string) ([]byte, error) {
	jws, err := jose.ParseSignedCompact(raw, joseAlgs)
	if err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	s.mu.Lock()
	keys, seen := s.keys, s.fetches
	s.mu.Unlock()
	if payload, ok := verifyWith(jws, keys); ok {
		return payload, nil
	}
	select {
	case s.fetching <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.fetching }()
	s.mu.Lock()
	fresh := s.fetches > seen // fetched after this call read the cache
	keys, wait := s.keys, s.every-s.now().Sub(s.last)
	s.mu.Unlock()
	if !fresh {
		if seen > 0 && wait > 0 {
			busy := &LogoutKeysBusyError{RetryAfter: wait}
			if call, ok := ctx.Value(logoutCallKey{}).(*logoutCall); ok {
				call.busy = busy
			}
			return nil, busy
		}
		if keys, err = s.fetch(ctx); err != nil {
			return nil, err
		}
	}
	if payload, ok := verifyWith(jws, keys); ok {
		return payload, nil
	}
	return nil, errors.New("no key of the provider verifies the signature")
}

// fetch fetches the keys and caches them; the caller holds fetching.
func (s *logoutKeySet) fetch(ctx context.Context) ([]jose.JSONWebKey, error) {
	s.mu.Lock()
	s.fetches++
	s.last = s.now()
	s.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.jwksURL, nil)
	if err != nil {
		return nil, fmt.Errorf("key set request: %w", err)
	}
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch the key set: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch the key set: status %d", resp.StatusCode)
	}
	var set jose.JSONWebKeySet
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJWKSBytes)).Decode(&set); err != nil {
		return nil, fmt.Errorf("decode the key set: %w", err)
	}
	s.mu.Lock()
	s.keys = set.Keys
	s.mu.Unlock()
	return set.Keys, nil
}

// verifyWith verifies jws with the key its kid names, or with any key when
// it names none.
func verifyWith(jws *jose.JSONWebSignature, keys []jose.JSONWebKey) ([]byte, bool) {
	kid := jws.Signatures[0].Header.KeyID
	for _, key := range keys {
		if kid != "" && key.KeyID != kid {
			continue
		}
		if payload, err := jws.Verify(&key); err == nil {
			return payload, true
		}
	}
	return nil, false
}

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

	"github.com/bds421/rho-kit/core/v2/redact"
)

// maxJWKSBytes bounds a provider's key set (JWKS) response.
const maxJWKSBytes = 1 << 20

// minLogoutRetryAfter is the shortest RetryAfter of a busy answer, so a
// provider never retries at once.
const minLogoutRetryAfter = time.Second

// logoutKeySet is the key set (JWKS) of an issuer's logout tokens. A token
// whose signature verifies against none of the cached keys fetches them
// again, at most once per interval.
//
// The busy rule: a call answers invalid only when its signature fails
// against keys of a fetch that started after the call read the cache and
// succeeded. When it cannot get such keys (a fetch too soon after the last
// one, a failed fetch, its context ended while it waited) it is busy, with
// RetryAfter until the next fetch is allowed (at least a second): the
// token may be signed with a key the provider rotated in after the cached
// keys were fetched. Keys a fetch of another call brought are tried first.
//
// go-oidc's remote key set is not used: a call there may share a fetch
// that started before it, or one that already ended (it signals the
// waiters before it lets the next fetch start), and took those keys as
// fresh.
type logoutKeySet struct {
	jwksURL string
	client  *http.Client
	every   time.Duration
	now     func() time.Time
	// fetching is held for the decision to fetch and the fetch, so a call
	// sees every fetch that ended before it decides.
	fetching chan struct{}

	mu       sync.Mutex
	keys     []jose.JSONWebKey
	attempts int       // fetches started
	good     int       // the number of the last fetch that succeeded
	failed   error     // why the last fetch failed, nil after a success
	last     time.Time // when the last fetch started
}

func newLogoutKeySet(jwksURL string, client *http.Client, every time.Duration, now func() time.Time) *logoutKeySet {
	return &logoutKeySet{jwksURL: jwksURL, client: client, every: every, now: now, fetching: make(chan struct{}, 1)}
}

// logoutCall carries a VerifyLogoutToken call's busy answer out of the key
// set: go-oidc does not wrap the key set's error.
type logoutCall struct{ busy *LogoutKeysBusyError }

type logoutCallKey struct{}

// VerifySignature implements oidc.KeySet.
func (s *logoutKeySet) VerifySignature(ctx context.Context, raw string) ([]byte, error) {
	jws, err := jose.ParseSignedCompact(raw, joseAlgs)
	if err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	s.mu.Lock()
	keys, seen := s.keys, s.attempts
	s.mu.Unlock()
	if payload, ok := verifyWith(jws, keys); ok {
		return payload, nil
	}
	select {
	case s.fetching <- struct{}{}:
	case <-ctx.Done():
		return nil, s.busy(ctx, redact.WrapSafe("wait for the key fetch of another call", ctx.Err()))
	}
	defer func() { <-s.fetching }()
	s.mu.Lock()
	keys, fresh, attempted := s.keys, s.good > seen, s.attempts > 0
	s.mu.Unlock()
	// The keys a fetch of another call brought meanwhile.
	if payload, ok := verifyWith(jws, keys); ok {
		return payload, nil
	}
	if !fresh {
		if attempted && s.wait() > 0 {
			return nil, s.busy(ctx, s.lastErr())
		}
		if keys, err = s.fetch(ctx); err != nil {
			return nil, s.busy(ctx, err)
		}
		if payload, ok := verifyWith(jws, keys); ok {
			return payload, nil
		}
	}
	return nil, errors.New("no key of the provider verifies the signature")
}

// wait is how long until the next fetch is allowed.
func (s *logoutKeySet) wait() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.every - s.now().Sub(s.last)
}

// lastErr is why the last fetch failed, or nil.
func (s *logoutKeySet) lastErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

// busy is the busy answer of the call of ctx, recorded for VerifyLogoutToken,
// with why the keys could not be fetched (nil after a fetch that succeeded
// moments ago).
func (s *logoutKeySet) busy(ctx context.Context, cause error) *LogoutKeysBusyError {
	busy := &LogoutKeysBusyError{RetryAfter: max(s.wait(), minLogoutRetryAfter), cause: cause}
	if call, ok := ctx.Value(logoutCallKey{}).(*logoutCall); ok {
		call.busy = busy
	}
	return busy
}

// fetch fetches the keys and caches them; the caller holds fetching. A
// failed fetch counts against the interval, keeps the cached keys and is
// remembered as the cause of busy answers until the next fetch. Its error
// carries safe messages (constant text, the status code), so an operator
// can tell a broken key set URL from a key rotation.
func (s *logoutKeySet) fetch(ctx context.Context) ([]jose.JSONWebKey, error) {
	s.mu.Lock()
	s.attempts++
	n := s.attempts
	s.last = s.now()
	s.mu.Unlock()
	keys, err := s.get(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.failed = err
		return nil, err
	}
	s.keys, s.good, s.failed = keys, n, nil
	return keys, nil
}

// get fetches and decodes the key set.
func (s *logoutKeySet) get(ctx context.Context) ([]jose.JSONWebKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.jwksURL, nil)
	if err != nil {
		return nil, redact.WrapSafe("key set request", err)
	}
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, redact.WrapSafe("fetch the key set", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, redact.Safef("fetch the key set: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBytes+1))
	if err != nil {
		return nil, redact.WrapSafe("read the key set", err)
	}
	if len(body) > maxJWKSBytes {
		return nil, redact.Safe("the key set is larger than 1 MiB")
	}
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, redact.WrapSafe("decode the key set", err)
	}
	return set.Keys, nil
}

// verifyWith verifies jws with the signing keys its kid names, or with any
// signing key when it names none.
func verifyWith(jws *jose.JSONWebSignature, keys []jose.JSONWebKey) ([]byte, bool) {
	kid := jws.Signatures[0].Header.KeyID
	for _, key := range keys {
		if key.Use == "enc" || (kid != "" && key.KeyID != kid) {
			continue
		}
		if payload, err := jws.Verify(&key); err == nil {
			return payload, true
		}
	}
	return nil, false
}

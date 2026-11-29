// Package cache keeps auth/saml's requests in flight and used assertion
// IDs in a data/cache backend, so a sign-in started on one replica
// finishes on another and an assertion is used once across all of them.
// With data/cache/rediscache the requests are taken with GETDEL and the
// assertion IDs recorded with SET NX; the in-memory cache does the same
// under a key lock for a single process.
//
// A stored request holds no secret: the request's ID, the caller's key
// and data and a hash of the browser binding.
package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bds421/rho-kit/auth/saml/v2"
	sharedcache "github.com/bds421/rho-kit/data/v2/cache"
)

// Backend is what the store needs of a cache: a write, a read-once take,
// a set-if-absent and a delete. data/cache/rediscache.Cache and
// data/cache.MemoryCache provide it.
type Backend interface {
	sharedcache.Cache
	sharedcache.Taker
	SetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error)
}

// maxRequestBytes bounds a stored request.
const maxRequestBytes = 16 << 10

// Store is a saml.RequestStore and saml.ReplayCache on a Backend.
type Store struct {
	backend Backend
	prefix  string
}

var (
	_ saml.RequestStore = (*Store)(nil)
	_ saml.ReplayCache  = (*Store)(nil)
)

// New returns a Store on backend under keys beginning with prefix
// (for example "saml:"). A nil backend or an empty prefix panics.
func New(backend Backend, prefix string) *Store {
	if backend == nil || prefix == "" {
		panic("saml/cache: New needs a backend and a prefix")
	}
	return &Store{backend: backend, prefix: prefix}
}

// Put implements saml.RequestStore.
func (s *Store) Put(ctx context.Context, relayState string, r saml.Request, ttl time.Duration) error {
	if ttl <= 0 {
		return errors.New("saml/cache: TTL must be positive")
	}
	b, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("saml/cache: encode request: %w", err)
	}
	if len(b) > maxRequestBytes {
		return errors.New("saml/cache: request exceeds maximum size")
	}
	if err := s.backend.Set(ctx, s.prefix+"request:"+relayState, b, ttl); err != nil {
		return fmt.Errorf("saml/cache: store request: %w", err)
	}
	// The in-memory cache buffers writes; Sync makes the request readable
	// before the browser is sent away.
	if syncer, ok := s.backend.(interface{ Sync() }); ok {
		syncer.Sync()
	}
	return nil
}

// Take implements saml.RequestStore: a request is taken once across all
// replicas sharing the backend.
func (s *Store) Take(ctx context.Context, relayState string) (saml.Request, error) {
	if sharedcache.ValidateKey(s.prefix+"request:"+relayState) != nil {
		return saml.Request{}, saml.ErrRequestNotFound
	}
	b, err := s.backend.Take(ctx, s.prefix+"request:"+relayState)
	return decode(b, err)
}

func decode(b []byte, err error) (saml.Request, error) {
	if errors.Is(err, sharedcache.ErrCacheMiss) {
		return saml.Request{}, saml.ErrRequestNotFound
	}
	if err != nil {
		return saml.Request{}, fmt.Errorf("saml/cache: read request: %w", err)
	}
	if len(b) > maxRequestBytes {
		return saml.Request{}, errors.New("saml/cache: stored request exceeds maximum size")
	}
	var r saml.Request
	if err := json.Unmarshal(b, &r); err != nil {
		return saml.Request{}, errors.New("saml/cache: stored request is invalid")
	}
	return r, nil
}

// Get implements saml.RequestStore.
func (s *Store) Get(ctx context.Context, relayState string) (saml.Request, error) {
	key := s.prefix + "request:" + relayState
	if sharedcache.ValidateKey(key) != nil {
		return saml.Request{}, saml.ErrRequestNotFound
	}
	b, err := s.backend.Get(ctx, key)
	return decode(b, err)
}

// Remember implements saml.ReplayCache with the backend's SetNX.
func (s *Store) Remember(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, errors.New("saml/cache: TTL must be positive")
	}
	first, err := s.backend.SetNX(ctx, s.prefix+"replay:"+key, []byte("1"), ttl)
	if err != nil {
		return false, fmt.Errorf("saml/cache: record replay key: %w", err)
	}
	return first, nil
}

// Forget implements saml.ReplayCache.
func (s *Store) Forget(ctx context.Context, key string) error {
	if err := s.backend.Delete(ctx, s.prefix+"replay:"+key); err != nil {
		return fmt.Errorf("saml/cache: forget replay key: %w", err)
	}
	return nil
}

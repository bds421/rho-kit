package server

import (
	"context"
	"slices"
	"sync"
	"time"
)

// MemoryStore is a [Store] in memory, for tests and single-process tools.
type MemoryStore struct {
	mu      sync.Mutex
	clients map[string]Client
	codes   map[string]Code
	tokens  map[string]Token
}

// NewMemoryStore is an empty store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{clients: map[string]Client{}, codes: map[string]Code{}, tokens: map[string]Token{}}
}

var _ Store = (*MemoryStore)(nil)

func (m *MemoryStore) Client(_ context.Context, id string) (Client, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.clients[id]
	if !ok {
		return Client{}, ErrNotFound
	}
	c.RedirectURIs = slices.Clone(c.RedirectURIs)
	return c, nil
}

func (m *MemoryStore) SaveClient(_ context.Context, c Client) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c.RedirectURIs = slices.Clone(c.RedirectURIs)
	m.clients[c.ID] = c
	return nil
}

func (m *MemoryStore) SaveCode(_ context.Context, c Code) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.codes[string(c.Hash)] = c
	return nil
}

func (m *MemoryStore) Code(_ context.Context, hash []byte) (Code, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.codes[string(hash)]
	if !ok {
		return Code{}, ErrNotFound
	}
	return c, nil
}

func (m *MemoryStore) Redeem(_ context.Context, hash []byte, at time.Time, access, refresh Token) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.codes[string(hash)]
	switch {
	case !ok:
		return ErrNotFound
	case c.UsedAt != nil:
		return ErrUsed
	}
	c.UsedAt = &at
	m.codes[string(hash)] = c
	m.tokens[string(access.Hash)] = access
	m.tokens[string(refresh.Hash)] = refresh
	return nil
}

func (m *MemoryStore) Token(_ context.Context, hash []byte) (Token, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[string(hash)]
	if !ok {
		return Token{}, ErrNotFound
	}
	return t, nil
}

func (m *MemoryStore) Rotate(_ context.Context, hash []byte, at time.Time, successor []byte, access, refresh Token) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[string(hash)]
	switch {
	case !ok:
		return ErrNotFound
	case t.UsedAt != nil:
		return ErrUsed
	}
	t.UsedAt, t.Successor = &at, successor
	m.tokens[string(hash)] = t
	m.tokens[string(access.Hash)] = access
	m.tokens[string(refresh.Hash)] = refresh
	return nil
}

func (m *MemoryStore) DeleteGrantTokens(_ context.Context, grantID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, t := range m.tokens {
		if t.GrantID == grantID {
			delete(m.tokens, k)
		}
	}
	for k, c := range m.codes {
		if c.GrantID == grantID {
			delete(m.codes, k)
		}
	}
	return nil
}

func (m *MemoryStore) DeleteExpired(_ context.Context, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, t := range m.tokens {
		if !now.Before(t.ExpiresAt) {
			delete(m.tokens, k)
		}
	}
	for k, c := range m.codes {
		if !now.Before(c.ExpiresAt) {
			delete(m.codes, k)
		}
	}
	return nil
}

// DeleteUnclaimedClients: a memory store knows a client is claimed once a
// code was issued to it.
func (m *MemoryStore) DeleteUnclaimedClients(_ context.Context, before time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	claimed := map[string]bool{}
	for _, c := range m.codes {
		claimed[c.ClientID] = true
	}
	for _, t := range m.tokens {
		claimed[t.ClientID] = true
	}
	n := 0
	for id, c := range m.clients {
		if c.Source == SourceDynamic && c.CreatedAt.Before(before) && !claimed[id] {
			delete(m.clients, id)
			n++
		}
	}
	return n, nil
}

package server

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"time"
)

// MemoryStore is a [Store] in memory, for tests and single-process tools.
type MemoryStore struct {
	mu       sync.Mutex
	clients  map[string]Client
	codes    map[string]Code
	tokens   map[string]Token
	families map[string]Family
}

// NewMemoryStore is an empty store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{clients: map[string]Client{}, codes: map[string]Code{}, tokens: map[string]Token{}, families: map[string]Family{}}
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

func (m *MemoryStore) Redeem(_ context.Context, hash []byte, at time.Time, access Token, family Family) error {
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
	m.families[string(family.Hash)] = family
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

func (m *MemoryStore) Family(_ context.Context, hash []byte) (Family, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.families[string(hash)]
	if !ok {
		return Family{}, ErrNotFound
	}
	return f, nil
}

func (m *MemoryStore) RotateFamily(_ context.Context, hash, current []byte, at time.Time, next, successor []byte, access Token) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.families[string(hash)]
	switch {
	case !ok:
		return ErrNotFound
	case !bytes.Equal(f.CurrentHash, current):
		return ErrUsed
	}
	f.PreviousHash, f.PreviousUsedAt, f.Successor, f.CurrentHash = current, &at, successor, next
	m.families[string(hash)] = f
	m.tokens[string(access.Hash)] = access
	return nil
}

func (m *MemoryStore) ClearPrevious(_ context.Context, before time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, f := range m.families {
		if f.PreviousUsedAt != nil && f.PreviousUsedAt.Before(before) {
			f.PreviousHash, f.PreviousUsedAt, f.Successor = nil, nil, nil
			m.families[k] = f
		}
	}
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
	for k, f := range m.families {
		if f.GrantID == grantID {
			delete(m.families, k)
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
	for k, f := range m.families {
		if !now.Before(f.ExpiresAt) {
			delete(m.families, k)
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
	for _, f := range m.families {
		claimed[f.ClientID] = true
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

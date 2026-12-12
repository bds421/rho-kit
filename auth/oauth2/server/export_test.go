package server

// Families is how many refresh families m holds, and Tokens how many
// access tokens: what a grant leaves in storage.
func (m *MemoryStore) Families() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.families)
}

func (m *MemoryStore) Tokens() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.tokens)
}

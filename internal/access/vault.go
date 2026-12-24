package access

import (
	"context"
	"sync"
)

// Vault lends a private copy only to the trusted executor. Neither a read
// endpoint nor an agent-selected callback is part of the transport contract.
type Vault interface {
	With(context.Context, string, func([]byte) error) error
}

// MemoryVault is for synthetic workloads only. Never restore it from an
// installation's environment or from its credential tables.
type MemoryVault struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (m *MemoryVault) Put(ref string, material []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !valid(ref) || len(material) == 0 {
		return ErrDenied
	}
	if m.data == nil {
		m.data = make(map[string][]byte)
	}
	if _, exists := m.data[ref]; exists {
		return ErrConflict
	}
	m.data[ref] = append([]byte(nil), material...)
	return nil
}
func (m *MemoryVault) Forget(ref string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.data[ref])
	delete(m.data, ref)
}
func (m *MemoryVault) With(ctx context.Context, ref string, use func([]byte) error) error {
	m.mu.Lock()
	value := append([]byte(nil), m.data[ref]...)
	m.mu.Unlock()
	defer clear(value)
	if len(value) == 0 || ctx.Err() != nil {
		return ErrUnavailable
	}
	return use(value)
}

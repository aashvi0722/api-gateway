package budget

import (
	"context"
	"sync"
	"time"
)

// NewMemoryLedger returns a ledger that is lost on restart and not shared.
func NewMemoryLedger() *Ledger {
	return &Ledger{&memory{entries: make(map[string]memoryEntry)}}
}

type memory struct {
	mu      sync.Mutex
	entries map[string]memoryEntry
}

type memoryEntry struct {
	used    Amount
	expires time.Time
}

func (m *memory) reserve(_ context.Context, key string, limit Limit, more Amount, expires time.Time) (Amount, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	used := m.entries[key].used
	if !limit.fits(used, more) {
		return used, false, nil
	}
	m.put(key, more, expires)
	return used, true, nil
}

func (m *memory) add(_ context.Context, key string, more Amount, expires time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.put(key, more, expires)
	return nil
}

func (m *memory) get(_ context.Context, key string) (Amount, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.entries[key].used, nil
}

// put must be called with the lock held.
func (m *memory) put(key string, more Amount, expires time.Time) {
	e, exists := m.entries[key]
	if !exists { // Happens once per key and period, so old entries go in time.
		for old, entry := range m.entries {
			if time.Now().After(entry.expires) {
				delete(m.entries, old)
			}
		}
	}
	e.used.Tokens += more.Tokens
	e.used.NanoUSD += more.NanoUSD
	e.expires = expires
	m.entries[key] = e
}

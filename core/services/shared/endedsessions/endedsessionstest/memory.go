// Package endedsessionstest holds the store the tests put under a record of
// ended sessions.
package endedsessionstest

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Memory is an endedsessions.Store in memory. Several records over one Memory
// stand for several replicas over one Valkey.
type Memory struct {
	mu      sync.Mutex
	now     time.Time
	down    bool
	entries map[string]entry
}

type entry struct {
	value string
	until time.Time
}

// NewMemory returns an empty store.
func NewMemory() *Memory {
	return &Memory{now: time.Now(), entries: map[string]entry{}}
}

// SetDown makes every call fail, or lets them pass again.
func (m *Memory) SetDown(down bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.down = down
}

// Advance lets the time of the store pass by d.
func (m *Memory) Advance(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.now = m.now.Add(d)
}

// Len is the number of entries that have not run out.
func (m *Memory) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, e := range m.entries {
		if m.now.Before(e.until) {
			n++
		}
	}
	return n
}

// Read implements endedsessions.Store.
func (m *Memory) Read(_ context.Context, keys ...string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down {
		return nil, errors.New("the store is down")
	}
	values := make([]string, len(keys))
	for i, key := range keys {
		if e, ok := m.entries[key]; ok && m.now.Before(e.until) {
			values[i] = e.value
		}
	}
	return values, nil
}

// Write implements endedsessions.Store.
func (m *Memory) Write(_ context.Context, key, value string, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down {
		return errors.New("the store is down")
	}
	m.entries[key] = entry{value: value, until: m.now.Add(ttl)}
	return nil
}

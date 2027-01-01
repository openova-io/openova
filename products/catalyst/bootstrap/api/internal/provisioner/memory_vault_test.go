package provisioner

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"sync"
)

// memoryVault is a secret store of the tests.
type memoryVault struct {
	mu      sync.Mutex
	entries map[string][]byte
	seals   int
}

func newMemoryVault() *memoryVault { return &memoryVault{entries: map[string][]byte{}} }

func (v *memoryVault) Seal(_ context.Context, id string, sealed []byte) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.entries[id] = bytes.Clone(sealed)
	v.seals++
	return nil
}

func (v *memoryVault) Open(_ context.Context, id string) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if sealed, held := v.entries[id]; held {
		return bytes.Clone(sealed), nil
	}
	return nil, ErrNoKeptKeys
}

func (v *memoryVault) Remove(_ context.Context, id string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.entries, id)
	return nil
}

func (v *memoryVault) ids() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Sorted(maps.Keys(v.entries))
}

// Every run keeps the key of its state; main registers OpenBao.
func init() { SetKeyVault(newMemoryVault()) }

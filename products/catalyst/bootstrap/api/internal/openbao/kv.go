package openbao

import (
	"context"
	"errors"
)

// KV is one key-value engine of the store: a Client and the path it is mounted
// at. An entry that does not exist reads as nil without an error.
type KV struct {
	Client *Client
	Mount  string
}

// Get reads the newest version of an entry.
func (kv KV) Get(ctx context.Context, path string) (map[string]any, error) {
	data, err := kv.Client.GetKVv2(ctx, kv.Mount, path)
	if errors.Is(err, ErrSecretNotFound) {
		return nil, nil
	}
	return data, err
}

// Put writes a new version of an entry.
func (kv KV) Put(ctx context.Context, path string, data map[string]any) error {
	return kv.Client.PutKVv2(ctx, kv.Mount, path, data)
}

package hetzner

import (
	"context"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.StorageKeyReader = (*Provider)(nil)

// ReadStorageKeys implements providers.StorageKeyReader with one call that the
// owner's own key signs: this cloud has no call that lists such keys, and none
// that makes, switches off or ends one, so the adapter is no
// providers.StorageKeyManager.
func (p *Provider) ReadStorageKeys(ctx context.Context, in providers.StorageKeyInput) (providers.OwnKeys, error) {
	id := in.Creds.Get("object_storage_access_key")
	if in.KeyID != id {
		return providers.OwnKeys{}, &providers.OwnKeyError{Kind: providers.OwnKeyUnsuitable, Said: "the key named is not the one of the credentials, and no other can be read"}
	}
	accepted, err := p.ValidateObjectStorage(ctx, in.Creds.Get("object_storage_region"), id, in.Creds.Get("object_storage_secret_key"))
	if err != nil {
		return providers.OwnKeys{}, err
	}
	return providers.OwnKeys{Keys: []providers.OwnKey{{ID: id, Active: accepted, LastUsedUnread: "this cloud does not report the use of a key"}}}, nil
}

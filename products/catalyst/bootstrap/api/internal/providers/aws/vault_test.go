package aws

import (
	"context"
	"sync"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// testVault is the secret store of these tests.
type testVault struct{ entries sync.Map }

func (v *testVault) Seal(_ context.Context, id string, sealed []byte) error {
	v.entries.Store(id, sealed)
	return nil
}

func (v *testVault) Open(_ context.Context, id string) ([]byte, error) {
	raw, held := v.entries.Load(id)
	if !held {
		return nil, provisioner.ErrNoKeptKeys
	}
	return raw.([]byte), nil
}

func (v *testVault) Remove(_ context.Context, id string) error {
	v.entries.Delete(id)
	return nil
}

func init() { provisioner.SetKeyVault(&testVault{}) }

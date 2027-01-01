// parent_access.go: providers.ParentAccess of this adapter. The module writes
// no packet filter on its owner's machine (infra/providers/given-server,
// ssh_allowed_cidrs in variables.tf): the creation opens nothing for the
// parent, so there is nothing to close. What the owner set in a filter of his
// own in front of the machine is his; the adapter has no call that reads it.

package givenserver

import (
	"context"
	"fmt"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.ParentAccess = (*Provider)(nil)

// CloseParentAccess implements providers.ParentAccess.
func (p *Provider) CloseParentAccess(_ context.Context, in providers.ParentAccessInput) error {
	if err := in.Check(); err != nil {
		return fmt.Errorf("given-server: %w", err)
	}
	return nil
}

// OpenParentAccess implements providers.ParentAccess.
func (p *Provider) OpenParentAccess(_ context.Context, in providers.ParentAccessInput) ([]string, error) {
	if err := in.Check(); err != nil {
		return nil, fmt.Errorf("given-server: %w", err)
	}
	return nil, nil
}

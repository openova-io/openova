// parent_access.go: providers.ParentAccess of this adapter. The module makes no
// packet filter (infra/providers/local/main.tf): the creation opens nothing for
// the parent, so there is nothing to close and nothing is ever open.

package local

import (
	"context"
	"fmt"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.ParentAccess = (*Provider)(nil)

// CloseParentAccess implements providers.ParentAccess.
func (p *Provider) CloseParentAccess(_ context.Context, in providers.ParentAccessInput) error {
	if err := in.Check(); err != nil {
		return fmt.Errorf("local: %w", err)
	}
	return nil
}

// OpenParentAccess implements providers.ParentAccess.
func (p *Provider) OpenParentAccess(_ context.Context, in providers.ParentAccessInput) ([]string, error) {
	if err := in.Check(); err != nil {
		return nil, fmt.Errorf("local: %w", err)
	}
	return nil, nil
}

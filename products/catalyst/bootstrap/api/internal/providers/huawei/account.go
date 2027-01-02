package huawei

import (
	"context"
	"fmt"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.AccountMatcher = (*Provider)(nil)

// MatchAccount implements providers.AccountMatcher. The variables file names the
// project the installation was made in, an id that no other account has; the
// cloud accepts a key only for a project of its own account (ProbeKey).
func (p *Provider) MatchAccount(ctx context.Context, creds providers.ProviderCreds, made providers.Made) error {
	const project = "project_id"
	if made.Access[project] == "" {
		return fmt.Errorf("the installation's work folder does not name the project it was made in: %w", providers.ErrAccountNotRecorded)
	}
	if !made.SameAccess(creds, project) {
		return &providers.FieldError{Field: project, Message: "this is another project than the one the installation was made in"}
	}
	accepted, err := p.ProbeKey(ctx, creds)
	if err != nil {
		return err
	}
	if !accepted {
		return &providers.FieldError{Field: "access_key", Message: "the cloud does not accept this access key for the project the installation was made in"}
	}
	return nil
}

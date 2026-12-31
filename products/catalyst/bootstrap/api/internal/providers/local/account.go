package local

import (
	"context"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.AccountMatcher = (*Provider)(nil)

// MatchAccount implements providers.AccountMatcher. The pack has no account: an
// installation stands at the machine driver whose address it was made with.
func (p *Provider) MatchAccount(_ context.Context, creds providers.ProviderCreds, made providers.Made) error {
	if runnerSocket(creds) != runnerSocket(providers.ProviderCreds{Raw: made.Access}) {
		return &providers.FieldError{Field: credRunnerSocket, Message: "this is the address of another machine driver than the one the installation was made on"}
	}
	return nil
}

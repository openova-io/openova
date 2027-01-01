package givenserver

import (
	"context"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.AccountMatcher = (*Provider)(nil)

// MatchAccount implements providers.AccountMatcher. An owner's server stands in
// no account: the machine, its address and its host key (MachineFields), takes
// the account's place. The record of the deployment names it and a call that
// names another one is refused before this question
// (providergroup.CallCredentials), so the access that arrives here has to name
// the machine, and where the access of the making was kept it has to be the
// same. Whose installation is on the machine, Wipe reads there.
func (p *Provider) MatchAccount(_ context.Context, creds providers.ProviderCreds, made providers.Made) error {
	for _, field := range p.MachineFields() {
		given, kept := strings.TrimSpace(creds.Get(field)), strings.TrimSpace(made.Access[field])
		switch {
		case given == "":
			return &providers.FieldError{Field: field, Message: "nothing names the server the installation stands on"}
		case kept != "" && kept != given:
			return &providers.FieldError{Field: field, Message: "this names another server than the one the installation was made on"}
		}
	}
	return nil
}

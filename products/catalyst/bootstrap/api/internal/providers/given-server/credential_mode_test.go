package givenserver

import (
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// TestNoIdentityIsMintedOnAGivenServer: a server has no cloud that could make
// an identity, so the mode is refused and never falls back to the owner's key.
func TestNoIdentityIsMintedOnAGivenServer(t *testing.T) {
	for mode, refused := range map[string]bool{"": false, provisioner.CredentialModeSupplied: false, provisioner.CredentialModeMinted: true} {
		if fe := provisioner.RefuseCredentialMode(&provisioner.Request{Provider: Name, CloudCredentialMode: mode}); (fe != nil) != refused {
			t.Errorf("mode %q: %v, want refused %t", mode, fe, refused)
		}
	}
}

package conformance

import (
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// TestAccountMatchers: every shipped adapter can compare the account of an
// access with the one an installation was made in. Without it a wipe on that
// cloud is refused (providergroup.CheckAccounts).
func TestAccountMatchers(t *testing.T) {
	packs, err := cloudprofile.LoadPacks(providersDir())
	if err != nil || len(packs) == 0 {
		t.Fatalf("%d packs, %v", len(packs), err)
	}
	for name := range packs {
		if _, ok, err := providers.As[providers.AccountMatcher](name); err != nil || !ok {
			t.Errorf("%s does not implement AccountMatcher (%v)", name, err)
		}
	}
}

package providergroup

import (
	"context"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// wiped keeps the ProtectedIDs of the wipe it was asked for.
type wiped struct {
	asked
	protected map[string]struct{}
}

func (w *wiped) Wipe(_ context.Context, spec providers.WipeSpec, _ func(string)) (*providers.WipeResult, error) {
	w.protected = spec.ProtectedIDs
	return &providers.WipeResult{TofuDestroyed: true, VerifiedZeroOrphans: true, KindsRead: []string{"servers"}}, nil
}

// An adapter reclaims the free volumes of the storage driver only when it is
// told whose it must leave alone (WipeSpec.ProtectedIDs). A group whose account
// is unknown is never told, not even beside a group whose account is known.
func TestReclaimable_OnlyInAKnownAccount(t *testing.T) {
	const cloud = "s666-reclaim"
	fake := &wiped{}
	providers.RegisterProvider(cloud, fake)
	others := map[string]struct{}{"live0001": {}}
	for _, c := range []struct {
		name  string
		files map[string]string
		told  bool
	}{
		{"no state", nil, false},
		{"the empty state a destroy writes into an empty folder", map[string]string{stateFile: emptied}, false},
		{"a state", map[string]string{stateFile: made}, true},
		{"a state a destroy emptied", map[string]string{stateFile: emptied, stateBackup: made}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			call := Call{Group: provisioner.ProviderGroup{Provider: cloud}, Dir: workFolder(t, c.files), Creds: map[string]string{"key": "GIVEN-VALUE"}}
			fake.protected = nil
			Wipe(context.Background(), WipeInput{DeploymentID: "dep-1", FQDN: "dep-1.example.com", Protected: others}, call, true, func(string, string, string) {})
			if (fake.protected != nil) != c.told {
				t.Errorf("the wipe was told %v; want told %v", fake.protected, c.told)
			}
			fake.protected = nil
			if err := Destroy(context.Background(), "dep-1", "dep-1.example.com", false, []Call{call}, others, func(string) {}); err != nil {
				t.Fatal(err)
			}
			if (fake.protected != nil) != c.told {
				t.Errorf("the janitor's destroy was told %v; want told %v", fake.protected, c.told)
			}
		})
	}
}

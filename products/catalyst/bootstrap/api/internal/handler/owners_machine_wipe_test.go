// owners_machine_wipe_test.go: the wipe of a Sovereign on a machine that
// belongs to somebody else, through the engine and not the adapter alone.
package handler

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	givenserver "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/given-server"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// omFake is the real adapter of the pack with every capability it states; only
// its Wipe is recorded instead of run, so no machine is needed.
type omFake struct{ *givenserver.Provider }

const omName = "omfake"

func (omFake) Name() string { return omName }

func (omFake) Wipe(ctx context.Context, spec providers.WipeSpec, say func(string)) (*providers.WipeResult, error) {
	return s5Fake{name: omName}.Wipe(ctx, spec, say)
}

func init() { providers.RegisterProvider(omName, omFake{givenserver.New()}) }

// The drain deletes every volume claim after it set the volumes to Delete. A
// provider whose volumes stay with the machine's owner is never drained; one
// that does not say so is drained once, right before its wipe.
func TestWipe_VolumesOfTheMachinesOwnerAreNotDrained(t *testing.T) {
	for provider, want := range map[string][]string{
		omName: {"wipe " + omName},
		s5A:    {"drain home", "wipe " + s5A},
	} {
		t.Run(provider, func(t *testing.T) {
			s5Reset()
			req := provisioner.Request{
				SovereignFQDN: "sov.example.test",
				Regions:       []provisioner.RegionSpec{{Provider: provider, CloudRegion: "ra"}},
			}
			calls := providergroup.Calls("dep-owner", req, t.TempDir(), nil, providergroup.CallCredentials)
			in := providergroup.WipeInput{
				DeploymentID: "dep-owner", FQDN: req.SovereignFQDN,
				Drain: func(context.Context) { s5Record("drain", "home", "dep-owner", nil) },
			}
			groups := providergroup.WipeAll(context.Background(), in, calls, func(string, string, string) {})
			if len(groups) != 1 || !groups[0].TofuDestroyed {
				t.Fatalf("reports: %+v", groups)
			}
			var got []string
			s5Mu.Lock()
			for _, c := range s5Seen {
				got = append(got, c.Op+" "+c.Provider)
			}
			s5Mu.Unlock()
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("calls = %v, want %v", got, want)
			}
		})
	}
}

// Every other pack is drained as before: only the pack of an owner's machine
// states that the volumes stay.
func TestOnlyThePackOfAnOwnersMachineKeepsItsVolumes(t *testing.T) {
	names := providers.Names()
	for _, cloud := range []string{"aws", "hetzner", "huawei", givenserver.Name} {
		if !slices.Contains(names, cloud) {
			t.Errorf("%s is not registered: %v", cloud, names)
		}
	}
	for _, name := range names {
		_, kept, err := providers.As[providers.KeptVolumes](name)
		if want := name == givenserver.Name || name == omName; err != nil || kept != want {
			t.Errorf("%s: keeps its volumes = %v (%v), want %v", name, kept, err, want)
		}
	}
}

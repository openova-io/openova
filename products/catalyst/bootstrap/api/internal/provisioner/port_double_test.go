package provisioner

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// The tests of this package cannot import the adapters, because the adapters
// import this package. They run against portDouble, registered under the
// names of the two cloud packs so that Validate reads the real cloud profiles
// of the repository. Its Normalize applies only the rule every adapter
// shares, the required credentials; each adapter's own rules are tested in
// its package. "plain" is a registered adapter with no optional capability.
func init() {
	ProvidersDir = filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers")
	providers.RegisterProvider("huawei", labelDouble{portDouble{name: "huawei"}, func(code, _ string) string {
		return providers.RegionLabelOf("hw", code)
	}})
	providers.RegisterProvider("hetzner", labelDouble{portDouble{name: "hetzner"}, func(_, cloudRegion string) string {
		return providers.RegionLabelOf("hz", strings.TrimRight(cloudRegion, "0123456789"))
	}})
	providers.RegisterProvider("plain", portDouble{name: "plain"})
}

// labelDouble is a portDouble that labels its regions, for the runs of a
// deployment of two providers. The labels of the real adapters are tested in
// tfvarsgolden.
type labelDouble struct {
	portDouble
	label func(code, cloudRegion string) string
}

func (d labelDouble) RegionLabel(code, cloudRegion string) string {
	return d.label(code, cloudRegion)
}

type portDouble struct{ name string }

func (d portDouble) Name() string { return d.name }

func (d portDouble) Normalize(spec *providers.ProvisionSpec, profile *cloudprofile.Profile) error {
	if doubleNormalize != nil {
		doubleNormalize(spec)
	}
	return providers.CheckCredentials(spec, profile)
}

func (d portDouble) TfVars(spec providers.ProvisionSpec, _ *cloudprofile.Profile) (map[string]any, error) {
	if doubleTfVars != nil {
		return doubleTfVars(spec)
	}
	return map[string]any{}, nil
}

// doubleNormalize and doubleTfVars give the double, for one test, what an
// adapter does to the spec before its checks (the place of each region) and
// the variables it returns (CLD-104). withDouble sets them and resets them when
// the test ends; a test that uses it does not run in parallel.
var (
	doubleNormalize func(*providers.ProvisionSpec)
	doubleTfVars    func(providers.ProvisionSpec) (map[string]any, error)
)

func withDouble(t *testing.T, normalize func(*providers.ProvisionSpec), tfVars func(providers.ProvisionSpec) (map[string]any, error)) {
	t.Helper()
	doubleNormalize, doubleTfVars = normalize, tfVars
	t.Cleanup(func() { doubleNormalize, doubleTfVars = nil, nil })
}

// oneCloudRegion places every region of spec the way an adapter of a cloud
// with one cloud region per Sovereign does: the entry's cloudRegion becomes
// its code, the credential "region" its cloud region, and the zone is empty.
func oneCloudRegion(spec *providers.ProvisionSpec) {
	for i := range spec.Regions {
		if spec.Regions[i].Code == "" {
			spec.Regions[i].Code = spec.Regions[i].CloudRegion
		}
		spec.Regions[i].CloudRegion = spec.Creds.Get("region")
		spec.Regions[i].Zone = ""
	}
}

func (d portDouble) Wipe(context.Context, providers.WipeSpec, func(string)) (*providers.WipeResult, error) {
	return nil, providers.ErrNotSupported
}

func (d portDouble) ListServers(context.Context, string, string, providers.ProviderCreds) ([]providers.ServerInfo, error) {
	return nil, providers.ErrNotSupported
}

func (d portDouble) ValidateCreds(context.Context, providers.ProviderCreds) error { return nil }

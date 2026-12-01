package handler

import (
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// TestDeploymentState_ProviderAndInstallation — CLD-124: the state that GET
// /api/v1/deployments/{id} answers names the cloud of the record and its
// installation, from which the console renders the credential inputs of a
// wipe. The cloud is the top-level field, else the one the regions name; a
// record that names none carries neither key.
func TestDeploymentState_ProviderAndInstallation(t *testing.T) {
	cases := []struct {
		name                   string
		req                    provisioner.Request
		provider, installation string
	}{
		{"top-level field", provisioner.Request{Provider: "Huawei", Installation: "site-a"}, "huawei", "site-a"},
		{"from the regions", provisioner.Request{Regions: []provisioner.RegionSpec{{Provider: "hetzner"}}}, "hetzner", ""},
		{"no cloud", provisioner.Request{}, "", ""},
	}
	for _, c := range cases {
		out := (&Deployment{ID: "state0001cafe000", Status: "failed", StartedAt: time.Now(), Request: c.req}).State()
		for key, want := range map[string]string{"provider": c.provider, "installation": c.installation} {
			got, ok := out[key]
			switch {
			case want == "" && ok:
				t.Errorf("%s: %s = %v, want no key", c.name, key, got)
			case want != "" && got != want:
				t.Errorf("%s: %s = %v (present %v), want %q", c.name, key, got, ok, want)
			}
		}
	}
}

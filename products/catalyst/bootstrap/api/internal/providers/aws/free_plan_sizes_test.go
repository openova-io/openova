package aws

import (
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// TestFreePlanSizes: the profile offers the two machine types that an
// account on the cloud's free plan may start and that are large enough to run
// a node. m7i-flex.large (2 vCPU, 8 GiB) passes the role rule of Normalize
// for the control plane and the workers; c7i-flex.large (2 vCPU, 4 GiB) passes
// it for the workers and is refused for the control plane. The defaults of
// the profile stay m6i.xlarge. Normalize does not call the cloud, and it does
// not lift the module's refusal of a control plane (variables.tf, pack.yaml
// spec.rolesNotOffered), which tests/free-plan-sizes.tftest.hcl of the module
// holds.
func TestFreePlanSizes(t *testing.T) {
	profile := packProfile(t)
	if d := profile.Spec.Compute.Defaults; d == nil || d.ControlPlaneFlavor != "m6i.xlarge" || d.WorkerFlavor != "m6i.xlarge" {
		t.Fatalf("flavor defaults %+v, want m6i.xlarge for both roles", d)
	}

	// The public on-demand list price per hour, Linux, us-east-1: the terms
	// of every other price of the profile.
	want := []struct {
		name   string
		vcpu   int
		memory float64
		roles  []string
		price  float64
	}{
		{"m7i-flex.large", 2, 8, []string{roleControlPlane, roleWorker}, 0.09576},
		{"c7i-flex.large", 2, 4, []string{roleWorker}, 0.08479},
	}
	for _, w := range want {
		i := slices.IndexFunc(profile.Spec.Compute.Flavors, func(f cloudprofile.Flavor) bool { return f.Name == w.name })
		if i < 0 {
			t.Fatalf("the profile lists no flavor %s", w.name)
		}
		f := profile.Spec.Compute.Flavors[i]
		if f.VCPU != w.vcpu || f.MemoryGiB != w.memory || !slices.Equal(f.Roles, w.roles) || f.Price == nil || f.Price.Amount != w.price || f.Price.Currency != "USD" || f.Price.Per != "hour" {
			t.Errorf("flavor %+v (price %+v), want %d vCPU, %g GiB, roles %v, %g USD per hour", f, f.Price, w.vcpu, w.memory, w.roles, w.price)
		}
	}

	region := func(cp, worker string) providers.ProvisionSpec {
		return providers.ProvisionSpec{Creds: fixtureCreds(), Regions: []providers.RegionSpec{{CloudRegion: "eu-central-1", ControlPlaneSize: cp, WorkerSize: worker, WorkerCount: 2}}}
	}
	for _, tc := range []struct{ cp, worker string }{
		{"m7i-flex.large", "m7i-flex.large"},
		{"m7i-flex.large", "c7i-flex.large"},
	} {
		s := region(tc.cp, tc.worker)
		if err := New().Normalize(&s, profile); err != nil {
			t.Errorf("Normalize of control plane %s and workers %s: %v", tc.cp, tc.worker, err)
			continue
		}
		if got := s.Regions[0]; got.ControlPlaneSize != tc.cp || got.WorkerSize != tc.worker {
			t.Errorf("Normalize changed the sizes to %s/%s, want %s/%s", got.ControlPlaneSize, got.WorkerSize, tc.cp, tc.worker)
		}
	}

	s := region("c7i-flex.large", "m7i-flex.large")
	err := New().Normalize(&s, profile)
	if fieldOf(err) != "regions[0].controlPlaneSize" || !strings.Contains(err.Error(), "is not a "+roleControlPlane+" flavor") {
		t.Fatalf("Normalize of a control plane of c7i-flex.large: %v, want the role rule's refusal on regions[0].controlPlaneSize", err)
	}
}

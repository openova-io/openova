package huawei

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// emptyLists answers every list of the adapter as empty. A cloud names the list
// in its answer also when it holds nothing.
const emptyLists = `{"servers":[],"volumes":[],"publicips":[],"loadbalancers":[],"nat_gateways":[],"vpcs":[],"security_groups":[],"keypairs":[],"peerings":[]}`

// A list that was not read whole is no proof that nothing stands: a listing that
// answers 404, one that counts more than it lists and one without its list each
// leave their kind among those not read and hold the wipe unverified. In every
// case an object of the deployment stands that the answer does not show.
func TestWipe_AListThatIsNotWholeKeepsTheRecordOpen(t *testing.T) {
	unpublished := map[string]any{"error_code": "APIGW.0101", "error_msg": "the API does not exist or has not been published"}
	for _, l := range []struct{ kind, path, key string }{
		{"servers", "/cloudservers/detail", "servers"},
		{"addresses", "/publicips", "publicips"},
		{"NAT gateways", "/nat_gateways", "nat_gateways"},
		{"networks", "/vpcs", "vpcs"},
		{"security groups", "/security-groups", "security_groups"},
		{"load balancers", "/elb/loadbalancers", "loadbalancers"},
		{"key pairs", "/os-keypairs", "keypairs"},
		{sweptKind, "/cloudvolumes/detail", "volumes"},
	} {
		for name, answer := range map[string]struct {
			status int
			body   map[string]any
		}{
			"404":              {404, unpublished},
			"cut":              {200, map[string]any{"count": 1, l.key: []any{}}},
			"without its list": {200, map[string]any{}},
		} {
			t.Run(l.kind+" "+name, func(t *testing.T) {
				neutralizeEVSThrottle(t)
				gateServe(t, gateAccount(t), func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, l.path) {
						return false
					}
					bdAnswer(w, answer.status, answer.body)
					return true
				})
				out, err := New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: owA, SovereignFQDN: owFQDN, Creds: gateCreds(), ProtectedIDs: map[string]struct{}{owA[:8]: {}}}, func(string) {})
				if err != nil {
					t.Fatal(err)
				}
				if !out.TofuDestroyed || out.VerifiedZeroOrphans || (!out.NotEmpty && !out.DisksLeft) {
					t.Errorf("VerifiedZeroOrphans %v, NotEmpty %v, DisksLeft %v; want the record kept open", out.VerifiedZeroOrphans, out.NotEmpty, out.DisksLeft)
				}
				if slices.Contains(out.KindsRead, l.kind) || !slices.Contains(out.KindsNotRead, l.kind) {
					t.Errorf("read %q, not read %q; want %s not read", out.KindsRead, out.KindsNotRead, l.kind)
				}
				if len(out.Errors) == 0 {
					t.Error("no error names the list that failed")
				}
			})
		}
	}
}

// The lists of the wipe go to the end of a list longer than one answer, and a
// cloud that answers every page alike is an error. The one object of the
// deployment is the last of the list.
func TestWipeLists_ReadEveryPage(t *testing.T) {
	hw, err := credsFromProviderCreds(gateCreds())
	if err != nil {
		t.Fatal(err)
	}
	scope, err := newDeploymentScope(leftoverSpec.SovereignFQDN, leftoverSpec.DeploymentID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, client := context.Background(), httpClientFor(hw)
	for _, l := range []struct {
		path, key, mode string
		found           int
		list            func() (int, error)
	}{
		{"/cloudservers/detail", "servers", "page", 1, func() (int, error) {
			got, err := listECSByNamePrefix(ctx, client, hw, testRegion, scope)
			return len(got), err
		}},
		{"/publicips", "publicips", "marker", 1, func() (int, error) {
			got, err := listEIPsByNamePrefix(ctx, client, hw, testRegion, scope)
			return len(got), err
		}},
		{"/elb/loadbalancers", "loadbalancers", "marker", 1, func() (int, error) {
			got, err := listELBsByName(ctx, client, hw, testRegion, scope.owns)
			return len(got), err
		}},
		{"/nat_gateways", "nat_gateways", "marker", 1, func() (int, error) {
			got, err := listNATsByName(ctx, client, hw, testRegion, scope)
			return len(got), err
		}},
		{"/vpcs", "vpcs", "marker", 1, func() (int, error) {
			got, err := listVPCsByName(ctx, client, hw, testRegion, scope)
			return len(got), err
		}},
		{"/cloudvolumes/detail", "volumes", "offset", 0, func() (int, error) { // none of them is a disk of the storage driver
			got, _, err := sweepEVS(ctx, hw, testRegion, reclaim{}, false, nil)
			return got, err
		}},
	} {
		t.Run(l.key, func(t *testing.T) {
			pagedCloud(t, l.path, l.key, l.mode, 450, false)
			if got, err := l.list(); err != nil || got != l.found {
				t.Errorf("found %d, %v; want %d", got, err, l.found)
			}
			pagedCloud(t, l.path, l.key, l.mode, 450, true)
			if got, err := l.list(); err == nil {
				t.Errorf("a cloud that ignores the paging: found %d and no error", got)
			}
		})
	}
}

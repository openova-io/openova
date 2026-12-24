package controller

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// edgesOf is spec.dependsOn of the HelmRelease in a region file, by name.
func edgesOf(t *testing.T, objs []*unstructured.Unstructured) []string {
	t.Helper()
	out := []string{}
	for _, o := range objs {
		if o.GetKind() != "HelmRelease" {
			continue
		}
		deps, _, _ := unstructured.NestedSlice(o.Object, "spec", "dependsOn")
		for _, d := range deps {
			out = append(out, d.(map[string]interface{})["name"].(string))
		}
	}
	return out
}

// An Application that declares a sibling product: the fence of each of its
// releases lists the sibling and no other product, and each release waits for
// the release the sibling really has in that region.
func TestReconcile_DeclaredSibling_OpensTheFenceAndWaitsForItsRelease(t *testing.T) {
	perCluster := func(rows ...interface{}) map[string]interface{} {
		return map[string]interface{}{"perCluster": rows}
	}
	row := func(region, hr string) interface{} {
		return map[string]interface{}{"region": region, "hr": hr}
	}
	for _, tc := range []struct {
		name         string
		status       map[string]interface{}
		edgeA, edgeB []string
	}{
		{"nothing recorded yet", nil, []string{"ledger-mgmt-a"}, []string{"ledger-mgmt-b"}},
		{"fan-out in both regions", perCluster(row(testRegionA, "ledger-rtz-a"), row(testRegionB, "ledger-rtz-b")),
			[]string{"ledger-rtz-a"}, []string{"ledger-rtz-b"}},
		{"fan-out in one region", perCluster(row(testRegionA, "ledger-mgmt-a")), []string{"ledger-mgmt-a"}, []string{}},
		{"one release per region, named like the Application",
			map[string]interface{}{"regions": []interface{}{map[string]interface{}{"name": testRegionA}}},
			[]string{"ledger"}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := makeApp("acme", "ledger", "acme-prod", "bp-ledger", "1.0.0", "single-region", []string{testRegionA}, nil)
			if tc.status != nil {
				ledger.Object["status"] = tc.status
			}
			fg := newFakeGitea()
			fg.orgsExist["acme"] = true
			r := newReconciler(t, fg, ledger,
				makeApp("acme", "blog", "acme-prod", "bp-blog", "1.0.0", "single-region", []string{testRegionA}, nil),
				dependOn(hotStandbyApp("mgmt-A", "mgmt-B"), "ledger"),
				makeMultiRegionEnv("acme-prod", "acme", "prod"), makeOrg("acme"),
				makeBlueprintNoTopology("bp-grafana", "1.0.6", "primary+standby"),
				makeBlueprintNoTopology("bp-ledger", "1.0.0", "singleton"),
				makeBlueprintNoTopology("bp-blog", "1.0.0", "singleton"))
			reconcileFromCluster(t, r, "acme", "obs")

			for region, want := range map[string][]string{testRegionA: tc.edgeA, testRegionB: tc.edgeB} {
				objs := regionFileObjs(t, fg, "acme", region, "obs")
				for _, own := range ownNamesOfFences(t, objs) {
					wantOwn(t, own, []string{"obs-mgmt-a", "obs-mgmt-b", "ledger"}, []string{"blog"})
				}
				if got := edgesOf(t, objs); !reflect.DeepEqual(got, want) {
					t.Errorf("region %s waits for %v, want %v", region, got, want)
				}
			}
		})
	}
}

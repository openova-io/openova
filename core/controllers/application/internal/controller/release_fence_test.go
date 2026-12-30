package controller

import (
	"context"
	"errors"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ownNamesOfFences reads the region file of one Application and proves that
// every HelmRelease in it has exactly one fence of the right shape. It returns
// the names that each fence leaves open, by the release it selects.
func ownNamesOfFences(t *testing.T, objs []*unstructured.Unstructured) map[string]map[string]bool {
	t.Helper()
	releases := map[string]bool{}
	out := map[string]map[string]bool{}
	for _, o := range objs {
		switch o.GetKind() {
		case "HelmRelease":
			name, _, _ := unstructured.NestedString(o.Object, "spec", "releaseName")
			if name == "" {
				name = o.GetName()
			}
			releases[name] = true
		case "CiliumNetworkPolicy":
			spec := o.Object["spec"].(map[string]interface{})
			release, _, _ := unstructured.NestedString(spec, "endpointSelector", "matchLabels", "app.kubernetes.io/instance")
			if _, twice := out[release]; twice || release == "" {
				t.Fatalf("%s selects release %q, which is empty or has a fence already", o.GetName(), release)
			}
			if want := map[string]interface{}{"ingress": false, "egress": false}; !reflect.DeepEqual(spec["enableDefaultDeny"], want) {
				t.Errorf("%s: enableDefaultDeny = %v, want %v", o.GetName(), spec["enableDefaultDeny"], want)
			}
			for _, allow := range []string{"ingress", "egress"} {
				if _, ok := spec[allow]; ok {
					t.Errorf("%s carries an allow rule %q", o.GetName(), allow)
				}
			}
			out[release] = ownNamesOfFence(t, o)
		}
	}
	if len(releases) == 0 {
		t.Fatal("the region file carries no HelmRelease")
	}
	for r := range releases {
		if out[r] == nil {
			t.Errorf("release %s has no fence", r)
		}
	}
	if len(out) != len(releases) {
		t.Errorf("%d fences for %d releases", len(out), len(releases))
	}
	return out
}

func ownNamesOfFence(t *testing.T, fence *unstructured.Unstructured) map[string]bool {
	t.Helper()
	rules, _, _ := unstructured.NestedSlice(fence.Object, "spec", "egressDeny")
	if len(rules) != 1 {
		t.Fatalf("%s: egressDeny = %v, want one rule", fence.GetName(), rules)
	}
	closed := map[string]bool{}
	own := map[string]bool{}
	for _, e := range rules[0].(map[string]interface{})["toEndpoints"].([]interface{}) {
		for _, x := range e.(map[string]interface{})["matchExpressions"].([]interface{}) {
			m := x.(map[string]interface{})
			if m["operator"] != "NotIn" {
				continue
			}
			closed[m["key"].(string)] = true
			for _, v := range m["values"].([]interface{}) {
				own[v.(string)] = true
			}
		}
	}
	if !closed["app.kubernetes.io/instance"] || !closed["cnpg.io/cluster"] {
		t.Errorf("%s closes %v, want release labels and database labels", fence.GetName(), closed)
	}
	return own
}

func wantOwn(t *testing.T, got map[string]bool, own, foreign []string) {
	t.Helper()
	for _, n := range own {
		if !got[n] {
			t.Errorf("%s is the Application's own and is closed to it: %v", n, got)
		}
	}
	for _, n := range foreign {
		if got[n] {
			t.Errorf("%s is another product's and stays open: %v", n, got)
		}
	}
}

func dependOn(app *unstructured.Unstructured, name string) *unstructured.Unstructured {
	app.Object["spec"].(map[string]interface{})["dependsOn"] = []interface{}{
		map[string]interface{}{"name": name},
	}
	return app
}

// declaresItsCluster gives bp the declaration that the Blueprint of a database
// instance carries in the repository.
func declaresItsCluster(bp *unstructured.Unstructured) *unstructured.Unstructured {
	if err := unstructured.SetNestedMap(bp.Object, map[string]interface{}{"value": "instance.name", "default": "postgres"},
		"spec", "manifests", "databaseClusters"); err != nil {
		panic(err)
	}
	return bp
}

// ordersInstance is a bound database Application whose Cluster has a name that
// neither its release nor its Application carries.
func ordersInstance() []*unstructured.Unstructured {
	bp := declaresItsCluster(makeBlueprintNoTopology("bp-postgres", "0.2.6", "singleton"))
	return []*unstructured.Unstructured{
		makeApp("acme", "orders", "acme-prod", "bp-postgres", "0.2.6", "single-region",
			[]string{testRegionA}, map[string]interface{}{"instance": map[string]interface{}{"name": "orders-db"}}),
		bp,
	}
}

// Topology fan-out: two releases of one Application in two regions, bound to a
// database. All three are own in the fence of each region.
func TestReconcile_ReleaseFence_TopologyFanOut(t *testing.T) {
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	objs := append(ordersInstance(),
		dependOn(hotStandbyApp("mgmt-A", "mgmt-B"), "orders"),
		makeMultiRegionEnv("acme-prod", "acme", "prod"), makeOrg("acme"),
		makeBlueprintNoTopology("bp-grafana", "1.0.6", "primary+standby"),
		makeApp("acme", "other", "acme-prod", "bp-postgres", "0.2.6", "single-region", []string{testRegionA}, nil),
		makeCNPGCluster("acme", "other-db", "other", "Cluster in healthy state"))
	r := newReconciler(t, fg, objs...)
	reconcileFromCluster(t, r, "acme", "obs")

	for _, region := range []string{testRegionA, testRegionB} {
		fences := ownNamesOfFences(t, regionFileObjs(t, fg, "acme", region, "obs"))
		for _, own := range fences {
			wantOwn(t, own, []string{"obs-mgmt-a", "obs-mgmt-b", "orders", "orders-db"}, []string{"other", "other-db"})
		}
	}
}

// Per-region path: a Blueprint without topology and a single region.
func TestReconcile_ReleaseFence_PerRegionPath(t *testing.T) {
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	objs := append(ordersInstance(),
		dependOn(makeApp("acme", "shop", "acme-prod", "bp-shop", "1.0.0", "single-region", []string{testRegionA}, nil), "orders"),
		makeEnv("acme-prod", "acme", "prod"), makeOrg("acme"),
		makeBlueprint("bp-shop", "1.0.0", nil, []string{"single-region"}),
		makeCNPGCluster("acme", "shop-own-db", "shop", "Cluster in healthy state"),
		makeCNPGCluster("acme", "other-db", "other", "Cluster in healthy state"))
	r := newReconciler(t, fg, objs...)
	reconcileFromCluster(t, r, "acme", "shop")

	for _, own := range ownNamesOfFences(t, regionFileObjs(t, fg, "acme", testRegionA, "shop")) {
		wantOwn(t, own, []string{"shop", "shop-own-db", "orders", "orders-db"}, []string{"other", "other-db"})
	}
}

// When the databases of a chart that the table does not know cannot be read,
// nothing is committed: a fence that lacks the Application's own database
// would cut the Application from it.
func TestReconcile_ReleaseFence_UnreadableDatabasesCommitNothing(t *testing.T) {
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg,
		makeApp("acme", "shop", "acme-prod", "bp-shop", "1.0.0", "single-region", []string{testRegionA}, nil),
		makeEnv("acme-prod", "acme", "prod"), makeOrg("acme"),
		makeBlueprint("bp-shop", "1.0.0", nil, []string{"single-region"}))
	errCNPGList(t, r, errors.New("the API server does not answer"))
	app, err := r.Dynamic.Resource(ApplicationGVR).Namespace("acme").Get(context.Background(), "shop", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(context.Background(), app); err == nil {
		t.Error("Reconcile hid the failed read")
	}
	if objs := regionFileObjs(t, fg, "acme", testRegionA, "shop"); len(objs) != 0 {
		t.Errorf("%d objects were committed", len(objs))
	}
}

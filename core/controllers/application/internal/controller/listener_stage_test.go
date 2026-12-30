package controller

// SEC-330 — the controller hands the store's listener stage it is given (env
// OPENBAO_LISTENER_STAGE, the catalyst chart's openova.openbao.listenerStage)
// to every Application's release as global.openbaoListenerStage, whichever path
// renders the release: one per planned region (a Blueprint without a
// topology), or the topology fan-out's one per cluster.

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// renderPath is one way an Application becomes HelmReleases, with the number
// of releases it must commit over both regions.
type renderPath struct {
	name     string
	mode     string
	regions  []string
	bp       func() *unstructured.Unstructured
	releases int
	fanout   bool
}

func renderPaths() []renderPath {
	topology := func() *unstructured.Unstructured {
		return makeBlueprintWithActiveHotStandbyTopology("bp-db", "1.0.0", "mgmt", []string{"mgmt-A", "mgmt-B"})
	}
	return []renderPath{
		{name: "per region", mode: "single-region", regions: []string{testRegionA}, releases: 1,
			bp: func() *unstructured.Unstructured {
				return makeBlueprint("bp-db", "1.0.0", nil, []string{"single-region"})
			}},
		{name: "fan-out, singleton", mode: "single-region", regions: []string{testRegionA}, bp: topology, releases: 1, fanout: true},
		{name: "fan-out, two legs", mode: "active-hotstandby", regions: []string{testRegionA, testRegionB}, bp: topology, releases: 2, fanout: true},
	}
}

// committedReleases reconciles one Application through path p and returns the
// HelmReleases committed for it in every region.
func committedReleases(t *testing.T, p renderPath, stage string, params map[string]interface{}) []*unstructured.Unstructured {
	t.Helper()
	env := makeEnv("acme-prod", "acme", "prod")
	if len(p.regions) > 1 {
		env = makeMultiRegionEnv("acme-prod", "acme", "prod")
	}
	app := makeApp("acme", "site", "acme-prod", "bp-db", "1.0.0", p.mode, p.regions, params)
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, makeOrg("acme"), p.bp())
	r.Cfg.OpenBaoListenerStage = stage
	reconcileFromCluster(t, r, "acme", "site")

	var out []*unstructured.Unstructured
	for _, region := range []string{testRegionA, testRegionB} {
		for _, o := range regionFileObjs(t, fg, "acme", region, "site") {
			if o.GetKind() != "HelmRelease" {
				continue
			}
			// The fan-out stamps its topology; without this check a path that
			// quietly fell back to the per-region renderer would pass.
			if got := o.GetLabels()["catalyst.openova.io/topology"] != ""; got != p.fanout {
				t.Fatalf("%s: release %s is from the fan-out = %v, want %v", p.name, o.GetName(), got, p.fanout)
			}
			out = append(out, o)
		}
	}
	if len(out) != p.releases {
		t.Fatalf("%s: %d releases committed, want %d", p.name, len(out), p.releases)
	}
	return out
}

func TestReconcile_ReleaseCarriesTheListenerStage(t *testing.T) {
	for _, p := range renderPaths() {
		for _, stage := range []string{"both-clients-plain", "both-clients-tls", "tls"} {
			t.Run(p.name+"/"+stage, func(t *testing.T) {
				// The same parameters give the same global on every path, for
				// every leg: the Application's own keys kept, its stage not.
				for _, c := range []struct{ user, want map[string]interface{} }{
					{user: nil, want: map[string]interface{}{"openbaoListenerStage": stage}},
					{user: map[string]interface{}{"imageRegistry": "harbor.example", "openbaoListenerStage": "sent-by-the-user"},
						want: map[string]interface{}{"imageRegistry": "harbor.example", "openbaoListenerStage": stage}},
				} {
					params := map[string]interface{}{"size": "small"}
					if c.user != nil {
						params["global"] = c.user
					}
					for _, hr := range committedReleases(t, p, stage, params) {
						got, _, err := unstructured.NestedMap(hr.Object, "spec", "values", "global")
						if err != nil || !reflect.DeepEqual(got, c.want) {
							t.Errorf("release %s: values.global = %v (%v), want %v", hr.GetName(), got, err, c.want)
						}
						if size, _, _ := unstructured.NestedString(hr.Object, "spec", "values", "size"); size != "small" {
							t.Errorf("release %s lost the parameter size", hr.GetName())
						}
					}
				}
			})
		}
	}
}

// main.go refuses an empty stage at start; a Reconciler without one leaves
// the parameters as they are.
func TestReconcile_NoListenerStageWritesNothing(t *testing.T) {
	for _, p := range renderPaths() {
		for _, hr := range committedReleases(t, p, "", map[string]interface{}{"size": "small"}) {
			if g, found, _ := unstructured.NestedFieldNoCopy(hr.Object, "spec", "values", "global"); found {
				t.Errorf("%s: release %s has values.global %v, want none", p.name, hr.GetName(), g)
			}
		}
	}
}

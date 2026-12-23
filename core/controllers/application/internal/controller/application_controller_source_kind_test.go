// application_controller_source_kind_test.go: the fan-out path translates the
// Blueprint's own word for its chart source (the CRD's HelmChart) into the Flux
// kind, as the per-region path does.
package controller

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// reconcileFanoutWithSource installs a card with the given manifests.source on
// one declared target and returns the releases and the Application afterwards.
func reconcileFanoutWithSource(t *testing.T, source map[string]interface{}) ([]unstructured.Unstructured, *unstructured.Unstructured) {
	t.Helper()
	bp := makeBlueprintNoTopology("bp-shop", "1.0.0", "primary+standby")
	if err := unstructured.SetNestedMap(bp.Object, source, "spec", "manifests", "source"); err != nil {
		t.Fatalf("set manifests.source: %v", err)
	}
	app := makeAppWithTargets("acme", "shop", "acme-prod", "bp-shop", "1.0.0", "singleton",
		[]string{"hetzner-fsn-rtz-prod"},
		[]map[string]interface{}{
			{"region": "fsn", "cluster": "mgmt-A", "vcluster": "mgmt", "role": "Primary"},
		})
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, makeMultiRegionEnv("acme-prod", "acme", "prod"), makeOrg("acme"), bp)
	reconcileAndApplyAll(t, r, fg, "acme", "shop")

	list, err := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace("acme").
		List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list HelmReleases: %v", err)
	}
	return list.Items, readApp(t, r, "acme", "shop")
}

func TestReconcile_Fanout_TranslatesTheSourceKind(t *testing.T) {
	for name, tc := range map[string]struct {
		source             map[string]interface{}
		wantKind, wantName string
	}{
		"HelmChart with its own repository": {
			map[string]interface{}{"kind": "HelmChart", "ref": "my-charts"}, "HelmRepository", "my-charts"},
		"HelmChart from the catalog": {
			map[string]interface{}{"kind": "HelmChart"}, "HelmRepository", "openova-catalog"},
		"Kustomize": {
			map[string]interface{}{"kind": "Kustomize", "ref": "my-repo"}, "GitRepository", "my-repo"},
		"no source": {
			map[string]interface{}{}, "HelmRepository", "openova-catalog"},
	} {
		t.Run(name, func(t *testing.T) {
			hrs, app := reconcileFanoutWithSource(t, tc.source)
			if len(hrs) != 1 {
				_, reason, msg := readPhaseAndReason(t, app)
				t.Fatalf("want 1 HelmRelease, got %d (reason=%q msg=%q)", len(hrs), reason, msg)
			}
			ref, _, err := unstructured.NestedStringMap(hrs[0].Object, "spec", "chart", "spec", "sourceRef")
			if err != nil {
				t.Fatalf("sourceRef: %v", err)
			}
			if ref["kind"] != tc.wantKind || ref["name"] != tc.wantName {
				t.Errorf("sourceRef = %s/%s, want %s/%s", ref["kind"], ref["name"], tc.wantKind, tc.wantName)
			}
		})
	}
}

func TestReconcile_Fanout_RefusesASourceFluxWouldRefuse(t *testing.T) {
	for name, tc := range map[string]struct {
		source map[string]interface{}
		want   string
	}{
		"OAM":           {map[string]interface{}{"kind": "OAM", "ref": "my-charts"}, "not supported yet"},
		"chart address": {map[string]interface{}{"kind": "HelmChart", "ref": "oci://registry.example/charts/shop:1.0.0"}, "is not the name of a HelmRepository"},
	} {
		t.Run(name, func(t *testing.T) {
			hrs, app := reconcileFanoutWithSource(t, tc.source)
			if len(hrs) != 0 {
				t.Errorf("rendered %d HelmReleases Flux refuses", len(hrs))
			}
			_, reason, msg := readPhaseAndReason(t, app)
			if reason != ReasonRenderError || !strings.Contains(msg, tc.want) {
				t.Errorf("reason=%q msg=%q, want %s with %q", reason, msg, ReasonRenderError, tc.want)
			}
		})
	}
}

package controller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/projectmark"
)

// TestReconcile_AReleaseOfAProjectTakesOverNothing: an agent may give an
// Application of its project the name of an object that somebody else made in
// the namespace. helm-controller lets a release take over such an object
// unless spec.install and spec.upgrade say disableTakeOwnership, so every
// release of a marked Application says so, on the topology fan-out and on the
// path of a Blueprint without a topology. Every other release stays as it was:
// repairs of the platform's own charts rest on the take-over.
func TestReconcile_AReleaseOfAProjectTakesOverNothing(t *testing.T) {
	for name, bp := range map[string]*unstructured.Unstructured{
		"with a topology":    makeBlueprintWithActiveHotStandbyTopology("bp-grafana", "1.0.6", "mgmt", []string{"mgmt-A", "mgmt-B"}),
		"without a topology": makeBlueprint("bp-grafana", "1.0.6", nil, []string{"active-hotstandby"}),
	} {
		for _, labels := range []map[string]string{nil, {projectmark.Label: "shop"}} {
			app := makeApp("acme", "obs", "acme-prod", "bp-grafana", "1.0.6", "active-hotstandby",
				[]string{"hetzner-fsn-rtz-prod", "hetzner-nbg-rtz-prod"}, nil)
			app.SetLabels(labels)
			fg := newFakeGitea()
			fg.orgsExist["acme"] = true
			r := newReconciler(t, fg, app, makeMultiRegionEnv("acme-prod", "acme", "prod"), makeOrg("acme"), bp)
			reconcileAndApplyAll(t, r, fg, "acme", "obs")
			releases, err := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace("acme").List(context.Background(), metav1.ListOptions{})
			if err != nil || len(releases.Items) == 0 {
				t.Fatalf("%s: %d releases, %v; want at least one", name, len(releases.Items), err)
			}
			for _, hr := range releases.Items {
				for _, action := range []string{"install", "upgrade"} {
					if off, _, _ := unstructured.NestedBool(hr.Object, "spec", action, "disableTakeOwnership"); off != (labels != nil) {
						t.Errorf("%s, labels %v: %s spec.%s.disableTakeOwnership is %v", name, labels, hr.GetName(), action, off)
					}
				}
			}
		}
	}
}

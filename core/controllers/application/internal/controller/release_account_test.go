package controller

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
)

// Every release of an Organization names the release account, in every region
// it is placed in and on both render paths, and the account is in the same
// folder. Before, no release named an account and ran with the rights of the
// release engine.
func TestReconcile_EveryReleaseRunsAsTheAccountOfItsNamespace(t *testing.T) {
	for _, sc := range orgScenarios {
		t.Run(sc.name, func(t *testing.T) {
			_, fg, apps := reconcileFunnel(t, sc, "acme")
			for _, region := range sc.regions {
				account := topo.ReleaseAccountPath(region, "acme")
				if _, ok := fg.get("acme", "catalyst-tenant", "main", account); !ok {
					t.Errorf("region %s: no %s", region, account)
				}
				releases := 0
				for _, app := range apps {
					for _, o := range regionFileObjs(t, fg, "acme", region, app) {
						if o.GetKind() != "HelmRelease" {
							continue
						}
						releases++
						if got, _, _ := unstructured.NestedString(o.Object, "spec", "serviceAccountName"); got != topo.ReleaseAccountName {
							t.Errorf("region %s: release %s names the account %q", region, o.GetName(), got)
						}
						if create, _, _ := unstructured.NestedBool(o.Object, "spec", "install", "createNamespace"); create {
							t.Errorf("region %s: release %s creates a namespace, its account may not", region, o.GetName())
						}
					}
				}
				if releases == 0 {
					t.Errorf("region %s: no release", region)
				}
			}
			// The account is committed before the first release that needs it.
			for _, c := range fg.commits {
				for _, f := range c.Files {
					if strings.Contains(f.Path, "/_release-account-") {
						return
					}
					if strings.Contains(f.Path, "/apps/") {
						t.Fatalf("%s was committed before the release account", f.Path)
					}
				}
			}
		})
	}
}

// The account outlives an Application: another release of the namespace, and
// the uninstall itself, still need it.
func TestReconcile_ReleaseAccountOutlivesAnApplication(t *testing.T) {
	r, fg := unnamedWorld(t, map[string]interface{}{"replicas": int64(1)})
	ctx := context.Background()
	reconcileFromCluster(t, r, "acme", "web")
	app := readApp(t, r, "acme", "web")
	now := metav1.Now()
	app.SetDeletionTimestamp(&now)
	if err := r.Reconcile(ctx, app); err != nil {
		t.Fatal(err)
	}
	if objs := regionFileObjs(t, fg, "acme", testRegionA, "web"); objs != nil {
		t.Error("the Application's file is still there")
	}
	if _, ok := fg.get("acme", "catalyst-tenant", "main", topo.ReleaseAccountPath(testRegionA, "acme")); !ok {
		t.Error("the release account went with the Application")
	}
}

func unnamedWorld(t *testing.T, params map[string]interface{}) (*Reconciler, *fakeGitea) {
	t.Helper()
	bp := makeBlueprint("bp-web", "0.1.0", map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"replicas": map[string]interface{}{"type": "integer"},
			"image":    map[string]interface{}{"type": "object", "properties": map[string]interface{}{"tag": map[string]interface{}{"type": "string"}}},
		},
	}, []string{"single-region"})
	app := makeApp("acme", "web", "acme-prod", "bp-web", "0.1.0", "single-region", []string{testRegionA}, params)
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	return newReconciler(t, fg, app, makeEnv("acme-prod", "acme", "prod"), makeOrg("acme"), bp), fg
}

func setParameters(t *testing.T, r *Reconciler, params map[string]interface{}) {
	t.Helper()
	app := readApp(t, r, "acme", "web")
	if err := unstructured.SetNestedMap(app.Object, params, "spec", "parameters"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Dynamic.Resource(ApplicationGVR).Namespace("acme").Update(context.Background(), app, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// A parameter the Blueprint does not name reaches no chart: the Application
// says which one in words, and nothing is committed.
func TestReconcile_RefusesAParameterTheBlueprintDoesNotName(t *testing.T) {
	r, fg := unnamedWorld(t, map[string]interface{}{
		"replicas": int64(1),
		"image":    map[string]interface{}{"tag": "1", "registry": "elsewhere"},
	})
	reconcileFromCluster(t, r, "acme", "web")
	phase, reason, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web"))
	if phase != PhaseFailed || reason != ReasonInvalid || !strings.Contains(msg, `no parameter named "image.registry"`) {
		t.Errorf("phase=%q reason=%q message=%q", phase, reason, msg)
	}
	if len(fg.commits) != 0 {
		t.Errorf("%d commits were made", len(fg.commits))
	}
}

// An Application installed before parameters were judged keeps running: a value
// that its committed release already holds stays, and the status names it. A
// new name and a changed value are refused, and the release stays as it is.
func TestReconcile_StandingUnnamedParameterStaysAndIsNamed(t *testing.T) {
	older := map[string]interface{}{"replicas": int64(1), "extra": map[string]interface{}{"n": int64(2), "list": []interface{}{"a"}}}
	r, fg := unnamedWorld(t, map[string]interface{}{"replicas": int64(1)})
	// The file as the controller of before wrote it, without a judgement.
	file := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": "web", "namespace": "acme"},
		"spec": map[string]interface{}{"values": map[string]interface{}{
			"replicas": int64(1), "openova": map[string]interface{}{},
			"extra": map[string]interface{}{"n": int64(2), "list": []interface{}{"a"}, "added": true},
		}},
	}}
	data, err := file.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fg.PutFile(context.Background(), "acme", "catalyst-tenant", "main", topo.RegionAppPath(testRegionA, "web"), data, ""); err != nil {
		t.Fatal(err)
	}
	setParameters(t, r, older)
	platformWrites(t, r) // what stood, recorded by the platform's API
	reconcileFromCluster(t, r, "acme", "web")
	reconcileFromCluster(t, r, "acme", "web") // from its own file now

	phase, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web"))
	if phase == PhaseFailed || !strings.Contains(msg, "does not name the parameters extra") {
		t.Fatalf("phase=%q message=%q", phase, msg)
	}
	release := func() *unstructured.Unstructured {
		for _, o := range regionFileObjs(t, fg, "acme", testRegionA, "web") {
			if o.GetKind() == "HelmRelease" {
				return o
			}
		}
		t.Fatal("no release")
		return nil
	}
	if account, _, _ := unstructured.NestedString(release().Object, "spec", "serviceAccountName"); account != topo.ReleaseAccountName {
		t.Errorf("the standing release got the account %q", account)
	}
	commits := len(fg.commits)
	for name, params := range map[string]map[string]interface{}{
		"changed": {"replicas": int64(1), "extra": map[string]interface{}{"n": int64(3), "list": []interface{}{"a"}}},
		"new":     {"replicas": int64(1), "extra": older["extra"], "more": true},
	} {
		setParameters(t, r, params)
		reconcileFromCluster(t, r, "acme", "web")
		if phase, reason, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase != PhaseFailed || reason != ReasonInvalid {
			t.Errorf("%s: phase=%q reason=%q message=%q", name, phase, reason, msg)
		}
	}
	if len(fg.commits) != commits {
		t.Error("a refused parameter changed the committed release")
	}
	if n, _, _ := unstructured.NestedFieldNoCopy(release().Object, "spec", "values", "extra", "n"); n != int64(2) {
		t.Errorf("extra.n = %v", n)
	}
	// Leaving the name out is how the owner settles it.
	setParameters(t, r, map[string]interface{}{"replicas": int64(1)})
	reconcileFromCluster(t, r, "acme", "web")
	if phase, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase == PhaseFailed || strings.Contains(msg, "does not name") {
		t.Errorf("phase=%q message=%q", phase, msg)
	}
}

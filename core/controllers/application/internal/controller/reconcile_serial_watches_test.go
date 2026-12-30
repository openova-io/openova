package controller

import (
	"context"
	"log/slog"
	"sort"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// watchFixture is the informer cache the mappers read: Applications of two
// Organizations, with the same Application name in two namespaces.
func watchFixture(t *testing.T) mappers {
	t.Helper()
	app := func(ns, name, env, bp string) *unstructured.Unstructured {
		return makeApp(ns, name, env, bp, "1.0.0", "single-region", []string{testRegionA}, nil)
	}
	objs := []client.Object{
		app("acme", "obs", "acme-prod", "bp-grafana"),
		app("acme", "site", "acme-dev", "bp-wordpress"),
		app("beta", "obs", "beta-prod", "bp-grafana"),
		app("beta", "shop", "beta-prod", "bp-wordpress"),
		makeEnv("acme-prod", "acme", "prod"),
		makeEnv("acme-dev", "acme", "dev"),
		makeEnv("beta-prod", "beta", "prod"),
		makeBootstrapOwnedApp("catalyst", "shared-pg", "bp-postgres-shared", "flux-system"),
		makeBootstrapOwnedApp("catalyst", "spine-harbor", "bp-harbor", ""),
	}
	// An Application that is NOT bootstrap-owned but carries a
	// spec.helmRelease: its pass never reads that release.
	notOwned := app("acme", "decoy", "acme-prod", "bp-postgres")
	notOwned.Object["spec"].(map[string]interface{})["helmRelease"] = map[string]interface{}{"name": "bp-postgres-shared", "namespace": "flux-system"}
	objs = append(objs, notOwned)

	b := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(objs...)
	for _, ix := range fieldIndexes() {
		b = b.WithIndex(newObject(ix.kind), ix.field, ix.extract)
	}
	return mappers{c: b.Build(), log: slog.Default()}
}

func hrObject(ns, name string, labels map[string]string) *unstructured.Unstructured {
	hr := newObject(helmReleaseGVK)
	hr.SetNamespace(ns)
	hr.SetName(name)
	hr.SetLabels(labels)
	return hr
}

func parentObject(kindGVK, name string) *unstructured.Unstructured {
	var o *unstructured.Unstructured
	switch kindGVK {
	case "Environment":
		o = newObject(environmentGVK)
	case "Organization":
		o = newObject(organizationGVK)
	default:
		o = newObject(blueprintGVK)
	}
	o.SetName(name)
	return o
}

// TestWatches_EveryMapperThroughTheRegisteredTable runs each mapper the
// controller registers, taken from the same table SetupWithManager reads,
// on objects where a mapper that read the wrong field would answer
// differently.
func TestWatches_EveryMapperThroughTheRegisteredTable(t *testing.T) {
	m := watchFixture(t)
	owned := func(name, ns string) map[string]string {
		return map[string]string{regionfile.ApplicationLabel: name, regionfile.ApplicationNamespaceLabel: ns}
	}
	cases := []struct {
		name string
		kind string
		obj  client.Object
		want []string
	}{
		// A release maps to exactly the Application its labels name: the
		// same name in another namespace or Organization is not mapped, and
		// the release's own namespace and name say nothing.
		{"release with owner labels", "HelmRelease", hrObject("acme", "obs-mgmt-a", owned("obs", "acme")), []string{"acme/obs"}},
		{"release in another namespace than its Application", "HelmRelease", hrObject("tenant-host", "obs", owned("obs", "beta")), []string{"beta/obs"}},
		{"release without owner labels, named like an Application", "HelmRelease", hrObject("acme", "obs", nil), nil},
		{"release with only the name label", "HelmRelease", hrObject("acme", "obs", map[string]string{regionfile.ApplicationLabel: "obs"}), nil},
		// A bootstrap-kit slot release carries no labels: it maps to the
		// bootstrap-owned Application that declares it, and to no other.
		{"slot release declared by a bootstrap-owned Application", "HelmRelease", hrObject("flux-system", "bp-postgres-shared", nil), []string{"catalyst/shared-pg"}},
		{"slot release in the default namespace of the declaration", "HelmRelease", hrObject("flux-system", "bp-harbor", nil), []string{"catalyst/spine-harbor"}},
		{"slot release of the same name in another namespace", "HelmRelease", hrObject("catalyst", "bp-postgres-shared", nil), nil},
		{"Environment", "Environment", parentObject("Environment", "acme-prod"), []string{"acme/decoy", "acme/obs"}},
		{"Environment no Application names", "Environment", parentObject("Environment", "acme-test"), nil},
		{"Organization", "Organization", parentObject("Organization", "acme"), []string{"acme/decoy", "acme/obs", "acme/site"}},
		{"Organization of other Environments", "Organization", parentObject("Organization", "beta"), []string{"beta/obs", "beta/shop"}},
		{"Blueprint", "Blueprint", parentObject("Blueprint", "bp-wordpress"), []string{"acme/site", "beta/shop"}},
		{"Blueprint no Application names", "Blueprint", parentObject("Blueprint", "bp-unused"), nil},
	}
	byKind := map[string]watched{}
	for _, w := range m.watches() {
		byKind[w.kind.Kind] = w
	}
	if len(byKind) != 4 || len(m.watches()) != 4 {
		t.Fatalf("registered watches = %v, want HelmRelease, Environment, Organization, Blueprint once each", byKind)
	}
	ran := map[string]bool{}
	for _, c := range cases {
		w, ok := byKind[c.kind]
		if !ok {
			t.Fatalf("%s: no watch registered for %s", c.name, c.kind)
		}
		if w.kind != c.obj.GetObjectKind().GroupVersionKind() {
			t.Fatalf("%s: watch of %v given an object of %v", c.name, w.kind, c.obj.GetObjectKind().GroupVersionKind())
		}
		ran[c.kind] = true
		var got []string
		for _, r := range w.mapFn(context.Background(), c.obj) {
			got = append(got, r.Namespace+"/"+r.Name)
		}
		sort.Strings(got)
		if len(got) != len(c.want) {
			t.Errorf("%s: mapped to %v, want %v", c.name, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: mapped to %v, want %v", c.name, got, c.want)
				break
			}
		}
	}
	for kind := range byKind {
		if !ran[kind] {
			t.Errorf("the mapper of %s is registered and no case runs it", kind)
		}
	}
}

func answerHR(status, reason, message string, observed, generation int64) *unstructured.Unstructured {
	hr := hrObject("acme", "site", nil)
	hr.SetGeneration(generation)
	hr.Object["status"] = map[string]interface{}{
		"observedGeneration":    observed,
		"lastAttemptedRevision": "1.0.0",
		"conditions": []interface{}{map[string]interface{}{
			"type": "Ready", "status": status, "reason": reason, "message": message,
		}},
	}
	return hr
}

// TestWatches_Predicates: a change that changes no answer of a pass starts
// no pass.
func TestWatches_Predicates(t *testing.T) {
	m := watchFixture(t)
	preds := map[string]watched{}
	for _, w := range m.watches() {
		preds[w.kind.Kind] = w
	}
	base := answerHR("True", "InstallSucceeded", "ok", 1, 1)
	statusOnly := base.DeepCopy()
	_ = unstructured.SetNestedField(statusOnly.Object, "1.0.1", "status", "lastAttemptedRevision")
	_ = unstructured.SetNestedField(statusOnly.Object, "2026-12-05T00:00:00Z", "status", "lastHandledReconcileAt")

	appBase := makeApp("acme", "site", "acme-prod", "bp-wp", "1.0.0", "single-region", []string{testRegionA}, nil)
	appStatus := appBase.DeepCopy()
	appStatus.Object["status"] = map[string]interface{}{"phase": "Ready"}
	appStatus.SetResourceVersion("42")
	appSpec := appBase.DeepCopy()
	appSpec.Object["spec"].(map[string]interface{})["parameters"] = map[string]interface{}{"replicas": int64(2)}
	appSpec.SetGeneration(2)
	appDeleting := appBase.DeepCopy()
	now := metav1.Now()
	appDeleting.SetDeletionTimestamp(&now)
	appFinalizer := appBase.DeepCopy()
	appFinalizer.SetFinalizers([]string{FinalizerName})

	envBase := makeEnv("acme-prod", "acme", "prod")
	envStatus := envBase.DeepCopy()
	envStatus.Object["status"] = map[string]interface{}{"phase": "Ready"}
	envSpec := envBase.DeepCopy()
	envSpec.Object["spec"].(map[string]interface{})["envType"] = "staging"
	envSpec.SetGeneration(2)

	cases := []struct {
		name     string
		kind     string
		old, new client.Object
		want     bool
	}{
		{"release: status change that changes no answer", "HelmRelease", base, statusOnly, false},
		{"release: Ready flips", "HelmRelease", base, answerHR("False", "InstallSucceeded", "ok", 1, 1), true},
		{"release: Ready reason changes", "HelmRelease", base, answerHR("True", "UpgradeSucceeded", "ok", 1, 1), true},
		{"release: Ready message changes", "HelmRelease", base, answerHR("True", "InstallSucceeded", "upgraded", 1, 1), true},
		{"release: observedGeneration moves", "HelmRelease", base, answerHR("True", "InstallSucceeded", "ok", 2, 1), true},
		{"release: generation moves", "HelmRelease", base, answerHR("True", "InstallSucceeded", "ok", 1, 2), true},
		{"Application: its own status write", "Application", appBase, appStatus, false},
		{"Application: spec change", "Application", appBase, appSpec, true},
		{"Application: deletion starts", "Application", appBase, appDeleting, true},
		{"Application: finalizer added", "Application", appBase, appFinalizer, true},
		{"Environment: status only", "Environment", envBase, envStatus, false},
		{"Environment: spec change", "Environment", envBase, envSpec, true},
	}
	for _, c := range cases {
		var got bool
		e := event.UpdateEvent{ObjectOld: c.old, ObjectNew: c.new}
		if c.kind == "Application" {
			got = applicationChanged().Update(e)
		} else {
			got = preds[c.kind].pred.Update(e)
		}
		if got != c.want {
			t.Errorf("%s: update passes = %v, want %v", c.name, got, c.want)
		}
	}
	for kind, w := range preds {
		if !w.pred.Create(event.CreateEvent{Object: base}) || !w.pred.Delete(event.DeleteEvent{Object: base}) {
			t.Errorf("%s: a create or a delete does not pass", kind)
		}
	}
	if !applicationChanged().Create(event.CreateEvent{Object: appBase}) || !applicationChanged().Delete(event.DeleteEvent{Object: appBase}) {
		t.Error("Application: a create or a delete does not pass")
	}
}

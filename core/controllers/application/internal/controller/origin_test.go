package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

const testPlatformNamespace = "catalyst-system"

// recordOf is the record the platform's API keeps of an Application it wrote
// as it is.
func recordOf(app *unstructured.Unstructured) *unstructured.Unstructured {
	blueprint, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "name")
	parameters, _, _ := unstructured.NestedMap(app.Object, "spec", "parameters")
	data := map[string]interface{}{validate.BlueprintDigest(blueprint): "2027-01-01T00:00:00Z"}
	for _, leaf := range validate.Leaves(blueprint, parameters) {
		data[leaf.Digest] = "2027-01-01T00:00:00Z"
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": validate.RecordName(app.GetNamespace(), app.GetName()), "namespace": testPlatformNamespace},
		"data":     data,
	}}
}

// standingRecordOf says that the platform recorded what stood in namespace.
func standingRecordOf(namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": validate.StandingRecordName(namespace), "namespace": testPlatformNamespace},
	}}
}

// gatewayBlueprint names title and no gateway; the platform's list for the
// Blueprint wordpress-tenant gives gateway.host and orgDomain.
func gatewayBlueprint(visibility string) *unstructured.Unstructured {
	bp := makeBlueprint("bp-wordpress-tenant", "0.1.0", map[string]interface{}{
		"type":       "object",
		"properties": map[string]interface{}{"title": map[string]interface{}{"type": "string"}},
	}, []string{"single-region"})
	_ = unstructured.SetNestedField(bp.Object, visibility, "spec", "visibility")
	_ = unstructured.SetNestedField(bp.Object, "bp-wordpress-tenant", "spec", "manifests", "chart")
	return bp
}

// originWorld is the Organization acme with the Application web as a commit in
// its repository leaves it: nothing says that the platform wrote it.
func originWorld(t *testing.T, visibility string, params map[string]interface{}, more ...*unstructured.Unstructured) (*Reconciler, *fakeGitea) {
	t.Helper()
	app := makeApp("acme", "web", "acme-prod", "bp-wordpress-tenant", "0.1.0", "single-region", []string{testRegionA}, params)
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, append([]*unstructured.Unstructured{app, makeEnv("acme-prod", "acme", "prod"), makeOrg("acme"), gatewayBlueprint(visibility)}, more...)...)
	dropRecord(t, r)
	return r, fg
}

func dropRecord(t *testing.T, r *Reconciler) {
	t.Helper()
	dropConfigMap(t, r, validate.RecordName("acme", "web"))
}

func dropConfigMap(t *testing.T, r *Reconciler, name string) {
	t.Helper()
	if err := r.Dynamic.Resource(configMapGVR).Namespace(testPlatformNamespace).Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}

// platformWrites plays the platform's API: it records what web holds now.
func platformWrites(t *testing.T, r *Reconciler) {
	t.Helper()
	dropRecord(t, r)
	createConfigMap(t, r, recordOf(readApp(t, r, "acme", "web")))
}

func createConfigMap(t *testing.T, r *Reconciler, cm *unstructured.Unstructured) {
	t.Helper()
	if _, err := r.Dynamic.Resource(configMapGVR).Namespace(testPlatformNamespace).Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func wantRefused(t *testing.T, r *Reconciler, reason, words string) {
	t.Helper()
	reconcileFromCluster(t, r, "acme", "web")
	if phase, got, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase != PhaseFailed || got != reason || !strings.Contains(msg, words) {
		t.Errorf("phase=%q reason=%q message=%q, want %s with %q", phase, got, msg, reason, words)
	}
}

func wantTaken(t *testing.T, r *Reconciler, fg *fakeGitea) {
	t.Helper()
	reconcileFromCluster(t, r, "acme", "web")
	if phase, reason, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase == PhaseFailed {
		t.Fatalf("phase=%q reason=%q message=%q", phase, reason, msg)
	}
	if regionFileObjs(t, fg, "acme", testRegionA, "web") == nil {
		t.Error("no release was committed")
	}
}

// From Git: a listed Blueprint with parameters it names is taken.
func TestOrigin_GitWithAListedBlueprintIsTaken(t *testing.T) {
	r, fg := originWorld(t, validate.VisibilityListed, map[string]interface{}{"title": "mine"})
	wantTaken(t, r, fg)
}

// From Git: a Blueprint that is not listed stops with a reason on the status,
// and nothing is committed.
func TestOrigin_GitWithAnUnlistedBlueprintStops(t *testing.T) {
	for _, visibility := range []string{"unlisted", "private", ""} {
		r, fg := originWorld(t, visibility, map[string]interface{}{"title": "mine"})
		wantRefused(t, r, ReasonBlueprintNotOffered, "the Blueprint bp-wordpress-tenant is not offered to Organizations")
		if len(fg.commits) != 0 {
			t.Errorf("visibility %q: %d commits were made", visibility, len(fg.commits))
		}
	}
}

// From the console: the sovereign-admin installs a Blueprint that is not
// listed, and the API records it.
func TestOrigin_UnlistedBlueprintFromTheConsoleIsTaken(t *testing.T) {
	r, fg := originWorld(t, "unlisted", map[string]interface{}{"title": "mine"})
	platformWrites(t, r)
	wantTaken(t, r, fg)
}

// A name of the platform's list counts when the platform wrote it: the same
// value is refused without the record and taken with it, and a later change of
// it in Git is refused while the release stays as it was.
func TestOrigin_PlatformParameterCountsOnlyWhenThePlatformWroteIt(t *testing.T) {
	platform := func(host string) map[string]interface{} {
		return map[string]interface{}{"title": "mine", "gateway": map[string]interface{}{"host": host},
			"bindings": []interface{}{map[string]interface{}{"provider": "db"}}}
	}
	r, fg := originWorld(t, validate.VisibilityListed, platform("web.acme.example"))
	wantRefused(t, r, ReasonPlatformParameter, "the parameters bindings[0], gateway.host")
	if len(fg.commits) != 0 {
		t.Fatalf("%d commits were made", len(fg.commits))
	}
	platformWrites(t, r)
	wantTaken(t, r, fg)

	commits := len(fg.commits)
	setParameters(t, r, platform("other.example"))
	wantRefused(t, r, ReasonPlatformParameter, "the parameters gateway.host of")
	two := platform("web.acme.example")
	two["bindings"] = append(two["bindings"].([]interface{}), map[string]interface{}{"provider": "another"})
	setParameters(t, r, two)
	wantRefused(t, r, ReasonPlatformParameter, "the parameters bindings[1] of")
	if len(fg.commits) != commits {
		t.Error("a refused value changed the committed release")
	}
	// A change of what the Blueprint names is the owner's.
	mine := platform("web.acme.example")
	mine["title"] = "new"
	setParameters(t, r, mine)
	wantTaken(t, r, fg)
}

// An installation that gets the rule keeps every Application it runs: one of a
// Blueprint that is not listed and with the platform's names, recorded as
// standing, goes on and takes a change of its own parameters. What was not
// recorded is refused.
func TestOrigin_StandingApplicationGoesOn(t *testing.T) {
	params := map[string]interface{}{"title": "mine", "gateway": map[string]interface{}{"host": "web.acme.example", "parentRef": map[string]interface{}{}},
		"bindings": []interface{}{map[string]interface{}{"provider": "db"}}}
	r, fg := originWorld(t, "unlisted", params)
	platformWrites(t, r)
	wantTaken(t, r, fg)

	params["title"] = "new"
	setParameters(t, r, params)
	wantTaken(t, r, fg)
	for _, o := range regionFileObjs(t, fg, "acme", testRegionA, "web") {
		if title, ok, _ := unstructured.NestedString(o.Object, "spec", "values", "title"); ok && title != "new" {
			t.Errorf("the change of a parameter the Blueprint names did not reach the release: %q", title)
		}
	}
	params["gateway"] = map[string]interface{}{"host": "other.example"}
	setParameters(t, r, params)
	wantRefused(t, r, ReasonPlatformParameter, "gateway.host")

	// A standing Application of one Blueprint says nothing about another.
	other := gatewayBlueprint("unlisted")
	other.SetName("bp-other")
	_ = unstructured.SetNestedField(other.Object, "bp-other", "spec", "manifests", "chart")
	ctx := context.Background()
	if _, err := r.Dynamic.Resource(BlueprintGVR).Create(ctx, other, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	app := readApp(t, r, "acme", "web")
	_ = unstructured.SetNestedField(app.Object, "bp-other", "spec", "blueprintRef", "name")
	_ = unstructured.SetNestedMap(app.Object, map[string]interface{}{"title": "new"}, "spec", "parameters")
	if _, err := r.Dynamic.Resource(ApplicationGVR).Namespace("acme").Update(ctx, app, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, r, ReasonBlueprintNotOffered, "the Blueprint bp-other")
}

// A release file in the Organization's repository proves nothing, also when it
// is the one this controller renders.
func TestOrigin_ACommittedReleaseIsNoProof(t *testing.T) {
	for reason, c := range map[string]struct {
		visibility string
		params     map[string]interface{}
	}{
		ReasonBlueprintNotOffered: {"unlisted", map[string]interface{}{"title": "mine"}},
		ReasonPlatformParameter:   {validate.VisibilityListed, map[string]interface{}{"gateway": map[string]interface{}{"host": "other.example"}}},
	} {
		r, fg := originWorld(t, c.visibility, c.params)
		platformWrites(t, r)
		wantTaken(t, r, fg) // the file stands as the controller writes it
		dropRecord(t, r)
		commits := len(fg.commits)
		wantRefused(t, r, reason, "bp-wordpress-tenant")
		// The way out named is one that works: a value saved again in the
		// console stays what the file held already and is not recorded.
		if _, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); !strings.Contains(msg, "give a value that was changed the one it had before") && !strings.Contains(msg, "remove this Application and ask the sovereign-admin") {
			t.Errorf("%s: the way out is %q", reason, msg)
		}
		if len(fg.commits) != commits {
			t.Errorf("%s: a refused Application was committed", reason)
		}
	}
}

// change gives web new parameters as a commit does: a new generation.
func change(t *testing.T, r *Reconciler, params map[string]interface{}) {
	t.Helper()
	app := readApp(t, r, "acme", "web")
	app.SetGeneration(app.GetGeneration() + 1)
	_ = unstructured.SetNestedMap(app.Object, params, "spec", "parameters")
	if _, err := r.Dynamic.Resource(ApplicationGVR).Namespace("acme").Update(context.Background(), app, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// Until the platform has recorded what stands in an Organization nothing there
// is refused: an Application that stands as the controller delivered it goes
// on, and a change, or an Application nobody delivered, waits with its reason,
// writes nothing and goes on once the record is there.
func TestOrigin_BeforeThePlatformRecordedWhatStands(t *testing.T) {
	params := map[string]interface{}{"title": "mine", "gateway": map[string]interface{}{"host": "web.acme.example"}}
	r, fg := originWorld(t, "unlisted", params)
	platformWrites(t, r)
	wantTaken(t, r, fg)
	dropRecord(t, r)
	dropConfigMap(t, r, validate.StandingRecordName("acme"))
	commits := len(fg.commits)
	waits := func(step string) {
		t.Helper()
		reconcileFromCluster(t, r, "acme", "web")
		if phase, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase != PhaseDegraded || !strings.Contains(msg, "has not recorded yet what stands in the Organization acme") {
			t.Errorf("%s: phase=%q message=%q, want it to wait", step, phase, msg)
		}
		if len(fg.commits) != commits {
			t.Errorf("%s: %d commits while it waits", step, len(fg.commits)-commits)
		}
	}
	wantTaken(t, r, fg)
	if phase, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase == PhaseDegraded {
		t.Errorf("an unchanged standing Application does not go on: %s", msg)
	}
	params["title"] = "new"
	change(t, r, params)
	waits("a change")
	waits("the next pass")
	platformWrites(t, r) // half-done: the record without the word that all are there
	wantTaken(t, r, fg)
	if phase, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase == PhaseDegraded {
		t.Errorf("a recorded Application waits: %s", msg)
	}

	r, fg = originWorld(t, "unlisted", params)
	dropConfigMap(t, r, validate.StandingRecordName("acme"))
	commits = 0
	waits("an Application nobody delivered")
}

// An Application whose namespace is one Organization's may not use another's
// Environment: its release would be committed for the other one. A namespace
// that is no Organization's is the platform's own and is not judged.
func TestOrigin_EnvironmentOfAnotherOrganization(t *testing.T) {
	r, fg := originWorld(t, validate.VisibilityListed, map[string]interface{}{"title": "mine"}, makeOrg("other"), makeEnv("other-prod", "other", "prod"))
	fg.orgsExist["other"] = true
	app := readApp(t, r, "acme", "web")
	_ = unstructured.SetNestedField(app.Object, "other-prod", "spec", "environmentRef")
	if _, err := r.Dynamic.Resource(ApplicationGVR).Namespace("acme").Update(context.Background(), app, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, r, ReasonForeignEnvironment, "lies in the Organization acme and names an Environment of the Organization other")
	if len(fg.commits) != 0 {
		t.Errorf("%d commits were made", len(fg.commits))
	}

	spine := makeApp("catalyst", "spine", "acme-prod", "bp-wordpress-tenant", "0.1.0", "single-region", []string{testRegionA}, map[string]interface{}{"gateway": map[string]interface{}{"host": "x"}})
	r = newReconciler(t, fg, spine, makeEnv("acme-prod", "acme", "prod"), makeOrg("acme"), gatewayBlueprint("unlisted"))
	if err := r.Dynamic.Resource(configMapGVR).Namespace(testPlatformNamespace).Delete(context.Background(), validate.RecordName("catalyst", "spine"), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcileFromCluster(t, r, "catalyst", "spine")
	if phase, _, msg := readPhaseAndReason(t, readApp(t, r, "catalyst", "spine")); phase == PhaseFailed {
		t.Errorf("the platform's own Application was refused: %s", msg)
	}
}

// A record that cannot be read refuses for now and writes nothing: the pass is
// repeated. So is the one of a controller that does not know where the records
// lie.
func TestOrigin_UnreadableRecord(t *testing.T) {
	r, fg := originWorld(t, "unlisted", map[string]interface{}{"title": "mine"})
	platformWrites(t, r)
	broken := true
	r.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return broken, nil, apierrors.NewForbidden(corev1.Resource("configmaps"), "x", nil)
	})
	reconcileFromCluster(t, r, "acme", "web")
	if phase, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase != PhaseDegraded || !strings.Contains(msg, "read the record") {
		t.Errorf("phase=%q message=%q", phase, msg)
	}
	if len(fg.commits) != 0 {
		t.Errorf("%d commits were made", len(fg.commits))
	}
	broken = false
	r.Cfg.PlatformNamespace = ""
	reconcileFromCluster(t, r, "acme", "web")
	if phase, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase != PhaseDegraded || len(fg.commits) != 0 {
		t.Errorf("without the platform's namespace: phase=%q message=%q, %d commits", phase, msg, len(fg.commits))
	}
}

// From an order: the platform's API writes the Application of a customer's
// order with the host it gave the Organization, and records it. That one is
// taken and its release runs as the account of the namespace; a file in Git
// that copies it under another name, host included, is refused.
func TestOrigin_AnOrdersApplicationIsTakenAndItsCopyInGitIsNot(t *testing.T) {
	bp := loadBlueprintFile(t, funnelBlueprintFiles["wordpress-tenant"])
	ordered := funnelApplication("acme", "web", bp, []string{testRegionA})
	copied := funnelApplication("acme", "copy", bp, []string{testRegionA})
	for _, app := range []*unstructured.Unstructured{ordered, copied} {
		if err := unstructured.SetNestedField(app.Object, "web.acme.omani.homes", "spec", "parameters", "gateway", "host"); err != nil {
			t.Fatal(err)
		}
	}
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, makeEnv("acme-prod", "acme", "prod"), makeOrg("acme"), bp, ordered, copied)
	if err := r.Dynamic.Resource(configMapGVR).Namespace(testPlatformNamespace).Delete(context.Background(), validate.RecordName("acme", "copy"), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	wantTaken(t, r, fg)
	for _, o := range regionFileObjs(t, fg, "acme", testRegionA, "web") {
		if o.GetKind() != "HelmRelease" {
			continue
		}
		if got, _, _ := unstructured.NestedString(o.Object, "spec", "serviceAccountName"); got != topo.ReleaseAccountName {
			t.Errorf("the order's release names the account %q", got)
		}
	}

	reconcileFromCluster(t, r, "acme", "copy")
	if phase, reason, msg := readPhaseAndReason(t, readApp(t, r, "acme", "copy")); phase != PhaseFailed || reason != ReasonPlatformParameter || !strings.Contains(msg, "gateway.host") {
		t.Errorf("the copy: phase=%q reason=%q message=%q, want %s", phase, reason, msg, ReasonPlatformParameter)
	}
	if regionFileObjs(t, fg, "acme", testRegionA, "copy") != nil {
		t.Error("a release of the copy was committed")
	}
}

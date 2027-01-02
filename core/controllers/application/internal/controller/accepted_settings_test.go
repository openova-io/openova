package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

func record(t *testing.T, r *Reconciler) {
	t.Helper()
	rec := &SettingsRecorder{Dynamic: r.Dynamic, Applications: func(ctx context.Context, name string) ([]unstructured.Unstructured, error) {
		list, err := r.Dynamic.Resource(ApplicationGVR).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		return list.Items, nil
	}}
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "bp-web"}}); err != nil {
		t.Fatal(err)
	}
}

// catalogMoves replaces the Blueprint in place, as a catalog update does.
func catalogMoves(t *testing.T, r *Reconciler, version string, names ...string) {
	t.Helper()
	blueprints := r.Dynamic.Resource(BlueprintGVR)
	bp, err := blueprints.Get(context.Background(), "bp-web", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	props := map[string]interface{}{}
	for _, n := range names {
		props[n] = map[string]interface{}{"type": "integer"}
	}
	_ = unstructured.SetNestedField(bp.Object, version, "spec", "version")
	_ = unstructured.SetNestedMap(bp.Object, map[string]interface{}{"type": "object", "additionalProperties": false, "properties": props}, "spec", "configSchema")
	if _, err := blueprints.Update(context.Background(), bp, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func settingsCondition(app *unstructured.Unstructured) (status, reason, message string, found bool) {
	conditions, _, _ := unstructured.NestedSlice(app.Object, "status", "conditions")
	for _, c := range conditions {
		if m, _ := c.(map[string]interface{}); m["type"] == ConditionSettingsOffered {
			status, _ = m["status"].(string)
			reason, _ = m["reason"].(string)
			message, _ = m["message"].(string)
			return status, reason, message, true
		}
	}
	return "", "", "", false
}

// After the catalog moved on, an Application is judged by the version it
// names: what that version offers is accepted, what only the new one offers is
// refused by name.
func TestReconcile_AnOlderVersionIsJudgedByItself(t *testing.T) {
	r, _ := unnamedWorld(t, map[string]interface{}{"replicas": int64(1)})
	record(t, r)
	reconcileFromCluster(t, r, "acme", "web")
	catalogMoves(t, r, "0.2.0", "size")
	record(t, r)

	setParameters(t, r, map[string]interface{}{"replicas": int64(3)})
	reconcileFromCluster(t, r, "acme", "web")
	if phase, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase == PhaseFailed {
		t.Errorf("a setting of the Application's own version is refused: %s", msg)
	}
	setParameters(t, r, map[string]interface{}{"replicas": int64(3), "size": int64(1)})
	reconcileFromCluster(t, r, "acme", "web")
	if phase, reason, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase != PhaseFailed || reason != ReasonInvalid || !strings.Contains(msg, `"size"`) {
		t.Errorf("a setting only the new version offers: phase=%q reason=%q message=%q", phase, reason, msg)
	}
}

// Without a record of its version a running Application goes on and says so; a
// change, and a new Application, are refused with the reason.
func TestReconcile_AVersionNobodyRecordedIsNeverJudgedByAnother(t *testing.T) {
	r, fg := unnamedWorld(t, map[string]interface{}{"replicas": int64(1)})
	reconcileFromCluster(t, r, "acme", "web")
	platformWrites(t, r)
	catalogMoves(t, r, "0.2.0", "replicas")
	record(t, r)

	reconcileFromCluster(t, r, "acme", "web")
	app := readApp(t, r, "acme", "web")
	if phase, _, msg := readPhaseAndReason(t, app); phase == PhaseFailed || !strings.Contains(msg, "version 0.1.0") {
		t.Fatalf("the running Application: phase=%q message=%q", phase, msg)
	}
	if status, reason, _, _ := settingsCondition(app); status != "Unknown" || reason != ReasonVersionUnknown {
		t.Errorf("condition %q %q", status, reason)
	}
	commits := len(fg.commits)
	change(t, r, map[string]interface{}{"replicas": int64(2)})
	reconcileFromCluster(t, r, "acme", "web")
	if phase, reason, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase != PhaseFailed || reason != ReasonVersionUnknown || !strings.Contains(msg, "0.1.0") {
		t.Errorf("the change: phase=%q reason=%q message=%q", phase, reason, msg)
	}
	if len(fg.commits) != commits {
		t.Error("the refused change was committed")
	}
	// The platform goes on binding it; nobody else writes the platform's names.
	change(t, r, map[string]interface{}{"replicas": int64(1), "bindings": map[string]interface{}{"db": "a"}})
	wantRefused(t, r, ReasonPlatformParameter, "bindings")
	platformWrites(t, r)
	change(t, r, map[string]interface{}{"replicas": int64(1), "bindings": map[string]interface{}{"db": "a"}})
	wantTaken(t, r, fg)

	fresh, freshGit := unnamedWorld(t, map[string]interface{}{"replicas": int64(1)})
	catalogMoves(t, fresh, "0.2.0", "replicas")
	reconcileFromCluster(t, fresh, "acme", "web")
	if phase, reason, _ := readPhaseAndReason(t, readApp(t, fresh, "acme", "web")); phase != PhaseFailed || reason != ReasonVersionUnknown || len(freshGit.commits) != 0 {
		t.Errorf("a new Application: phase=%q reason=%q commits=%d", phase, reason, len(freshGit.commits))
	}
}

func TestSettingsRecorder_KeepsTheRestOfTheStatusAndSettles(t *testing.T) {
	r, _ := unnamedWorld(t, nil)
	blueprints := r.Dynamic.Resource(BlueprintGVR)
	bp, _ := blueprints.Get(context.Background(), "bp-web", metav1.GetOptions{})
	_ = unstructured.SetNestedField(bp.Object, "other", "status", "phase")
	if _, err := blueprints.UpdateStatus(context.Background(), bp, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	record(t, r)
	first, _ := blueprints.Get(context.Background(), "bp-web", metav1.GetOptions{})
	if phase, _, _ := unstructured.NestedString(first.Object, "status", "phase"); phase != "other" {
		t.Errorf("phase %q", phase)
	}
	if got := validate.AcceptedVersions(first.Object); !reflect.DeepEqual(got, []string{"0.1.0"}) {
		t.Errorf("versions %v", got)
	}
	writes := 0
	dyn := r.Dynamic.(*dynamicfake.FakeDynamicClient)
	before := len(dyn.Actions())
	record(t, r)
	for _, a := range dyn.Actions()[before:] {
		if a.GetVerb() == "update" {
			writes++
		}
	}
	if writes != 0 {
		t.Errorf("%d writes for an unchanged Blueprint", writes)
	}
}

// A nested setting keeps the settings of the Blueprint beside it, on both
// ways a release is rendered.
func TestReconcile_ANestedSettingKeepsItsSiblings(t *testing.T) {
	schema := map[string]interface{}{"type": "object", "properties": map[string]interface{}{
		"db": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"size": map[string]interface{}{"type": "integer"}}},
	}}
	defaults := map[string]interface{}{"db": map[string]interface{}{"size": int64(1), "class": "fast", "backup": map[string]interface{}{"keep": int64(7)}}}
	params := map[string]interface{}{"db": map[string]interface{}{"size": int64(5)}}
	want := map[string]interface{}{"size": int64(5), "class": "fast", "backup": map[string]interface{}{"keep": int64(7)}}
	dbOf := func(o unstructured.Unstructured) interface{} {
		db, _, _ := unstructured.NestedFieldCopy(o.Object, "spec", "values", "db")
		return db
	}
	sameJSON := func(a, b interface{}) bool {
		x, _ := json.Marshal(a)
		y, _ := json.Marshal(b)
		return string(x) == string(y)
	}

	t.Run("a release for each region", func(t *testing.T) {
		bp := makeBlueprint("bp-web", "0.1.0", schema, []string{"single-region"})
		_ = unstructured.SetNestedMap(bp.Object, defaults, "spec", "manifests", "values")
		app := makeApp("acme", "web", "acme-prod", "bp-web", "0.1.0", "single-region", []string{testRegionA}, params)
		fg := newFakeGitea()
		fg.orgsExist["acme"] = true
		r := newReconciler(t, fg, app, makeEnv("acme-prod", "acme", "prod"), makeOrg("acme"), bp)
		reconcileFromCluster(t, r, "acme", "web")
		seen := false
		for _, o := range regionFileObjs(t, fg, "acme", testRegionA, "web") {
			if o.GetKind() == "HelmRelease" {
				seen = true
				if got := dbOf(*o); !sameJSON(got, want) {
					t.Errorf("db = %v, want %v", got, want)
				}
			}
		}
		if !seen {
			t.Error("no release")
		}
	})
	t.Run("a release for each target", func(t *testing.T) {
		bp := makeBlueprintCNPGSingleton("bp-web", "0.2.5", false, false)
		_ = unstructured.SetNestedMap(bp.Object, schema, "spec", "configSchema")
		_ = unstructured.SetNestedMap(bp.Object, defaults, "spec", "manifests", "values")
		releases, _ := reconcileTierTargetHRs(t, bp, "mgmt", "mgmt-A", params)
		if len(releases) != 1 {
			t.Fatalf("%d releases", len(releases))
		}
		if got := dbOf(releases[0]); !sameJSON(got, want) {
			t.Errorf("db = %v, want %v", got, want)
		}
	})
}

// A schema written after the Application was installed stops nothing that
// runs, whatever the phase; what is changed or taken away is judged by it.
func TestReconcile_ASchemaWrittenLaterStopsNothingThatRuns(t *testing.T) {
	r, fg := unnamedWorld(t, map[string]interface{}{"replicas": int64(1)})
	record(t, r)
	reconcileFromCluster(t, r, "acme", "web")
	platformWrites(t, r)
	catalogMoves(t, r, "0.1.0", "other") // closes its root: the types' check refuses replicas
	record(t, r)
	for _, phase := range []string{"", PhaseDegraded} {
		if phase != "" {
			app := readApp(t, r, "acme", "web")
			_ = unstructured.SetNestedField(app.Object, phase, "status", "phase")
			if _, err := r.Dynamic.Resource(ApplicationGVR).Namespace("acme").Update(context.Background(), app, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		wantTaken(t, r, fg)
		if status, reason, msg, _ := settingsCondition(readApp(t, r, "acme", "web")); status != "False" || reason != ReasonSettingNotOffered || !strings.Contains(msg, "replicas") {
			t.Errorf("phase %q: condition %q %q %q", phase, status, reason, msg)
		}
	}
	change(t, r, map[string]interface{}{"replicas": int64(2)})
	wantRefused(t, r, ReasonInvalid, "replicas")
}

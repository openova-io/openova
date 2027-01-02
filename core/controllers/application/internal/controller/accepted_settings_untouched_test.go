package controller

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// catalogBecomes replaces the Blueprint in place by version with schema, and
// the version before it stays unrecorded.
func catalogBecomes(t *testing.T, r *Reconciler, name, version string, schema map[string]interface{}) {
	t.Helper()
	blueprints := r.Dynamic.Resource(BlueprintGVR)
	bp, err := blueprints.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(bp.Object, version, "spec", "version")
	_ = unstructured.SetNestedField(bp.Object, "listed", "spec", "visibility")
	if schema != nil {
		_ = unstructured.SetNestedMap(bp.Object, schema, "spec", "configSchema")
	}
	delete(bp.Object, "status")
	if _, err := blueprints.Update(context.Background(), bp, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// An Application nobody touched goes on when its version becomes unknown, also
// with a value that came over Git under a name the schema offers and the
// platform writes too. No message asks to take such a value out: without its
// name a database server is a new, empty one.
func TestReconcile_AnUntouchedApplicationOfAnUnknownVersionGoesOn(t *testing.T) {
	object := func(props map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{"type": "object", "properties": props}
	}
	text := map[string]interface{}{"type": "string"}
	bp := makeBlueprint("bp-postgres", "0.1.0", object(map[string]interface{}{
		"instance": object(map[string]interface{}{"name": text, "storageSize": text}),
		"topology": object(map[string]interface{}{"mode": text}),
	}), []string{"single-region"})
	_ = unstructured.SetNestedField(bp.Object, "listed", "spec", "visibility")
	params := func(name string) map[string]interface{} {
		return map[string]interface{}{
			"instance": map[string]interface{}{"name": name, "storageSize": "5Gi"},
			"topology": map[string]interface{}{"mode": "singleton"},
		}
	}
	app := makeApp("acme", "web", "acme-prod", "bp-postgres", "0.1.0", "single-region", []string{testRegionA}, params("db"))
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, makeEnv("acme-prod", "acme", "prod"), makeOrg("acme"), bp)
	dropRecord(t, r) // over Git: the platform wrote nothing of it
	wantTaken(t, r, fg)

	catalogBecomes(t, r, "bp-postgres", "0.2.0", nil)
	wantTaken(t, r, fg)
	wantTaken(t, r, fg)
	if status, reason, _, _ := settingsCondition(readApp(t, r, "acme", "web")); status != "Unknown" || reason != ReasonVersionUnknown {
		t.Errorf("condition %q %q", status, reason)
	}

	// A pass that failed for another reason changes nothing of that.
	for _, phase := range []string{PhaseDegraded, PhasePending, PhaseFailed} {
		app := readApp(t, r, "acme", "web")
		_ = unstructured.SetNestedField(app.Object, phase, "status", "phase")
		if _, err := r.Dynamic.Resource(ApplicationGVR).Namespace("acme").Update(context.Background(), app, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		wantTaken(t, r, fg)
	}

	change(t, r, params("other"))
	reconcileFromCluster(t, r, "acme", "web")
	phase, _, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web"))
	if phase != PhaseFailed {
		t.Errorf("another server name is taken: phase=%q message=%q", phase, msg)
	}
	if strings.Contains(msg, "take them out") {
		t.Errorf("the message advises a step that loses data: %s", msg)
	}
}

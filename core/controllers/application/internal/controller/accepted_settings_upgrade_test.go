package controller

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// leftByTheReleaseBefore takes the field releasedSettings out of the status of
// web, which the release before did not write, and gives the status the phase
// and the reason of its last pass.
func leftByTheReleaseBefore(t *testing.T, r *Reconciler, phase, reason string) {
	t.Helper()
	app := readApp(t, r, "acme", "web")
	unstructured.RemoveNestedField(app.Object, "status", releasedSettings)
	_ = unstructured.SetNestedField(app.Object, phase, "status", "phase")
	_ = unstructured.SetNestedSlice(app.Object, []interface{}{map[string]interface{}{
		"type": "Ready", "status": "False", "reason": reason, "message": "from the release before",
	}}, "status", "conditions")
	if _, err := r.Dynamic.Resource(ApplicationGVR).Namespace("acme").Update(context.Background(), app, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// passWithoutAnswer runs one pass in which the cluster does not answer.
func passWithoutAnswer(t *testing.T, r *Reconciler) {
	t.Helper()
	away := true
	r.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "environments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return away, nil, errors.New("no answer")
	})
	reconcileFromCluster(t, r, "acme", "web")
	away = false
	wantPhase(t, r, PhaseDegraded)
}

func wantPhase(t *testing.T, r *Reconciler, want string) {
	t.Helper()
	if phase, reason, msg := readPhaseAndReason(t, readApp(t, r, "acme", "web")); phase != want {
		t.Fatalf("phase=%q reason=%q message=%q, want %s", phase, reason, msg, want)
	}
}

// The first passes of a new release find Applications nobody touched, versions
// nobody recorded and servers that do not answer yet. None of it makes an
// Application that runs Failed, whoever wrote its values.
func TestReconcile_ARunningApplicationOutlivesTheUpgrade(t *testing.T) {
	params := func(extra string) map[string]interface{} {
		return map[string]interface{}{"replicas": int64(1), "extra": extra}
	}
	// world is web as the release before left it, at a version that is unknown
	// now. Its value under extra came over Git: no record holds it.
	world := func(t *testing.T, phase, reason string) (*Reconciler, *fakeGitea) {
		t.Helper()
		r, fg := unnamedWorld(t, params("x"))
		catalogBecomes(t, r, "bp-web", "0.1.0", map[string]interface{}{"type": "object", "properties": map[string]interface{}{
			"replicas": map[string]interface{}{"type": "integer"}, "extra": map[string]interface{}{"type": "string"},
		}})
		wantTaken(t, r, fg)
		leftByTheReleaseBefore(t, r, phase, reason)
		catalogBecomes(t, r, "bp-web", "0.2.0", nil)
		dropRecord(t, r)
		return r, fg
	}
	refusesAChange := func(t *testing.T, r *Reconciler) {
		t.Helper()
		change(t, r, params("y"))
		wantRefused(t, r, ReasonVersionUnknown, "0.1.0")
	}

	for name, was := range map[string][2]string{
		"it was ready":                     {PhaseReady, ReasonReconciled},
		"it was on its way":                {PhaseProvisioning, ReasonProgressing},
		"its release had failed":           {PhaseDegraded, ReasonDownstreamFailed},
		"its database was not ready":       {PhaseDegraded, ReasonBackingNotReady},
		"its page did not answer":          {PhaseDegraded, ReasonEndpointNotServing},
		"its standby was not synchronous":  {PhaseDegraded, ReasonSynchronousStandbyMissing},
		"its database could not come back": {PhaseDegraded, ReasonBackingUnrecoverable},
	} {
		t.Run("the first pass gets no answer, "+name, func(t *testing.T) {
			r, fg := world(t, was[0], was[1])
			passWithoutAnswer(t, r)
			passWithoutAnswer(t, r)
			wantTaken(t, r, fg)
			wantTaken(t, r, fg)
			refusesAChange(t, r)
		})
	}

	t.Run("no record yet", func(t *testing.T) {
		r, fg := world(t, PhaseDegraded, ReasonGiteaError) // the release before had no answer either
		dropConfigMap(t, r, validate.StandingRecordName("acme"))
		commits := len(fg.commits)
		for range 2 {
			reconcileFromCluster(t, r, "acme", "web")
			wantPhase(t, r, PhaseDegraded) // it is passed again by itself (nextPass)
		}
		if len(fg.commits) != commits {
			t.Error("released while it waits")
		}
		platformWrites(t, r)
		createConfigMap(t, r, standingRecordOf("acme"))
		wantTaken(t, r, fg)
		refusesAChange(t, r)
	})

	t.Run("no record yet, and the schema refuses a value", func(t *testing.T) {
		r, _ := world(t, PhaseDegraded, ReasonGiteaError)
		dropConfigMap(t, r, validate.StandingRecordName("acme"))
		catalogBecomes(t, r, "bp-web", "0.1.0", map[string]interface{}{"type": "object", "properties": map[string]interface{}{
			"replicas": map[string]interface{}{"type": "integer"}, "extra": map[string]interface{}{"type": "string", "maxLength": int64(0)},
		}})
		reconcileFromCluster(t, r, "acme", "web")
		wantPhase(t, r, PhaseDegraded)
	})

	// What a stopped pass leaves proves nothing about a change.
	t.Run("a change before the first answer", func(t *testing.T) {
		for _, phase := range []string{PhaseReady, PhaseDegraded} {
			r, _ := world(t, phase, ReasonDownstreamFailed)
			change(t, r, params("y"))
			passWithoutAnswer(t, r)
			wantRefused(t, r, ReasonVersionUnknown, "0.1.0")
		}
	})
	t.Run("a change during the first pass", func(t *testing.T) {
		r, fg := world(t, PhaseReady, ReasonReconciled)
		changeDuringThePass(t, r, params("y"))
		wantTaken(t, r, fg)
		wantRefused(t, r, ReasonVersionUnknown, "0.1.0")
	})
}

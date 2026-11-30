// continuum_transition_observability_test.go — the application API reports a
// running primary move. The continuum controller writes the phase
// "Transitioning" (core/controllers/continuum phaseFor) and no
// switchoverInProgress field; the API looked only for the pre-ADR-0015 phase
// "SwitchingOver", so it reported no move while one ran, and it carried no
// step list. The fixture is the shape the controller writes: status.transition
// plus one status.activity entry per step.
package handler

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobs"
)

func liveContinuum(phase string, states [4]string, outcome string) *unstructured.Unstructured {
	id := "hw-me-east-215-a-rtz-prod-to-hw-me-east-215-b-rtz-prod-1794476028"
	phases := []string{"traffic-off", "data-primary", "peers", "traffic-on"}
	msgs := []string{
		"CNPG Cluster wp-db-6e1e3f9c demoted in hw-me-east-215-a-rtz-prod; demotion token published",
		`waiting: CNPG Cluster wp-db-5ff1066a in hw-me-east-215-b-rtz-prod not a Ready primary (phase "Waiting for the instances to become active")`,
		"", "",
	}
	act := []interface{}{}
	for i, p := range phases {
		act = append(act, map[string]interface{}{
			"id": p + "-hw307-omani-works-wp", "phase": p, "member": "wp", "state": states[i],
			"transition": id, "startedAt": "2026-11-12T09:33:48Z", "message": msgs[i],
		})
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "dr.openova.io/v1", "kind": "Continuum",
		"metadata": map[string]interface{}{"name": "dr-wp", "namespace": "hw307-omani-works"},
		"spec":     map[string]interface{}{"desiredPrimaryRegion": "hw-me-east-215-a-rtz-prod"},
		"status": map[string]interface{}{
			"phase": phase, "primaryRegion": "hw-me-east-215-b-rtz-prod",
			"desiredPrimaryRegion": "hw-me-east-215-b-rtz-prod", "converged": outcome == "Converged",
			"activity": act,
			"transition": map[string]interface{}{
				"group": "hw307-omani-works/dr-wp", "id": id, "from": "hw-me-east-215-a-rtz-prod", "to": "hw-me-east-215-b-rtz-prod",
				"startedAt": "2026-11-12T09:33:48Z", "outcome": outcome,
			},
		},
	}}
}

func TestContinuumConvergence_TransitioningIsASwitchoverInProgress(t *testing.T) {
	cr := liveContinuum("Transitioning", [4]string{"succeeded", "running", "pending", "pending"}, "Transitioning")
	got := continuumConvergenceFromCR(cr, "")
	if !got.SwitchoverInProgress {
		t.Fatal("phase Transitioning must report switchoverInProgress=true")
	}
	if got.Converged {
		t.Error("a running move is not converged")
	}
	tr := got.Transition
	if tr == nil || !tr.Active || len(tr.Steps) != 4 {
		t.Fatalf("transition = %+v; want active with 4 steps", tr)
	}
	if tr.From != "hw-me-east-215-a-rtz-prod" || tr.To != "hw-me-east-215-b-rtz-prod" {
		t.Errorf("from/to = %s → %s", tr.From, tr.To)
	}
	if tr.Steps[1].State != "running" || !strings.Contains(tr.Steps[1].Message, "wp-db-5ff1066a") {
		t.Errorf("step 2 = %+v; want running with the controller's message verbatim", tr.Steps[1])
	}
	if !strings.HasPrefix(got.Step, "step 2/4 — data-primary: waiting") {
		t.Errorf("step line = %q; want the step the move is on", got.Step)
	}
	// The link names the group the Jobs projection writes for this move.
	store, err := jobs.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := projectApplicationObjects(store, "dep", nil, []unstructured.Unstructured{*cr}, time.Now()); err != nil {
		t.Fatal(err)
	}
	all, _ := store.ListJobs("dep")
	found := false
	for _, j := range all {
		if j.Type == jobs.JobTypeGroup && j.JobName == tr.JobName {
			found = true
		}
	}
	if !found || !strings.HasPrefix(tr.JobName, jobs.TopologyTransitionGroupPrefix+"hw307-omani-works-dr-wp-") {
		t.Errorf("jobName = %q is not a group the projection wrote (%d jobs)", tr.JobName, len(all))
	}
}

func TestContinuumConvergence_ConvergedMoveStaysVisibleButInactive(t *testing.T) {
	cr := liveContinuum("Healthy", [4]string{"succeeded", "succeeded", "succeeded", "succeeded"}, "Converged")
	got := continuumConvergenceFromCR(cr, "")
	if got.SwitchoverInProgress || !got.Converged {
		t.Fatalf("converged move: inProgress=%v converged=%v", got.SwitchoverInProgress, got.Converged)
	}
	if got.Transition == nil || got.Transition.Active || got.Transition.Outcome != "Converged" {
		t.Errorf("transition = %+v; want the last move, inactive, outcome Converged", got.Transition)
	}
	if got.Step != "" {
		t.Errorf("step line = %q; want none when no move runs", got.Step)
	}
}

// TestContinuumConvergence_ReconciledButNeverMoved — the controller writes
// status.transition {group, outcome, message} on every pass; without an id and
// without activity there is no move to report.
func TestContinuumConvergence_ReconciledButNeverMoved(t *testing.T) {
	cr := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "dr-x", "namespace": "ns"},
		"status": map[string]interface{}{
			"phase": "Healthy", "primaryRegion": "a", "converged": true, "activity": []interface{}{},
			"transition": map[string]interface{}{"group": "ns/dr-x", "outcome": "Converged", "message": ""},
		},
	}}
	got := continuumConvergenceFromCR(cr, "")
	if got.Transition != nil {
		t.Errorf("a Continuum that never moved must carry no transition, got %+v", got.Transition)
	}
	if got.SwitchoverInProgress {
		t.Error("phase Healthy is not a move in progress")
	}
}

func TestContinuumConvergence_NoTransitionOnRecord(t *testing.T) {
	cr := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "dr-x", "namespace": "ns"},
		"status":   map[string]interface{}{"phase": "Healthy", "primaryRegion": "a", "converged": true},
	}}
	if got := continuumConvergenceFromCR(cr, ""); got.Transition != nil {
		t.Errorf("a Continuum that never moved must carry no transition, got %+v", got.Transition)
	}
}

package continuummove

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func cr(status map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "dr.openova.io/v1", "kind": "Continuum",
		"metadata": map[string]interface{}{"name": "dr-wp", "namespace": "acme"},
		"status":   status,
	}}
}

func step(id, phase, state, msg string) map[string]interface{} {
	return map[string]interface{}{"id": id, "phase": phase, "member": "wp", "state": state, "transition": "a-to-b-1", "message": msg}
}

func TestMoving(t *testing.T) {
	cases := []struct {
		name   string
		status map[string]interface{}
		want   bool
	}{
		{"Transitioning is a move", map[string]interface{}{"phase": "Transitioning"}, true},
		{"SwitchingOver is a move", map[string]interface{}{"phase": "SwitchingOver"}, true},
		{"Healthy is not", map[string]interface{}{"phase": "Healthy"}, false},
		{"Failed is not", map[string]interface{}{"phase": "Failed"}, false},
		{"switchoverInProgress false wins over the phase", map[string]interface{}{"phase": "Transitioning", "switchoverInProgress": false}, false},
		{"switchoverInProgress true wins over the phase", map[string]interface{}{"phase": "Healthy", "switchoverInProgress": true}, true},
	}
	for _, c := range cases {
		if got := Moving(cr(c.status)); got != c.want {
			t.Errorf("%s: Moving = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestOf(t *testing.T) {
	running := cr(map[string]interface{}{
		"phase": "Transitioning",
		"transition": map[string]interface{}{"group": "acme/dr-wp", "id": "a-to-b-1", "from": "a", "to": "b",
			"startedAt": "2026-11-12T09:33:48Z", "outcome": "Transitioning", "message": "waiting"},
		"activity": []interface{}{
			step("traffic-off-acme-wp", "traffic-off", "succeeded", "demoted"),
			step("data-primary-acme-wp", "data-primary", "running", "waiting for the new primary"),
			map[string]interface{}{"phase": "no-id", "state": "pending"},
		},
	})
	tr := Of(running, true, "topology-transition-acme-dr-wp-a-to-b-1")
	if tr == nil || !tr.Active || tr.ID != "a-to-b-1" || tr.From != "a" || tr.To != "b" || tr.Outcome != "Transitioning" || tr.Message != "waiting" {
		t.Fatalf("running move = %+v", tr)
	}
	if len(tr.Steps) != 2 || tr.Steps[1].Phase != "data-primary" || tr.Steps[1].State != "running" || tr.Steps[1].Member != "wp" {
		t.Fatalf("steps = %+v, want the two entries that have an id, verbatim", tr.Steps)
	}
	if tr.JobName != "topology-transition-acme-dr-wp-a-to-b-1" {
		t.Fatalf("jobName = %q", tr.JobName)
	}
	if got := StepLine(running, tr); got != "step 2/2 — data-primary: waiting for the new primary" {
		t.Fatalf("step line = %q", got)
	}

	never := cr(map[string]interface{}{"phase": "Healthy", "activity": []interface{}{},
		"transition": map[string]interface{}{"group": "acme/dr-wp", "outcome": "Converged", "message": ""}})
	if tr := Of(never, false, "x"); tr != nil {
		t.Fatalf("a Continuum that never moved has no move on record, got %+v", tr)
	}
	if tr := Of(cr(map[string]interface{}{"phase": "Healthy"}), false, "x"); tr != nil {
		t.Fatalf("an empty status has no move on record, got %+v", tr)
	}

	recordOnly := Of(cr(map[string]interface{}{"transition": map[string]interface{}{"id": "a-to-b-1", "outcome": "Converged"}}), false, "x")
	if recordOnly == nil || recordOnly.Active || recordOnly.JobName != "" || len(recordOnly.Steps) != 0 {
		t.Fatalf("a record without steps = %+v, want inactive with no Jobs link", recordOnly)
	}

	noOutcome := Of(cr(map[string]interface{}{"activity": []interface{}{step("peers-acme-wp", "peers", "pending", "")}}), false, "g")
	if noOutcome == nil || !noOutcome.Active {
		t.Fatalf("a pending step without an outcome = %+v, want active", noOutcome)
	}
}

func TestStepLine(t *testing.T) {
	withMessage := cr(map[string]interface{}{"message": "step 3/7 — promote"})
	if got := StepLine(withMessage, nil); got != "step 3/7 — promote" {
		t.Fatalf("status.message must win, got %q", got)
	}
	if got := StepLine(cr(map[string]interface{}{}), nil); got != "" {
		t.Fatalf("no message and no move = %q, want empty", got)
	}
	done := &Transition{Steps: []Step{{Phase: "traffic-off", State: "succeeded"}}}
	if got := StepLine(cr(map[string]interface{}{}), done); got != "" {
		t.Fatalf("every step succeeded = %q, want empty", got)
	}
}

func TestJobsGroup(t *testing.T) {
	if got := JobsGroup("acme", "dr-wp", "a-to-b-1"); got != "topology-transition-acme-dr-wp-a-to-b-1" {
		t.Fatalf("with a slug = %q", got)
	}
	if got := JobsGroup("acme", "dr-wp", ""); got != "topology-transition-acme-dr-wp" {
		t.Fatalf("without a slug = %q", got)
	}
}

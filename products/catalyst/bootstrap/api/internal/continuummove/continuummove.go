// Package continuummove reads the primary move a Continuum records in its
// status, for the application API (ADR-0015 D8).
//
// The continuum controller (core/controllers/continuum) writes, for every
// member it acts on:
//
//	status.phase       "Transitioning" while a move runs; "Healthy" once it
//	                   converged; "Failed", "Degraded", "Pending" otherwise
//	status.transition  {group, outcome, message} on every pass, plus
//	                   {id, from, to, startedAt, lossMode} once a move exists
//	status.activity[]  one entry per step: {id, phase, member, state,
//	                   transition, startedAt, finishedAt, message}
//
// It writes no status.switchoverInProgress and no status.message. Before this
// package the API read only the pre-ADR-0015 phase "SwitchingOver", so it
// reported no move while one ran, and it returned none of the steps.
package continuummove

import (
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobs"
)

// Step is one status.activity entry, verbatim.
type Step struct {
	Phase      string `json:"phase"`
	Member     string `json:"member,omitempty"`
	State      string `json:"state"`
	StartedAt  string `json:"startedAt,omitempty"`
	FinishedAt string `json:"finishedAt,omitempty"`
	Message    string `json:"message,omitempty"`
}

// Transition is the Continuum's current or most recent primary move.
type Transition struct {
	ID        string `json:"id,omitempty"`
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	StartedAt string `json:"startedAt,omitempty"`
	// Outcome is the controller's verdict: Transitioning while the move
	// runs, then Converged or a failure outcome.
	Outcome string `json:"outcome,omitempty"`
	Message string `json:"message,omitempty"`
	// Active is true while the move runs.
	Active bool `json:"active"`
	// JobName is the Jobs group that records this move (JobsGroup), so the
	// console can link to its full log. Empty when no step is on record.
	JobName string `json:"jobName,omitempty"`
	Steps   []Step `json:"steps"`
}

// Moving reports whether the Continuum is running a primary move:
// status.switchoverInProgress when the CR carries it, else a phase of
// "Transitioning" (what the continuum controller writes) or "SwitchingOver"
// (the name before ADR-0015).
func Moving(cr *unstructured.Unstructured) bool {
	if b, ok, _ := unstructured.NestedBool(cr.Object, "status", "switchoverInProgress"); ok {
		return b
	}
	phase, _, _ := unstructured.NestedString(cr.Object, "status", "phase")
	return phase == "Transitioning" || phase == "SwitchingOver"
}

// Of returns the move on record, or nil when there is none: no activity entry
// with an id and no status.transition.id. moving is the answer of Moving;
// jobName is the Jobs group of the move (JobsGroup).
func Of(cr *unstructured.Unstructured, moving bool, jobName string) *Transition {
	steps := stepsOf(cr)
	rec, _, _ := unstructured.NestedMap(cr.Object, "status", "transition")
	id, _ := rec["id"].(string)
	if len(steps) == 0 && id == "" {
		return nil
	}
	t := &Transition{ID: id, Active: moving, Steps: steps}
	t.From, _ = rec["from"].(string)
	t.To, _ = rec["to"].(string)
	t.StartedAt, _ = rec["startedAt"].(string)
	t.Outcome, _ = rec["outcome"].(string)
	t.Message, _ = rec["message"].(string)
	for _, s := range steps {
		if !moving && t.Outcome == "" && (s.State == "running" || s.State == "pending") {
			t.Active = true
		}
	}
	if len(steps) > 0 {
		t.JobName = jobName
	}
	return t
}

// StepLine is the line the API shows while a move runs: status.message when
// the CR carries one, else "step N/M — <phase>: <message>" for the first step
// that has not succeeded, else "".
func StepLine(cr *unstructured.Unstructured, t *Transition) string {
	if s, _, _ := unstructured.NestedString(cr.Object, "status", "message"); s != "" {
		return s
	}
	if t == nil {
		return ""
	}
	for i, s := range t.Steps {
		if s.State == "succeeded" {
			continue
		}
		line := "step " + strconv.Itoa(i+1) + "/" + strconv.Itoa(len(t.Steps)) + " — " + s.Phase
		if s.Message != "" {
			line += ": " + s.Message
		}
		return line
	}
	return ""
}

// JobsGroup is the Jobs group JobName of one object's move:
// "topology-transition-<namespace>-<name>", plus "-<slug>" when the move has
// an id. The Jobs projection of the handler and Of's jobName both use it, so
// the link names the group the projection writes.
func JobsGroup(namespace, name, slug string) string {
	group := jobs.TopologyTransitionGroupPrefix + namespace + "-" + name
	if slug != "" {
		group += "-" + slug
	}
	return group
}

// stepsOf reads status.activity verbatim. An entry without an id is skipped,
// as the Jobs projection skips it.
func stepsOf(cr *unstructured.Unstructured) []Step {
	raw, _, _ := unstructured.NestedSlice(cr.Object, "status", "activity")
	out := make([]Step, 0, len(raw))
	for _, r := range raw {
		m, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		if id, _ := m["id"].(string); strings.TrimSpace(id) == "" {
			continue
		}
		s := Step{}
		s.Phase, _ = m["phase"].(string)
		s.Member, _ = m["member"].(string)
		s.State, _ = m["state"].(string)
		s.StartedAt, _ = m["startedAt"].(string)
		s.FinishedAt, _ = m["finishedAt"].(string)
		s.Message, _ = m["message"].(string)
		out = append(out, s)
	}
	return out
}

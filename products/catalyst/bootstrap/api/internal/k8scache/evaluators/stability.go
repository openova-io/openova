// stability.go — check stable-7d of the compliance model (CMP-114).
//
// One row per Pod, on axis reliability; the read model follows the Pod's
// controller owners to its workload, where the worst row of its Pods wins:
//
//   - fail when a container of the Pod is waiting in CrashLoopBackOff, or was
//     killed for memory (reason OOMKilled) less than StabilityWindow ago: its
//     lastState.terminated, or its state.terminated while it has not started
//     again (a Pod that does not restart keeps it there);
//   - error (not measured) when nothing fails but a container was killed for
//     memory at a time the status does not give;
//   - skip (na) while no container of the Pod has a status;
//   - pass otherwise.
//
// NextChange, on a fail from out-of-memory kills alone, is StabilityWindow
// after the last of them: the verdict turns with no event. A crash loop ends
// with an event of the Pod.
package evaluators

import (
	"context"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// CheckStable is the check of this evaluator.
const CheckStable = "stable-7d"

// StabilityWindow is how long an out-of-memory kill fails stable-7d.
const StabilityWindow = 7 * 24 * time.Hour

// StabilityEvaluator judges stable-7d on a Pod; OnPods makes it an Evaluator.
type StabilityEvaluator struct {
	now func() time.Time
}

// NewStabilityEvaluator returns the evaluator of stable-7d; it reads the time from cfg.Now.
func NewStabilityEvaluator(cfg Config) *StabilityEvaluator {
	cfg.defaults()
	return &StabilityEvaluator{now: cfg.Now}
}

// Name is the check id.
func (*StabilityEvaluator) Name() string { return CheckStable }

// Evaluate returns the one row of the Pod, nothing for another object.
func (s *StabilityEvaluator) Evaluate(_ context.Context, _ Snapshot, target *unstructured.Unstructured) []SyntheticReport {
	if !isPod(target) {
		return nil
	}
	now := s.now()
	var looping, killed, undated []string
	var lastKill time.Time
	statuses := 0
	for _, group := range []string{"initContainerStatuses", "containerStatuses"} {
		list, _, _ := unstructured.NestedSlice(target.Object, "status", group)
		for _, x := range list {
			c, ok := x.(map[string]any)
			if !ok {
				continue
			}
			statuses++
			name, _ := c["name"].(string)
			if r, _, _ := unstructured.NestedString(c, "state", "waiting", "reason"); r == "CrashLoopBackOff" {
				looping = append(looping, name)
			}
			for _, field := range []string{"lastState", "state"} {
				if r, _, _ := unstructured.NestedString(c, field, "terminated", "reason"); r != "OOMKilled" {
					continue
				}
				at, _, _ := unstructured.NestedString(c, field, "terminated", "finishedAt")
				finished, err := time.Parse(time.RFC3339, at)
				switch {
				case err != nil:
					undated = append(undated, name)
				case now.Sub(finished) < StabilityWindow:
					killed = append(killed, name+" at "+finished.UTC().Format(time.RFC3339))
					if finished.After(lastKill) {
						lastKill = finished
					}
				}
			}
		}
	}
	row := SyntheticReport{Policy: CheckStable, Rule: CheckStable, Result: ResultPass, Resource: resourceFor(target),
		Namespace: target.GetNamespace(), Time: reportTime(s.now),
		Message: "no container of the Pod is in a crash loop or was killed for memory in the last 7 days"}
	switch {
	case len(looping) > 0 || len(killed) > 0:
		row.Result = ResultFail
		var parts []string
		row.Properties = map[string]string{}
		if len(looping) > 0 {
			parts = append(parts, "in a crash loop: "+strings.Join(looping, ", "))
			row.Properties["crashLoop"] = strings.Join(looping, ",")
		}
		if len(killed) > 0 {
			parts = append(parts, "killed for memory in the last 7 days: "+strings.Join(killed, ", "))
			row.Properties["lastOOMKill"] = lastKill.UTC().Format(time.RFC3339)
			if len(looping) == 0 {
				row.NextChange = metav1.NewTime(lastKill.Add(StabilityWindow))
			}
		}
		row.Message = "containers " + strings.Join(parts, "; ")
	case len(undated) > 0:
		row.Result = ResultError
		row.Message = "killed for memory at a time the Pod's status does not give: " + strings.Join(undated, ", ")
	case statuses == 0:
		row.Result = ResultSkip
		row.Message = "no container of the Pod has a status yet"
	}
	return []SyntheticReport{row}
}

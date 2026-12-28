package handler

import (
	"context"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
)

// SOV-674: parent-release found that the cloud refuses the Sovereign's key and
// left the request for another one. The step that takes a key ended well
// before, and skipping it for that would leave the cutover without a way on.
func TestRunCutover_RunsThePivotAgainWhileTheRequestForAKeyStands(t *testing.T) {
	for name, want := range map[string]int{"": 0, `{"provider":"huawei","fields":["access_key"]}`: 1} {
		now := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
		rows := map[string]string{"cutoverStartedAt": now, "ownerKeyRequest": name, "step.parent-release.result": "failed"}
		steps := hw290Chain(t)[1:2]
		for _, s := range []string{"ownership-pivot", "parent-release"} {
			steps = append(steps, cutoverStep{stepName: s, order: len(steps) + 2, mode: cutoverModeJob, podSpec: minimalPodSpec(t)})
		}
		objs := []k8sruntime.Object{completedJobForStep("ownership-pivot"), completedJobForStep("harbor-projects")}
		for _, s := range []string{"harbor-projects", "ownership-pivot"} {
			rows["step."+s+".result"], rows["step."+s+".finishedAt"] = "success", now
		}
		h, client := fakeHandlerWithCutover(t, append(objs, statusCMWith(rows))...)
		installJobReactor(t, client, batchv1.JobComplete)
		created := cutoverJobCreateCounter(t, client)
		h.runCutover(context.Background(), &cutoverDeps{core: client, ns: cutoverTestNS}, steps, true)
		if got := created("ownership-pivot"); got != want {
			t.Errorf("request %q: %d Jobs of ownership-pivot, want %d", name, got, want)
		}
		if a, b := created("harbor-projects"), created("parent-release"); a != 0 || b != 1 {
			t.Errorf("request %q: %d Jobs of the step before and %d of the one after", name, a, b)
		}
	}
}

// SOV-671: a step that is reported as done has been proven, at its first run
// and at every later one. A step's Job that ended well is not run again, but
// what the step must show after its Job is asked for by every run that takes
// the Job over: the reconciler's repetition, the sovereign-admin's retry and
// the engine that continues after another replica stopped in the middle of the
// proof.
package handler

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	fakek8s "k8s.io/client-go/kubernetes/fake"

	batchv1 "k8s.io/api/batch/v1"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/registrypivot"
)

const stepAfterFlip = "parent-release"

// oneNodeStillV2 are the acks of three nodes, one of which still lists the
// outside registries.
var oneNodeStillV2 = map[string]string{"cp-1": "local-only", "worker-1": "v2", "worker-2": "local-only"}

// failedFlipObjects is the cluster after a first run of upstream-flip whose
// Job ended well and whose proof did not hold: the step is failed, its Job is
// still there, worker-1 has not switched.
func failedFlipObjects() (*batchv1.Job, []k8sruntime.Object) {
	job := completedJobForStep(cutoverStepUpstreamFlip)
	status := localOnlyStatusCM(oneNodeStillV2)
	for k, v := range map[string]string{
		"cutoverStartedAt":              "2026-12-16T00:00:00Z",
		"failedStep":                    cutoverStepUpstreamFlip,
		"step.upstream-flip.result":     "failed",
		"step.upstream-flip.startedAt":  "2026-12-16T00:00:00Z",
		"step.upstream-flip.finishedAt": "2026-12-16T00:11:00Z",
		"step.upstream-flip.jobName":    job.Name,
	} {
		status.Data[k] = v
	}
	return job, append(flipChainStepCMs(), pivotDS(3), status, job)
}

func flipChainStepCMs() []k8sruntime.Object {
	return []k8sruntime.Object{
		makeCutoverStepCM("cutover-step-05-upstream-flip", cutoverStepUpstreamFlip, 3, cutoverModeJob, minimalPodSpecYAML, ""),
		makeCutoverStepCM("cutover-step-07-parent-release", stepAfterFlip, 5, cutoverModeJob, minimalPodSpecYAML, ""),
	}
}

func cutoverStatusData(t *testing.T, client *fakek8s.Clientset) map[string]string {
	t.Helper()
	cm, err := client.CoreV1().ConfigMaps(cutoverTestNS).Get(context.Background(), cutoverStatusConfigMapName(), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get status ConfigMap: %v", err)
	}
	return cm.Data
}

// ackNode writes worker-1's ack of local-only, as its registry-pivot pod does
// once it rewrote the node's registry file.
func ackNode(t *testing.T, client *fakek8s.Clientset) {
	t.Helper()
	ctx := context.Background()
	cm, err := client.CoreV1().ConfigMaps(cutoverTestNS).Get(ctx, cutoverStatusConfigMapName(), metav1.GetOptions{})
	if err == nil {
		cm = cm.DeepCopy()
		cm.Data["node.worker-1.registriesYaml"] = registrypivot.AckLocalOnly
		_, err = client.CoreV1().ConfigMaps(cutoverTestNS).Update(ctx, cm, metav1.UpdateOptions{})
	}
	if err != nil {
		t.Errorf("ack worker-1: %v", err)
	}
}

func discoverSteps(t *testing.T, deps *cutoverDeps, want int) []cutoverStep {
	t.Helper()
	steps, err := listCutoverSteps(context.Background(), deps)
	if err != nil || len(steps) != want {
		t.Fatalf("listCutoverSteps: %d steps, err %v; want %d", len(steps), err, want)
	}
	return steps
}

// A retry that finds the step's Job ended well waits for the nodes like a
// first run. While one node has not switched the step fails again and names
// it, and the next step does not start. The same for the reconciler's
// repetition and for the sovereign-admin's retry.
func TestCutoverRetry_EndedJobWithoutItsProofIsNotDone(t *testing.T) {
	for name, operatorRetry := range map[string]bool{"automatic": false, "sovereign-admin": true} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(envCutoverAckTolerance, "")
			sleeps := ackClock(t, nil)
			job, objs := failedFlipObjects()
			h, client := fakeHandlerWithCutover(t, objs...)
			installJobReactor(t, client, batchv1.JobComplete)
			created := cutoverJobCreateCounter(t, client)
			deps := &cutoverDeps{core: client, ns: cutoverTestNS}

			h.runCutover(context.Background(), deps, discoverSteps(t, deps, 2), operatorRetry)

			got := cutoverStatusData(t, client)
			if got["step.upstream-flip.result"] != "failed" || got["failedStep"] != cutoverStepUpstreamFlip {
				t.Errorf("result = %q, failedStep = %q; want the step failed: worker-1 has not switched", got["step.upstream-flip.result"], got["failedStep"])
			}
			if !strings.Contains(got["lastError"], "not proven local-only in every region") || !strings.Contains(got["lastError"], "(nodes with another ack: worker-1)") {
				t.Errorf("lastError = %q, want it to name worker-1", got["lastError"])
			}
			if got["step.upstream-flip.jobName"] != job.Name {
				t.Errorf("jobName = %q, want the ended Job %q", got["step.upstream-flip.jobName"], job.Name)
			}
			if n := sleeps(); n != ackWaitSleeps {
				t.Errorf("%d sleeps, want %d: the retry waits for the nodes until the deadline", n, ackWaitSleeps)
			}
			if n := created(cutoverStepUpstreamFlip); n != 0 {
				t.Errorf("%d new upstream-flip Jobs, want 0: the ended Job is not run again", n)
			}
			if n := created(stepAfterFlip); n != 0 {
				t.Errorf("%d Jobs of the next step, want 0: upstream-flip is not proven", n)
			}
			if got["cutoverComplete"] == "true" {
				t.Error("cutoverComplete = true, want false")
			}
		})
	}
}

// The node switches while the retry waits: the step is done with the one Job
// it had, the record says "running" until then, and the step ends when it is
// proven, not when its Job ended.
func TestCutoverRetry_EndedJobIsDoneOnceItsProofHolds(t *testing.T) {
	t.Setenv(envCutoverAckTolerance, "")
	job, objs := failedFlipObjects()
	h, client := fakeHandlerWithCutover(t, objs...)
	sleeps := ackClock(t, func(n int) {
		if n != 3 {
			return
		}
		got := cutoverStatusData(t, client)
		if got["step.upstream-flip.result"] != "running" || got["step.upstream-flip.finishedAt"] != "" {
			t.Errorf("during the proof: result = %q, finishedAt = %q; want running and no end", got["step.upstream-flip.result"], got["step.upstream-flip.finishedAt"])
		}
		ackNode(t, client)
	})
	installJobReactor(t, client, batchv1.JobComplete)
	created := cutoverJobCreateCounter(t, client)
	deps := &cutoverDeps{core: client, ns: cutoverTestNS}
	begun := time.Now().UTC().Truncate(time.Second)

	h.runCutover(context.Background(), deps, discoverSteps(t, deps, 2), false)

	got := cutoverStatusData(t, client)
	if got["step.upstream-flip.result"] != "success" || got["cutoverComplete"] != "true" {
		t.Fatalf("result = %q, cutoverComplete = %q; want done; lastError=%q", got["step.upstream-flip.result"], got["cutoverComplete"], got["lastError"])
	}
	if n := sleeps(); n != 3 {
		t.Errorf("%d sleeps, want 3: the step is done on the first read after worker-1 switched", n)
	}
	if got["step.upstream-flip.jobName"] != job.Name || created(cutoverStepUpstreamFlip) != 0 {
		t.Errorf("jobName = %q, %d new Jobs; want the one ended Job %q", got["step.upstream-flip.jobName"], created(cutoverStepUpstreamFlip), job.Name)
	}
	if end, err := time.Parse(time.RFC3339, got["step.upstream-flip.finishedAt"]); err != nil || end.Before(begun) {
		t.Errorf("finishedAt = %q (%v), want the time of the proof, not before %s", got["step.upstream-flip.finishedAt"], err, begun)
	}
	if n := created(stepAfterFlip); n != 1 {
		t.Errorf("%d Jobs of the next step, want 1", n)
	}
}

// The proof of a retry covers every region: the failure names the region and
// the node of a follower that has not switched.
func TestCutoverRetry_EndedJobIsProvenInEveryRegion(t *testing.T) {
	h := ackHandler(t, twoRegions)
	sec := follower(h, pivotDS(3), statusCM(registrypivot.FollowerStatusName, oneNodeStillV2))
	ackClock(t, nil)
	stepCM := makeCutoverStepCM("cutover-step-05-upstream-flip", cutoverStepUpstreamFlip, 3, cutoverModeJob, minimalPodSpecYAML, "")
	client := fakek8s.NewSimpleClientset(stepCM, pivotDS(3), localOnlyStatusCM(allLocalOnly), sec, completedJobForStep(cutoverStepUpstreamFlip))
	step, err := parseCutoverStep(*stepCM)
	if err != nil {
		t.Fatal(err)
	}
	err = h.runCutoverStep(context.Background(), &cutoverDeps{core: client, ns: cutoverTestNS}, step, time.Now().Unix(), false, false)
	if err == nil || !strings.Contains(err.Error(), "region region-b: 2 of 3 nodes acked local-only") || !strings.Contains(err.Error(), "(nodes with another ack: worker-1)") {
		t.Fatalf("want a failure naming region-b and worker-1, got %v", err)
	}
	if got := cutoverStatusData(t, client)["step.upstream-flip.result"]; got == "success" {
		t.Error("step.upstream-flip.result = success: region-b is not proven")
	}
}

// The replica that drives stops in the middle of the proof: the step stays
// "running", and the replica that takes the lease waits for the nodes again
// instead of reading the ended Job as the step's success.
func TestCutoverResume_StoppedInTheMiddleOfAProofIsProvenAgain(t *testing.T) {
	t.Setenv(envCutoverAckTolerance, "")
	t.Setenv(envCutoverEngineHolder, "replica-a")
	status := localOnlyStatusCM(oneNodeStillV2)
	h, client := fakeHandlerWithCutover(t, append(flipChainStepCMs(), pivotDS(3), status)...)
	sleeps := ackClock(t, func(n int) {
		switch n {
		case 2: // the drain hook of the first replica
			h.cutoverEngineMu.Lock()
			cancel := h.cutoverEngineCancel
			h.cutoverEngineMu.Unlock()
			cancel()
		case 5:
			if got := cutoverStatusData(t, client)["step.upstream-flip.result"]; got != "running" {
				t.Errorf("during the second proof: result = %q, want running", got)
			}
			ackNode(t, client)
		}
	})
	installJobReactor(t, client, batchv1.JobComplete)
	created := cutoverJobCreateCounter(t, client)
	deps := &cutoverDeps{core: client, ns: cutoverTestNS}

	h.runCutover(context.Background(), deps, discoverSteps(t, deps, 2), false)
	got := cutoverStatusData(t, client)
	if got["step.upstream-flip.result"] != "running" || got["failedStep"] != "" {
		t.Fatalf("after the first replica stopped: result = %q, failedStep = %q; want running and no failure", got["step.upstream-flip.result"], got["failedStep"])
	}

	t.Setenv(envCutoverEngineHolder, "replica-b")
	successor := NewWithPDM(silentLogger(), &fakePDM{})
	successor.SetCutoverDepsFactory(func() (*cutoverDeps, error) { return deps, nil })
	successor.ResumeInterruptedCutover(context.Background())
	waitForCutoverEngineIdle(t, successor, 15*time.Second)

	got = cutoverStatusData(t, client)
	if n := sleeps(); n != 5 {
		t.Errorf("%d sleeps, want 5: the second replica waits until worker-1 has switched", n)
	}
	if got["step.upstream-flip.result"] != "success" || got["cutoverComplete"] != "true" {
		t.Errorf("result = %q, cutoverComplete = %q; want done; lastError=%q", got["step.upstream-flip.result"], got["cutoverComplete"], got["lastError"])
	}
	if n := created(cutoverStepUpstreamFlip); n != 1 {
		t.Errorf("%d upstream-flip Jobs, want the one of the first replica", n)
	}
}

// A step without a proof after its Job is done with its Job, and keeps the
// time its Job ended: the freshness checks of the mirror read that time.
func TestCutoverRetry_EndedJobOfAStepWithoutAProofKeepsItsEnd(t *testing.T) {
	ended := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	stepCM := makeCutoverStepCM("cutover-step-07-parent-release", stepAfterFlip, 1, cutoverModeJob, minimalPodSpecYAML, "")
	h, client := fakeHandlerWithCutover(t, stepCM,
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cutoverStatusConfigMapName(), Namespace: cutoverTestNS}, Data: map[string]string{}},
		completeJobAt(stepAfterFlip, ended.Add(-5*time.Minute), ended))
	step, err := parseCutoverStep(*stepCM)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.runCutoverStep(context.Background(), &cutoverDeps{core: client, ns: cutoverTestNS}, step, time.Now().Unix(), false, false); err != nil {
		t.Fatal(err)
	}
	got := cutoverStatusData(t, client)
	if got["step.parent-release.result"] != "success" || got["step.parent-release.startedAt"] != "2026-12-16T07:55:00Z" || got["step.parent-release.finishedAt"] != "2026-12-16T08:00:00Z" {
		t.Errorf("result = %q, startedAt = %q, finishedAt = %q; want success with the times of the Job",
			got["step.parent-release.result"], got["step.parent-release.startedAt"], got["step.parent-release.finishedAt"])
	}
}

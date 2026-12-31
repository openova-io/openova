// SOV-685: the end of the cutover is written only when every node of every
// region is in the final state, whatever an earlier run recorded and wherever
// an earlier engine stopped.
package handler

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/registrypivot"
)

// pivotChainStepCMs is the chain from the pivot of the nodes to the release.
func pivotChainStepCMs() []k8sruntime.Object {
	return append([]k8sruntime.Object{
		makeCutoverStepCM("cutover-step-04-registry-pivot", cutoverStepRegistryPivot, 2, cutoverModeDaemonSetWait, "", registrypivot.DaemonSetName),
	}, flipChainStepCMs()...)
}

// An older engine recorded upstream-flip as done while worker-1 had not
// switched. The step is proven before the next one starts, so the parent's
// access does not end on a record alone; once the node has switched, the
// repetition ends the cutover with the Job the step had.
func TestCutover_StepRecordedAsDoneWithoutItsProofIsProvenAgain(t *testing.T) {
	t.Setenv(envCutoverAckTolerance, "")
	ackClock(t, nil)
	status := localOnlyStatusCM(oneNodeStillV2)
	status.Data["cutoverStartedAt"] = "2026-12-16T00:00:00Z"
	status.Data["step.registry-pivot.result"] = "success"
	status.Data["step.upstream-flip.result"] = "success"
	h, client := fakeHandlerWithCutover(t, append(pivotChainStepCMs(), pivotDS(3), status, completedJobForStep(cutoverStepUpstreamFlip))...)
	installJobReactor(t, client, batchv1.JobComplete)
	created := cutoverJobCreateCounter(t, client)
	deps := &cutoverDeps{core: client, ns: cutoverTestNS}

	h.runCutover(context.Background(), deps, discoverSteps(t, deps, 3), false)
	got := cutoverStatusData(t, client)
	if got["failedStep"] != cutoverStepUpstreamFlip || got["step.upstream-flip.result"] != "failed" || !strings.Contains(got["lastError"], "(nodes with another ack: worker-1)") {
		t.Errorf("failedStep = %q, result = %q, lastError = %q; want upstream-flip failed, naming worker-1", got["failedStep"], got["step.upstream-flip.result"], got["lastError"])
	}
	if n := created(stepAfterFlip); n != 0 || got["cutoverComplete"] == "true" {
		t.Errorf("%d Jobs of the next step, cutoverComplete = %q; want neither while worker-1 has not switched", n, got["cutoverComplete"])
	}

	ackNode(t, client)
	h.runCutover(context.Background(), deps, discoverSteps(t, deps, 3), false)
	got = cutoverStatusData(t, client)
	if got["cutoverComplete"] != "true" || got["step.upstream-flip.result"] != "success" {
		t.Errorf("after worker-1 switched: cutoverComplete = %q, result = %q; want done; lastError = %q", got["cutoverComplete"], got["step.upstream-flip.result"], got["lastError"])
	}
	if flips, next := created(cutoverStepUpstreamFlip), created(stepAfterFlip); flips != 0 || next != 1 {
		t.Errorf("%d new upstream-flip Jobs and %d of the next step, want 0 and 1", flips, next)
	}
}

// Every step was proven, then a node changes while the last step runs: one
// joins that never answers, or one goes back to an earlier state. The end check
// asks the nodes, not the record, and tolerates no laggard.
func TestCutover_EndAsksEveryNodeForTheFinalState(t *testing.T) {
	configMaps := corev1.SchemeGroupVersion.WithResource("configmaps")
	for name, tc := range map[string]struct {
		change func(k8stracker clienttesting.ObjectTracker) error
		want   string
	}{
		"a node joins and never answers": {
			change: func(tr clienttesting.ObjectTracker) error {
				return tr.Add(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-3"}})
			},
			want: "3 of 4 nodes acked local-only in " + cutoverTestNS + "/" + cutoverStatusConfigMapName() + " (nodes that never answered: worker-3)",
		},
		"a node is back at an earlier state": {
			change: func(tr clienttesting.ObjectTracker) error {
				o, err := tr.Get(configMaps, cutoverTestNS, cutoverStatusConfigMapName())
				if err != nil {
					return err
				}
				cm := o.(*corev1.ConfigMap).DeepCopy()
				cm.Data["node.worker-1.registriesYaml"] = registrypivot.AckV2
				return tr.Update(configMaps, cm, cutoverTestNS)
			},
			want: "2 of 3 nodes acked local-only in " + cutoverTestNS + "/" + cutoverStatusConfigMapName() + " (nodes with another ack: worker-1)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(envCutoverAckTolerance, "1")
			sleeps := ackClock(t, nil)
			h, client := fakeHandlerWithCutover(t, append(pivotChainStepCMs(), pivotDS(3), localOnlyStatusCM(allLocalOnly))...)
			ob, store := newFakeOpenbao(t)
			h.openbao = ob
			installJobReactor(t, client, batchv1.JobComplete)
			client.PrependReactor("create", "jobs", func(a clienttesting.Action) (bool, k8sruntime.Object, error) {
				if strings.Contains(a.(clienttesting.CreateAction).GetObject().(*batchv1.Job).Name, stepAfterFlip) {
					// The fake client is locked while a reactor runs: use its store.
					if err := tc.change(client.Tracker()); err != nil {
						t.Error(err)
					}
				}
				return false, nil, nil
			})
			deps := &cutoverDeps{core: client, ns: cutoverTestNS}

			h.runCutover(context.Background(), deps, discoverSteps(t, deps, 3), false)

			got := cutoverStatusData(t, client)
			if got["step.parent-release.result"] != "success" {
				t.Fatalf("the last step is %q (%s), want every step done before the end check", got["step.parent-release.result"], got["lastError"])
			}
			if got["cutoverComplete"] == "true" || store.hasCutoverSeal() {
				t.Error("the cutover is written as complete: one node is not in the final state")
			}
			if got["failedStep"] != cutoverStepRegistryPivot || !strings.Contains(got["lastError"], tc.want) {
				t.Errorf("failedStep = %q, lastError = %q; want %q naming %q", got["failedStep"], got["lastError"], cutoverStepRegistryPivot, tc.want)
			}
			if n := sleeps(); n != ackWaitSleeps {
				t.Errorf("%d sleeps, want %d: the end check waits for the node until its deadline", n, ackWaitSleeps)
			}
		})
	}
}

// The engine stops after the copy into the local registry is recorded as done
// and before it asks the nodes for the local files. The replica that takes over
// skips the copy and asks them, so the nodes switch and the cutover ends well.
func TestCutover_StoppedBetweenTheCopyAndTheSwitchOfTheNodes(t *testing.T) {
	t.Setenv(envCutoverAckTolerance, "")
	t.Setenv(envCutoverEngineHolder, "replica-a")
	ackClock(t, nil)
	status := localOnlyStatusCM(allLocalOnly)
	status.Data["registriesYamlActive"] = "v1"
	h, client := fakeHandlerWithCutover(t, append(pivotChainStepCMs(), pivotDS(3), status,
		makeCutoverStepCM("cutover-step-03-harbor-prewarm", cutoverStepHarborPrewarm, 1, cutoverModeJob, minimalPodSpecYAML, ""))...)
	installJobReactor(t, client, batchv1.JobComplete)
	created := cutoverJobCreateCounter(t, client)
	stopped := false
	client.PrependReactor("patch", "configmaps", func(a clienttesting.Action) (bool, k8sruntime.Object, error) {
		if stopped || !bytes.Contains(a.(clienttesting.PatchAction).GetPatch(), []byte(`"registriesYamlActive":"v2"`)) {
			return false, nil, nil
		}
		stopped = true
		h.cutoverEngineMu.Lock()
		cancel := h.cutoverEngineCancel
		h.cutoverEngineMu.Unlock()
		cancel()
		return true, nil, context.Canceled
	})
	deps := &cutoverDeps{core: client, ns: cutoverTestNS}

	h.runCutover(context.Background(), deps, discoverSteps(t, deps, 4), false)
	got := cutoverStatusData(t, client)
	if !stopped || got["step.harbor-prewarm.result"] != "success" || got["registriesYamlActive"] != "v1" || got["failedStep"] != "" {
		t.Fatalf("after the stop (%v): harbor-prewarm = %q, registriesYamlActive = %q, failedStep = %q; want the copy done, the nodes not asked, no failure",
			stopped, got["step.harbor-prewarm.result"], got["registriesYamlActive"], got["failedStep"])
	}

	t.Setenv(envCutoverEngineHolder, "replica-b")
	successor := NewWithPDM(silentLogger(), &fakePDM{})
	successor.SetCutoverDepsFactory(func() (*cutoverDeps, error) { return deps, nil })
	successor.ResumeInterruptedCutover(context.Background())
	waitForCutoverEngineIdle(t, successor, 15*time.Second)

	got = cutoverStatusData(t, client)
	if got["registriesYamlActive"] != "v2" || got["cutoverComplete"] != "true" {
		t.Errorf("registriesYamlActive = %q, cutoverComplete = %q; want the nodes asked and the cutover done; lastError = %q", got["registriesYamlActive"], got["cutoverComplete"], got["lastError"])
	}
	jobs := []int{created(cutoverStepHarborPrewarm), created(cutoverStepUpstreamFlip), created(stepAfterFlip)}
	if !slices.Equal(jobs, []int{1, 1, 1}) {
		t.Errorf("Jobs of the copy, the flip and the release: %v, want one each", jobs)
	}
}

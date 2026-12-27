package handler

import (
	"context"
	"errors"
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
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/wayback"
)

// resumeWithARunningStep restarts the engine while the Job of inFlight runs, with
// the way back asked for, and returns the status after the engine has ended.
func resumeWithARunningStep(t *testing.T, inFlight string) map[string]string {
	t.Helper()
	t.Setenv(envCutoverStepTimeout, "2s")
	t.Setenv("CATALYST_CONFIGURED_REGIONS", "one-region")
	now := time.Now().UTC().Truncate(time.Second)
	data := map[string]string{
		"cutoverComplete": "false", "cutoverStartedAt": now.Add(-time.Hour).Format(time.RFC3339),
		"cutoverLastAttemptStartedAt": now.Add(-time.Hour).Format(time.RFC3339),
		"phase":                       "HandedOver", "registriesYamlActive": "v1", "node.cp-1.registriesYaml": "v1",
		"step.harbor-prewarm.result":      "success",
		"step.registry-pivot.result":      "success",
		"step." + inFlight + ".result":    "running",
		"step." + inFlight + ".startedAt": now.Add(-5 * time.Minute).Format(time.RFC3339),
		"step." + inFlight + ".jobName":   "cutover-" + inFlight + "-1786667826",
		wayback.RequestKey:                "requested",
	}
	if inFlight == "parent-release" {
		data["step.upstream-flip.result"] = "success"
		data["step.ownership-pivot.result"] = "success"
		if why := wayback.Refusal(data); why == "" {
			t.Fatal("fixture: the release is running, so the way back must be refused")
		}
	}
	flipPod := strings.ReplaceAll(minimalPodSpecYAML, "name: cutover-step", "name: upstream-flip")
	objs := []k8sruntime.Object{
		makeCutoverStepCM("cutover-step-03-harbor-prewarm", cutoverStepHarborPrewarm, 1, cutoverModeJob, minimalPodSpecYAML, ""),
		makeCutoverStepCM("cutover-step-04-registry-pivot", cutoverStepRegistryPivot, 2, cutoverModeDaemonSetWait, "", registrypivot.DaemonSetName),
		makeCutoverStepCM("cutover-step-05-upstream-flip", cutoverStepUpstreamFlip, 3, cutoverModeJob, flipPod, ""),
		makeCutoverStepCM("cutover-step-06-ownership-pivot", "ownership-pivot", 4, cutoverModeJob, minimalPodSpecYAML, ""),
		makeCutoverStepCM("cutover-step-07-parent-release", "parent-release", 5, cutoverModeJob, minimalPodSpecYAML, ""),
		pivotDS(1), runningJobAt(inFlight, now.Add(-5*time.Minute)),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cutoverTestNS}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cutoverStatusConfigMapName(), Namespace: cutoverTestNS}, Data: data},
	}
	h, client := fakeHandlerWithCutover(t, objs...)
	ob, _ := newFakeOpenbao(t)
	h.openbao = ob
	installJobReactor(t, client, batchv1.JobComplete)
	backWhileRunning := false
	client.PrependReactor("create", "jobs", func(a clienttesting.Action) (bool, k8sruntime.Object, error) {
		job := a.(clienttesting.CreateAction).GetObject().(*batchv1.Job)
		if slices.Contains(job.Spec.Template.Spec.Containers[0].Args, "--back") {
			o, err := client.Tracker().Get(batchv1.SchemeGroupVersion.WithResource("jobs"), cutoverTestNS, "cutover-"+inFlight+"-1786667826")
			if err == nil && len(o.(*batchv1.Job).Status.Conditions) == 0 {
				backWhileRunning = true
			}
		}
		return false, nil, nil
	})
	h.ResumeInterruptedCutover(context.Background())
	waitForCutoverEngineIdle(t, h, 60*time.Second)
	got := cutoverStatusOf(t, client)
	if backWhileRunning {
		t.Errorf("the way back ran while the Job of %s was still running", inFlight)
	}
	return got
}

func TestCutover_WayBackWaitsForTheRunningFlip(t *testing.T) {
	got := resumeWithARunningStep(t, cutoverStepUpstreamFlip)
	if !wayback.Failed(got) || !strings.Contains(got["lastError"], "upstream-flip still runs") {
		t.Errorf("wayBack %q, failedStep %q, lastError %q", got[wayback.RequestKey], got["failedStep"], got["lastError"])
	}
}

func TestCutover_WayBackEndsWhereTheReleaseRuns(t *testing.T) {
	if got := resumeWithARunningStep(t, "parent-release"); got[wayback.RequestKey] != "" {
		t.Errorf("the request is %q, want it withdrawn", got[wayback.RequestKey])
	}
}

// The retry of one step after a finished way back.
func TestCutover_NoStepRetryAfterAWayBack(t *testing.T) {
	t.Setenv("CATALYST_CONFIGURED_REGIONS", "one-region")
	objs := []k8sruntime.Object{
		makeCutoverStepCM("cutover-step-06-ownership-pivot", "ownership-pivot", 1, cutoverModeJob, minimalPodSpecYAML, ""),
		makeCutoverStepCM("cutover-step-08-egress", "last", 2, cutoverModeJob, minimalPodSpecYAML, ""),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cutoverStatusConfigMapName(), Namespace: cutoverTestNS},
			Data: map[string]string{"cutoverComplete": "false", "phase": "HandedOver", "wayBack": "done"}},
	}
	h, client := fakeHandlerWithCutover(t, objs...)
	ob, _ := newFakeOpenbao(t)
	h.openbao = ob
	installJobReactor(t, client, batchv1.JobFailed)
	if _, err := h.retryCutoverStep(context.Background(), "ownership-pivot"); err != nil {
		if !errors.Is(err, errNotDirectlyRetryable) {
			t.Errorf("refused with %v", err)
		}
		return
	}
	waitForCutoverEngineIdle(t, h, 30*time.Second)
	got := cutoverStatusOf(t, client)
	js, _ := client.BatchV1().Jobs(cutoverTestNS).List(context.Background(), metav1.ListOptions{})
	t.Errorf("the chain started: %d Jobs, startedAt %q, wayBack %q; the way back now answers %q", len(js.Items), got["cutoverStartedAt"], got["wayBack"], wayback.Refusal(got))
}

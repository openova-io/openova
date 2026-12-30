package operations

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// hardenWorld is a world with the patch policy "monthly" naming the baseline ref (none
// when ref is empty), the baseline "nodes" in the given mode, the scan policies "nodes"
// (profile hardening, selecting the virtual machines) and "after-patch" (the same, with
// the trigger patch-finished), and the patch run "p1" of vm1.
func hardenWorld(t *testing.T, ref, mode string) *world {
	t.Helper()
	policy := map[string]interface{}{}
	if ref != "" {
		policy["hardeningBaselineRef"] = map[string]interface{}{"name": ref}
	}
	nodes := policySpec("", v1alpha1.ProfileHardening)
	nodes["machineSelector"] = map[string]interface{}{"matchLabels": map[string]interface{}{v1alpha1.LabelClass: v1alpha1.ClassVirtualMachine}}
	after := policySpec("", v1alpha1.ProfileHardening)
	after["machineSelector"] = nodes["machineSelector"]
	after["triggers"] = []interface{}{v1alpha1.TriggerPatchFinished}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: NodeServiceAccount, Namespace: jobNS},
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "pull"}}}
	objects := append(patchObjects(policy, "vm1"), scanPolicy(ns, nodes), object(v1alpha1.ScanPolicyKind, ns, "after-patch", map[string]interface{}{"spec": after}), sa,
		patchRun("p1", map[string]interface{}{"targets": []interface{}{ns + "/vm1"}}, nil))
	w := newWorld(t, nil, objects...)
	if mode != "" {
		w.setBaseline(mode, "mode")
	}
	return w
}

// setBaseline sets one field of the spec of the baseline "nodes".
func (w *world) setBaseline(value interface{}, fields ...string) {
	w.t.Helper()
	u := newObject(v1alpha1.HardeningBaselineKind)
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "nodes"}, u); err != nil {
		w.t.Fatal(err)
	}
	if err := unstructured.SetNestedField(u.Object, value, append([]string{"spec"}, fields...)...); err != nil {
		w.t.Fatal(err)
	}
	if err := w.c.Update(context.Background(), u); err != nil {
		w.t.Fatal(err)
	}
}

// patchJob reconciles the run p1 until the patch Job of vm1 exists and returns it.
func (w *world) patchJob() *batchv1.Job {
	w.t.Helper()
	for range 3 {
		reconcileRun(w.t, w, ns, "p1")
		job := &batchv1.Job{}
		if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: jobNS, Name: PatchJobName(ns + "/vm1")}, job); err == nil {
			return job
		}
	}
	w.t.Fatalf("no patch Job; targets %+v", runIn(w.t, w, ns, "p1").Status.Targets)
	return nil
}

func names(cs []corev1.Container) []string {
	out := []string{}
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return out
}

func deadlineOf(job *batchv1.Job) int64 {
	if job.Spec.ActiveDeadlineSeconds == nil {
		return 0
	}
	return *job.Spec.ActiveDeadlineSeconds
}

func TestPatchJobAppliesTheBaselineOnlyInTheModeEnforce(t *testing.T) {
	job := hardenWorld(t, "nodes", v1alpha1.HardeningModeEnforce).patchJob()
	spec := job.Spec.Template.Spec
	if !slices.Equal(names(spec.InitContainers), []string{runner.TaskPatch}) || !slices.Equal(names(spec.Containers), []string{runner.TaskHarden}) {
		t.Fatalf("init containers %v, containers %v; want the patch first, then harden", names(spec.InitContainers), names(spec.Containers))
	}
	// The Job holds the patch, at most 60 minutes for the updates and 15 for the reboot,
	// and then the remediation, at most 20 minutes for each of the two commands that
	// install the scanner and 20 for the remediating evaluation.
	if d := deadlineOf(job); d != PatchHardenDeadlineSeconds || time.Duration(d)*time.Second < 135*time.Minute {
		t.Fatalf("deadline %d s; want %d s, at least the 75 minutes of the patch and the 60 of the remediation", d, PatchHardenDeadlineSeconds)
	}
	cfg, err := runner.ParseArgs(spec.Containers[0].Args)
	if err != nil || cfg.Task != runner.TaskHarden || cfg.Mode != runner.ModeSSH || cfg.ProfileID != profile {
		t.Fatalf("harden args %q: %+v, %v; want the task harden over SSH with the baseline's profile", spec.Containers[0].Args, cfg, err)
	}
	if rules := []string{"xccdf_org.ssgproject.content_rule_a", "xccdf_org.ssgproject.content_rule_b"}; cfg.ContentRelease != "0.1.82" || !slices.Equal(cfg.DisabledRules, rules) {
		t.Fatalf("harden content release %q, disabled rules %q; want the baseline's 0.1.82 and %q", cfg.ContentRelease, cfg.DisabledRules, rules)
	}
	harden := spec.Containers[0]
	if harden.SecurityContext == nil || harden.SecurityContext.ReadOnlyRootFilesystem == nil || !*harden.SecurityContext.ReadOnlyRootFilesystem {
		t.Fatalf("the harden container's root filesystem is writable: %+v", harden.SecurityContext)
	}
	for _, tc := range []struct{ name, ref, mode, osVersion string }{
		{"audit", "nodes", v1alpha1.HardeningModeAudit, ""},
		{"default mode", "nodes", "", ""},
		{"no baseline", "", v1alpha1.HardeningModeEnforce, ""},
		{"no profile for the machine's release", "nodes", v1alpha1.HardeningModeEnforce, "24.04"},
	} {
		w := hardenWorld(t, tc.ref, tc.mode)
		if tc.osVersion != "" {
			w.setBaseline([]interface{}{map[string]interface{}{"osFamily": "ubuntu", "osVersion": tc.osVersion, "profileId": profile}}, "profiles")
		}
		job := w.patchJob()
		spec := job.Spec.Template.Spec
		if len(spec.InitContainers) != 0 || !slices.Equal(names(spec.Containers), []string{runner.TaskPatch}) {
			t.Errorf("%s: init containers %v, containers %v; want the patch alone", tc.name, names(spec.InitContainers), names(spec.Containers))
		}
		if d := deadlineOf(job); d != JobDeadlineSeconds {
			t.Errorf("%s: deadline %d s; want the %d s of a Job of one task", tc.name, d, JobDeadlineSeconds)
		}
	}
}

func TestPatchTargetIsRefusedWhenTheBaselineIsMissing(t *testing.T) {
	w := hardenWorld(t, "absent", v1alpha1.HardeningModeEnforce)
	for range 3 {
		reconcileRun(t, w, ns, "p1")
	}
	run := runIn(t, w, ns, "p1")
	if len(run.Status.Targets) != 1 || run.Status.Targets[0].Outcome != string(runresult.Refused) || run.Status.Targets[0].Message != MessageBaselineNotFound {
		t.Fatalf("targets %+v; want vm1 refused with %s", run.Status.Targets, MessageBaselineNotFound)
	}
	if jobs := w.jobs(); len(jobs) != 0 {
		t.Fatalf("%d Jobs; want none", len(jobs))
	}
}

// endPatch ends the patch Job of vm1 with a Pod whose patch init container and harden
// container ended with the given documents (an empty one did not run), each with the exit
// code the runner gives it: 0 for a task that succeeded, 1 otherwise. The Job is complete
// when every container exited with 0 and failed otherwise.
func (w *world) endPatch(job *batchv1.Job, patch, harden string) {
	w.t.Helper()
	condition := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
	ended := func(name, message string) corev1.ContainerStatus {
		state := &corev1.ContainerStateTerminated{Message: message, FinishedAt: metav1.NewTime(w.now)}
		if !succeeded(runresult.OrNoResult([]byte(message)).Outcome) {
			state.ExitCode = 1
			condition = batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}
		}
		return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{Terminated: state}}
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-x", Namespace: jobNS, Labels: map[string]string{LabelJobName: job.Name}}}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{ended(runner.TaskPatch, patch)}
	if harden != "" {
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{ended(runner.TaskHarden, harden)}
	}
	w.endJob(job, condition, pod)
}

// endJob gives the patch Job of vm1 the condition, creates its Pod unless it is nil, and
// reconciles the run p1.
func (w *world) endJob(job *batchv1.Job, condition batchv1.JobCondition, pod *corev1.Pod) {
	w.t.Helper()
	job.Status.Conditions = []batchv1.JobCondition{condition}
	if err := w.c.Status().Update(context.Background(), job); err != nil {
		w.t.Fatal(err)
	}
	if pod != nil {
		if err := w.c.Create(context.Background(), pod); err != nil {
			w.t.Fatal(err)
		}
	}
	reconcileRun(w.t, w, ns, "p1")
}

// appliedRuns returns the policies of the scan runs started because the remediation ran,
// sorted.
func (w *world) appliedRuns() []string {
	w.t.Helper()
	out := []string{}
	for _, r := range runsIn(w.t, w, ns) {
		if r.Spec.Reason == ReasonHardeningApplied {
			if r.Spec.Kind != v1alpha1.RunKindScan || !slices.Equal(r.Spec.Targets, []string{ns + "/vm1"}) || r.Spec.RequestedBy != v1alpha1.RequestedByController {
				w.t.Errorf("hardening scan run %+v; want a scan of vm1 by the controller", r.Spec)
			}
			out = append(out, r.Spec.PolicyRef.Name)
		}
	}
	slices.Sort(out)
	return out
}

func TestRemediationThatRanStartsAHardeningScan(t *testing.T) {
	ctx := context.Background()
	patched := encode(t, runresult.Document{Outcome: runresult.Succeeded, Completed: true, Patch: &runresult.Patch{}})
	w := hardenWorld(t, "nodes", v1alpha1.HardeningModeEnforce)
	w.endPatch(w.patchJob(), patched, encode(t, runresult.Document{Outcome: runresult.Succeeded, Completed: true,
		Evidence: []runresult.Evidence{{Kind: runner.KindHardenResults, Key: ns + "/vm1/p1/" + runner.FileHardenResults, SHA256: "aa"}}}))
	if o := outcomesOf(runIn(t, w, ns, "p1"))[ns+"/vm1"]; o != string(runresult.Succeeded) {
		t.Fatalf("vm1 %q; want %s", o, runresult.Succeeded)
	}
	if got := w.appliedRuns(); !slices.Equal(got, []string{"nodes"}) {
		t.Fatalf("hardening scans of the policies %v; want nodes alone (after-patch scans at the end of the run)", got)
	}
	// The scans are started again by a reconcile that collects the target once more: each
	// policy keeps its one run of the remediation.
	if err := w.runs.hardeningApplied(ctx, runIn(t, w, ns, "p1"), w.machine("vm1"), true); err != nil {
		t.Fatal(err)
	}
	if got := w.appliedRuns(); !slices.Equal(got, []string{"nodes"}) {
		t.Fatalf("hardening scans %v after they were started again; want the one of nodes", got)
	}

	// A remediation that ran and did not end well, or was cut, may have changed the machine:
	// the target does not succeed, and every hardening policy scans it, the one with the
	// trigger patch-finished too, as the end of the run scans only the targets that succeeded.
	both := []string{"after-patch", "nodes"}
	for _, tc := range []struct {
		name, harden string
		outcome      runresult.Outcome
		message      string
	}{
		{"no results file", encode(t, runresult.Document{Outcome: runresult.Succeeded, Completed: true}), runresult.Failed, MessageNoResultsFile},
		{"oscap failed", encode(t, runresult.Document{Outcome: runresult.Failed, Message: "oscap ended with 1"}), runresult.Failed, "oscap ended with 1"},
		{"cut by the runner's budget", encode(t, runresult.Document{Outcome: runresult.Timeout, Message: "oscap timed out"}), runresult.Timeout, "oscap timed out"},
		{"session dropped", encode(t, runresult.Document{Outcome: runresult.Unreachable, Message: "the session ended"}), runresult.Unreachable, "the session ended"},
		{"cancelled", encode(t, runresult.Document{Outcome: runresult.Cancelled, Message: "cancelled during oscap"}), runresult.Cancelled, "cancelled during oscap"},
	} {
		w = hardenWorld(t, "nodes", v1alpha1.HardeningModeEnforce)
		w.endPatch(w.patchJob(), patched, tc.harden)
		target := runIn(t, w, ns, "p1").Status.Targets[0]
		if target.Outcome != string(tc.outcome) || !strings.Contains(target.Message, runner.TaskHarden+": "+tc.message) {
			t.Errorf("%s: vm1 %q %q; want %s with %s", tc.name, target.Outcome, target.Message, tc.outcome, tc.message)
		}
		if got := w.appliedRuns(); !slices.Equal(got, both) {
			t.Errorf("%s: hardening scans %v; want %v", tc.name, got, both)
		}
	}

	// At the deadline the Pod is gone with the states of its containers: the remediation
	// may have run.
	w = hardenWorld(t, "nodes", v1alpha1.HardeningModeEnforce)
	w.endJob(w.patchJob(), batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonDeadlineExceeded}, nil)
	if o := outcomesOf(runIn(t, w, ns, "p1"))[ns+"/vm1"]; o != string(runresult.Timeout) {
		t.Fatalf("vm1 %q at the deadline; want %s", o, runresult.Timeout)
	}
	if got := w.appliedRuns(); !slices.Equal(got, both) {
		t.Fatalf("hardening scans %v at the deadline; want %v", got, both)
	}

	// A refused remediation changed nothing: it refuses before it logs in.
	w = hardenWorld(t, "nodes", v1alpha1.HardeningModeEnforce)
	w.endPatch(w.patchJob(), patched, encode(t, runresult.Document{Outcome: runresult.Refused, Message: "no-pinned-host-key"}))
	if o := outcomesOf(runIn(t, w, ns, "p1"))[ns+"/vm1"]; o != string(runresult.Refused) {
		t.Fatalf("vm1 %q; want %s", o, runresult.Refused)
	}
	if got := w.appliedRuns(); len(got) != 0 {
		t.Fatalf("hardening scans %v after a refusal; want none", got)
	}

	// A failed patch: the harden container never started, and only the patch is reported.
	w = hardenWorld(t, "nodes", v1alpha1.HardeningModeEnforce)
	w.endPatch(w.patchJob(), encode(t, runresult.Document{Outcome: runresult.Failed, Completed: true, Message: "apt failed"}), "")
	target := runIn(t, w, ns, "p1").Status.Targets[0]
	if target.Outcome != string(runresult.Failed) || strings.Contains(target.Message, runner.TaskHarden+":") || !strings.Contains(target.Message, "apt failed") {
		t.Fatalf("vm1 %q %q; want Failed with the patch's message alone", target.Outcome, target.Message)
	}
	if got := w.appliedRuns(); len(got) != 0 {
		t.Fatalf("hardening scans %v; want none", got)
	}
}

// The scans after a remediation are those of the hardening policies that select the
// machine: in the machine's namespace, and in the platform's when the policy covers the
// machine's namespace; a policy without the profile hardening, whose selector does not
// match, or of another namespace starts none.
func TestHardeningScansCoverTheMachinesNamespaceAndThePlatforms(t *testing.T) {
	ctx := context.Background()
	vms := map[string]interface{}{"matchLabels": map[string]interface{}{v1alpha1.LabelClass: v1alpha1.ClassVirtualMachine}}
	spec := func(selector map[string]interface{}, profiles []interface{}, extra map[string]interface{}) map[string]interface{} {
		s := policySpec("", profiles...)
		s["machineSelector"] = selector
		for k, v := range extra {
			s[k] = v
		}
		return map[string]interface{}{"spec": s}
	}
	hardening := []interface{}{v1alpha1.ProfileHardening}
	teamA := map[string]interface{}{"namespaces": []interface{}{"team-a"}}
	machine := vmObject("vm2", nil)
	machine.SetNamespace("team-a")
	w := newWorld(t, nil, machine,
		object(v1alpha1.ScanPolicyKind, "team-a", "own", spec(vms, hardening, nil)),
		object(v1alpha1.ScanPolicyKind, "team-a", "inventory", spec(vms, []interface{}{v1alpha1.ProfileInventory}, nil)),
		object(v1alpha1.ScanPolicyKind, "team-a", "servers", spec(map[string]interface{}{"matchLabels": map[string]interface{}{v1alpha1.LabelClass: "bare-metal"}}, hardening, nil)),
		object(v1alpha1.ScanPolicyKind, ns, "platform", spec(vms, hardening, teamA)),
		object(v1alpha1.ScanPolicyKind, ns, "platform-own", spec(vms, hardening, nil)),
		object(v1alpha1.ScanPolicyKind, ns, "after-patch", spec(vms, hardening, map[string]interface{}{"namespaces": teamA["namespaces"], "triggers": []interface{}{v1alpha1.TriggerPatchFinished}})),
		object(v1alpha1.ScanPolicyKind, "team-b", "other", spec(vms, hardening, nil)),
	)
	m, err := v1alpha1.MachineFromUnstructured(machine)
	if err != nil {
		t.Fatal(err)
	}
	run := &v1alpha1.MachineRun{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "p1"}}
	scans := func() []string {
		out := []string{}
		for _, namespace := range []string{"team-a", ns, "team-b"} {
			for _, r := range runsIn(t, w, namespace) {
				if r.Spec.Reason != ReasonHardeningApplied {
					continue
				}
				if r.Spec.Kind != v1alpha1.RunKindScan || !slices.Equal(r.Spec.Targets, []string{"team-a/vm2"}) {
					t.Errorf("hardening scan run %s/%s %+v; want a scan of team-a/vm2", namespace, r.Name, r.Spec)
				}
				out = append(out, namespace+"/"+r.Spec.PolicyRef.Name)
			}
		}
		slices.Sort(out)
		return out
	}
	if err := w.runs.hardeningApplied(ctx, run, m, true); err != nil {
		t.Fatal(err)
	}
	if got, want := scans(), []string{ns + "/platform", "team-a/own"}; !slices.Equal(got, want) {
		t.Fatalf("hardening scans %v of a target that succeeded; want %v", got, want)
	}
	if err := w.runs.hardeningApplied(ctx, run, m, false); err != nil {
		t.Fatal(err)
	}
	if got, want := scans(), []string{ns + "/after-patch", ns + "/platform", "team-a/own"}; !slices.Equal(got, want) {
		t.Fatalf("hardening scans %v of a target that did not succeed; want %v", got, want)
	}
}

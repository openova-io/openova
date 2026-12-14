package operations

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

func TestApprovedIgnoresTheRequester(t *testing.T) {
	rule := &v1alpha1.ApprovalRule{Required: true, Approvers: []string{"alice@example.com", "bob@example.com"}}
	run := func(by ...string) *v1alpha1.MachineRun {
		r := &v1alpha1.MachineRun{Spec: v1alpha1.MachineRunSpec{RequestedBy: "bob@example.com"}}
		for _, b := range by {
			r.Spec.Approvals = append(r.Spec.Approvals, v1alpha1.Approval{By: b})
		}
		return r
	}
	for _, c := range []struct {
		name string
		run  *v1alpha1.MachineRun
		rule *v1alpha1.ApprovalRule
		want bool
	}{
		{"no approval stays waiting", run(), rule, false},
		{"the requester's approval is ignored", run("bob@example.com"), rule, false},
		{"the requester's approval is ignored in another case", run(" BOB@Example.com "), rule, false},
		{"one who is no approver is ignored", run("mallory@example.com"), rule, false},
		{"an approver who did not ask approves", run("bob@example.com", "Alice@example.com"), rule, true},
		{"no rule needs no approval", run(), nil, true},
		{"a rule that does not require approval", run(), &v1alpha1.ApprovalRule{Approvers: []string{"alice@example.com"}}, true},
	} {
		if got := Approved(c.run, c.rule); got != c.want {
			t.Errorf("%s: Approved = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRingsBatchesAndSuccessPercent(t *testing.T) {
	rings := []v1alpha1.Ring{{Name: "canary", MatchLabels: map[string]string{"tier": "canary"}}, {Name: "rest", MatchLabels: map[string]string{"os": "linux"}}}
	for set, want := range map[string]string{"canary": "canary", "": "rest", "none": ""} {
		labels := map[string]string{"os": "linux", "tier": set}
		if set == "none" {
			labels = map[string]string{"os": "windows"}
		}
		if got := RingOf(rings, labels); got != want {
			t.Errorf("RingOf(%v) = %q, want %q", labels, got, want)
		}
	}
	outcomes := func(o ...runresult.Outcome) []v1alpha1.RunTarget {
		var out []v1alpha1.RunTarget
		for _, x := range o {
			out = append(out, v1alpha1.RunTarget{Outcome: string(x)})
		}
		return out
	}
	for _, c := range []struct {
		targets []v1alpha1.RunTarget
		percent int32
		want    bool
	}{
		{outcomes(runresult.Succeeded, runresult.NoChange), 100, true},
		{outcomes(runresult.Succeeded, runresult.Failed), 100, false},
		{outcomes(runresult.Succeeded, runresult.Failed), 50, true},
		{outcomes(runresult.Succeeded, runresult.WindowClosed, runresult.Cancelled), 50, false},
		{nil, 100, true},
	} {
		if got := RingPassed(c.targets, c.percent); got != c.want {
			t.Errorf("RingPassed(%v, %d) = %v, want %v", c.targets, c.percent, got, c.want)
		}
	}
	labelsOf := map[string]map[string]string{"a": {"rack": "1"}, "b": {"rack": "1"}, "c": {"rack": "2"}, "d": {}}
	for _, c := range []struct {
		waiting, running []string
		serialBy         string
		max              int
		want             []string
	}{
		{[]string{"a", "b", "c", "d"}, nil, "", 2, []string{"a", "b"}},
		{[]string{"b", "c", "d"}, []string{"a"}, "", 2, []string{"b"}},
		{[]string{"a", "b", "c", "d"}, nil, "rack", 5, []string{"a", "c", "d"}},
		{[]string{"b", "c"}, []string{"a"}, "rack", 5, []string{"c"}},
		{[]string{"a"}, []string{"b"}, "", 1, nil},
	} {
		if got := NextBatch(c.waiting, c.running, c.serialBy, labelsOf, c.max); !reflect.DeepEqual(got, c.want) {
			t.Errorf("NextBatch(%v, %v, %q, %d) = %v, want %v", c.waiting, c.running, c.serialBy, c.max, got, c.want)
		}
	}
}

// The window "nightly" is open every day from 00:00 to 06:00 UTC; t0 is 01:00.
func patchObjects(policy map[string]interface{}, machines ...string) []client.Object {
	window := object(v1alpha1.MaintenanceWindowKind, ns, "nightly", map[string]interface{}{"spec": map[string]interface{}{
		"timeZone": "UTC", "spans": []interface{}{map[string]interface{}{"days": []interface{}{"mo", "tu", "we", "th", "fr", "sa", "su"}, "start": "00:00", "duration": "6h"}},
	}})
	spec := map[string]interface{}{
		"machineSelector": map[string]interface{}{"matchLabels": map[string]interface{}{v1alpha1.LabelClass: v1alpha1.ClassVirtualMachine}},
		"windowRef":       map[string]interface{}{"name": "nightly"},
		"rings":           []interface{}{map[string]interface{}{"name": "r1", "matchLabels": map[string]interface{}{v1alpha1.LabelClass: v1alpha1.ClassVirtualMachine}, "soak": "1h"}, map[string]interface{}{"name": "r2", "matchLabels": map[string]interface{}{"ring": "two"}}},
		"maxParallel":     int64(1),
	}
	content := map[string]interface{}{"spec": spec}
	for k, v := range policy {
		if k == "status" {
			content[k] = v
		} else {
			spec[k] = v
		}
	}
	out := []client.Object{window, object(v1alpha1.PatchPolicyKind, ns, "monthly", content)}
	for _, m := range machines {
		out = append(out, vmObject(m, map[string]interface{}{"os": map[string]interface{}{"family": "ubuntu", "version": "22.04"}}))
	}
	return out
}

func patchRun(name string, spec, status map[string]interface{}) *unstructured.Unstructured {
	s := map[string]interface{}{"kind": v1alpha1.RunKindPatch, "policyRef": map[string]interface{}{"kind": v1alpha1.PatchPolicyKind.Kind, "name": "monthly"}, "requestedBy": "bob@example.com"}
	for k, v := range spec {
		s[k] = v
	}
	content := map[string]interface{}{"spec": s}
	if status != nil {
		content["status"] = status
	}
	return object(v1alpha1.MachineRunKind, ns, name, content)
}

func readRun(t *testing.T, w *world, name string) *v1alpha1.MachineRun {
	t.Helper()
	u := newObject(v1alpha1.MachineRunKind)
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, u); err != nil {
		t.Fatal(err)
	}
	run, err := v1alpha1.MachineRunFromUnstructured(u)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func outcomesOf(run *v1alpha1.MachineRun) map[string]string {
	out := map[string]string{}
	for _, t := range run.Status.Targets {
		out[t.Machine] = t.Outcome
	}
	return out
}

// A patch run starts no target before an approver who did not ask for it approved, none
// outside an open window, and the targets not started when the window closes end
// WindowClosed while the started one runs on.
func TestPatchRunApprovalWindowAndCancellation(t *testing.T) {
	approval := map[string]interface{}{"required": true, "approvers": []interface{}{"alice@example.com", "bob@example.com"}}
	approvals := func(by string) map[string]interface{} {
		return map[string]interface{}{"approvals": []interface{}{map[string]interface{}{"by": by, "at": "2026-12-01T00:30:00Z"}}}
	}
	for _, c := range []struct {
		name    string
		policy  map[string]interface{}
		spec    map[string]interface{}
		clock   time.Time
		phase   string
		jobs    int
		outcome map[string]string
	}{
		{"no approval stays AwaitingApproval", map[string]interface{}{"approval": approval}, nil, t0, v1alpha1.RunAwaitingApproval, 0, map[string]string{ns + "/vm1": "", ns + "/vm2": ""}},
		{"the requester's approval is ignored", map[string]interface{}{"approval": approval}, approvals("Bob@example.com"), t0, v1alpha1.RunAwaitingApproval, 0, map[string]string{ns + "/vm1": "", ns + "/vm2": ""}},
		{"an approver starts maxParallel targets", map[string]interface{}{"approval": approval}, approvals("alice@example.com"), t0, v1alpha1.RunRunning, 1, map[string]string{ns + "/vm1": "", ns + "/vm2": ""}},
		{"no target starts in a closed window", nil, nil, at("2026-12-01 07:00"), v1alpha1.RunPending, 0, map[string]string{ns + "/vm1": "", ns + "/vm2": ""}},
		{"a cancelled run starts nothing", nil, map[string]interface{}{"cancelRequested": true}, t0, v1alpha1.RunCancelled, 0, map[string]string{ns + "/vm1": string(runresult.Cancelled), ns + "/vm2": string(runresult.Cancelled)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := factsWorld(t, nil, append(patchObjects(c.policy, "vm1", "vm2"), patchRun("p1", c.spec, nil))...)
			w.now = c.clock
			if _, err := (&PatchRunReconciler{RunReconciler: w.runs}).Reconcile(context.Background(), key("p1")); err != nil {
				t.Fatal(err)
			}
			run := readRun(t, w, "p1")
			if run.Status.Phase != c.phase || len(w.jobs()) != c.jobs || !reflect.DeepEqual(outcomesOf(run), c.outcome) {
				t.Fatalf("phase %q, %d Jobs, outcomes %v; want %q, %d, %v", run.Status.Phase, len(w.jobs()), outcomesOf(run), c.phase, c.jobs, c.outcome)
			}
		})
	}

	w := factsWorld(t, nil, append(patchObjects(nil, "vm1", "vm2"), patchRun("p1", nil, nil))...)
	pr := &PatchRunReconciler{RunReconciler: w.runs}
	if _, err := pr.Reconcile(context.Background(), key("p1")); err != nil {
		t.Fatal(err)
	}
	w.now = at("2026-12-01 06:00")
	if _, err := pr.Reconcile(context.Background(), key("p1")); err != nil {
		t.Fatal(err)
	}
	run := readRun(t, w, "p1")
	want := map[string]string{ns + "/vm1": "", ns + "/vm2": string(runresult.WindowClosed)}
	if run.Status.Phase != v1alpha1.RunRunning || len(w.jobs()) != 1 || !reflect.DeepEqual(outcomesOf(run), want) {
		t.Fatalf("after the window closed: phase %q, %d Jobs, outcomes %v; want Running, 1, %v", run.Status.Phase, len(w.jobs()), outcomesOf(run), want)
	}
}

// Ring r2 starts only after ring r1 passed successPercent and its soak of one hour ended,
// and only while the window is open.
func TestPatchPolicyRingWaitsForSoakAndSuccessPercent(t *testing.T) {
	status := map[string]interface{}{"cycle": "c1", "currentRing": "r1", "lastRunName": "r1-run"}
	for _, c := range []struct {
		name     string
		outcomes []string
		want     map[time.Time]bool
		stalled  bool
	}{
		{"passed", []string{"Succeeded", "NoChange"}, map[time.Time]bool{t0.Add(30 * time.Minute): false, t0.Add(90 * time.Minute): true}, false},
		{"below successPercent", []string{"Succeeded", "Failed"}, map[time.Time]bool{t0.Add(30 * time.Minute): false, t0.Add(90 * time.Minute): false}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var targets []interface{}
			for i, o := range c.outcomes {
				targets = append(targets, map[string]interface{}{"machine": ns + "/vm" + string(rune('1'+i)), "outcome": o})
			}
			run := patchRun("r1-run", map[string]interface{}{"ring": "r1"}, map[string]interface{}{"phase": v1alpha1.RunSucceeded, "targets": targets})
			w := factsWorld(t, nil, append(patchObjects(map[string]interface{}{"status": status}), run)...)
			pp := &PatchPolicyReconciler{Client: w.c, Now: func() time.Time { return w.now }}
			for _, clock := range []time.Time{t0, t0.Add(30 * time.Minute), t0.Add(90 * time.Minute)} {
				w.now = clock
				if _, err := pp.Reconcile(context.Background(), key("monthly")); err != nil {
					t.Fatal(err)
				}
				items, err := listOf(context.Background(), w.c, v1alpha1.MachineRunKind, ns)
				if err != nil {
					t.Fatal(err)
				}
				started := false
				for i := range items {
					r, _ := v1alpha1.MachineRunFromUnstructured(&items[i])
					started = started || r.Spec.Ring == "r2"
				}
				if want := c.want[clock]; started != want {
					t.Fatalf("at %s ring r2 started = %v, want %v", clock.Format(time.Kitchen), started, want)
				}
			}
			p, err := patchPolicyOf(context.Background(), w.c, ns, "monthly")
			if err != nil {
				t.Fatal(err)
			}
			if got := meta.IsStatusConditionTrue(p.Status.Conditions, ConditionStalled); got != c.stalled {
				t.Fatalf("Stalled = %v, want %v (%v)", got, c.stalled, p.Status.Conditions)
			}
		})
	}
}

// runIn reads the run name of namespace.
func runIn(t *testing.T, w *world, namespace, name string) *v1alpha1.MachineRun {
	t.Helper()
	u := newObject(v1alpha1.MachineRunKind)
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, u); err != nil {
		t.Fatal(err)
	}
	run, err := v1alpha1.MachineRunFromUnstructured(u)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// runsIn returns the runs of namespace.
func runsIn(t *testing.T, w *world, namespace string) []*v1alpha1.MachineRun {
	t.Helper()
	items, err := listOf(context.Background(), w.c, v1alpha1.MachineRunKind, namespace)
	if err != nil {
		t.Fatal(err)
	}
	var out []*v1alpha1.MachineRun
	for i := range items {
		r, err := v1alpha1.MachineRunFromUnstructured(&items[i])
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// reconcileRun moves the patch run on with a new reconciler value, as a restarted
// controller would: everything it knows comes from the objects.
func reconcileRun(t *testing.T, w *world, namespace, name string) time.Duration {
	t.Helper()
	res, err := (&PatchRunReconciler{RunReconciler: w.runs}).Reconcile(context.Background(), ctrlKey(namespace, name))
	if err != nil {
		t.Fatal(err)
	}
	return res.RequeueAfter
}

func reconcilePolicy(t *testing.T, w *world, namespace, name string) *v1alpha1.PatchPolicy {
	t.Helper()
	pp := &PatchPolicyReconciler{Client: w.c, Now: func() time.Time { return w.now }}
	if _, err := pp.Reconcile(context.Background(), ctrlKey(namespace, name)); err != nil {
		t.Fatal(err)
	}
	p, err := patchPolicyOf(context.Background(), w.c, namespace, name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A policy in an Organization's namespace reaches its own namespace only: a list naming
// another namespace is refused (Ready False, no run, nothing started there); only a policy
// in the platform's namespace reaches the namespaces it lists.
func TestPatchPolicyOfAnOrganizationReachesItsOwnNamespaceOnly(t *testing.T) {
	for _, c := range []struct {
		namespace string
		list      []string
		want      []string
	}{
		{PlatformNamespace, []string{"org-b"}, []string{"org-b"}},
		{PlatformNamespace, nil, []string{PlatformNamespace}},
		{"org-a", []string{"org-b"}, nil},
		{"org-a", []string{"org-a", "org-b"}, nil},
		{"org-a", []string{"org-a"}, []string{"org-a"}},
		{"org-a", nil, []string{"org-a"}},
	} {
		p := &v1alpha1.PatchPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: c.namespace, Name: "monthly"}, Spec: v1alpha1.PatchPolicySpec{Namespaces: c.list}}
		got, err := patchNamespaces(p)
		if (err != nil) != (c.want == nil) || !reflect.DeepEqual(got, c.want) {
			t.Errorf("policy in %s listing %v: got %v, %v; want %v", c.namespace, c.list, got, err, c.want)
		}
	}

	objs := patchObjects(map[string]interface{}{"namespaces": []interface{}{"org-b"}})
	objs[0].SetNamespace("org-a")
	objs[1].SetNamespace("org-a")
	vm9 := vmObject("vm9", map[string]interface{}{"os": map[string]interface{}{"family": "ubuntu", "version": "22.04"}})
	vm9.SetNamespace("org-b")
	run := patchRun("p1", map[string]interface{}{"targets": []interface{}{"org-b/vm9"}}, nil)
	run.SetNamespace("org-a")
	w := factsWorld(t, nil, append(objs, vm9, run)...)

	p := reconcilePolicy(t, w, "org-a", "monthly")
	if c := meta.FindStatusCondition(p.Status.Conditions, ConditionReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonInvalidSpec {
		t.Fatalf("Ready = %v, want False %s", c, ReasonInvalidSpec)
	}
	if runs := runsIn(t, w, "org-a"); len(runs) != 1 || runs[0].Name != "p1" {
		t.Fatalf("the refused policy started runs: %d in org-a", len(runs))
	}
	if runs := runsIn(t, w, "org-b"); len(runs) != 0 {
		t.Fatalf("the policy of org-a started %d runs in org-b", len(runs))
	}
	reconcileRun(t, w, "org-a", "p1")
	got := runIn(t, w, "org-a", "p1")
	if got.Status.Phase != v1alpha1.RunFailed || !strings.HasPrefix(got.Status.Message, MessagePatchPolicyInvalid) || len(w.jobs()) != 0 {
		t.Fatalf("run p1: phase %q, message %q, %d Jobs; want Failed, %s, no Job", got.Status.Phase, got.Status.Message, len(w.jobs()), MessagePatchPolicyInvalid)
	}
}

// One patch Job per machine: its name comes from the machine alone, so a run of a second
// policy for the same machine meets "already exists" and waits with a stated reason; the
// policy's maxParallel holds across its ring run and a manual run, also after a restart.
func TestOnePatchJobPerMachine(t *testing.T) {
	objs := patchObjects(nil, "vm1", "vm2")
	weekly := objs[1].(*unstructured.Unstructured).DeepCopy()
	weekly.SetName("weekly")
	weekly.SetUID("uid-weekly")
	p1 := patchRun("p1", map[string]interface{}{"targets": []interface{}{ns + "/vm1"}}, nil)
	p2 := patchRun("p2", map[string]interface{}{"targets": []interface{}{ns + "/vm1"}}, nil)
	if err := unstructured.SetNestedField(p2.Object, "weekly", "spec", "policyRef", "name"); err != nil {
		t.Fatal(err)
	}
	w := factsWorld(t, nil, append(objs, weekly, p1, p2)...)
	reconcileRun(t, w, ns, "p1")
	for range 2 {
		wait := reconcileRun(t, w, ns, "p2")
		jobs := w.jobs()
		if len(jobs) != 1 || jobs[0].Name != PatchJobName(ns+"/vm1") {
			t.Fatalf("%d Jobs (%v); want the one Job %s", len(jobs), jobs, PatchJobName(ns+"/vm1"))
		}
		run := runIn(t, w, ns, "p2")
		if len(run.Status.Targets) != 1 || run.Status.Targets[0].Outcome != "" || !strings.HasPrefix(run.Status.Targets[0].Message, MessageMachineBusy) {
			t.Fatalf("p2 targets %+v; want vm1 waiting with %s", run.Status.Targets, MessageMachineBusy)
		}
		if final(run.Status.Phase) || wait <= 0 || wait > PatchBusyRetry {
			t.Fatalf("p2 phase %q, retry in %s; want it waiting, retried within %s", run.Status.Phase, wait, PatchBusyRetry)
		}
	}
	// p1's Job ends: until p1 collected it the waiting run leaves it alone; then it is released
	// and p2 makes its own Job for the machine.
	holder := &batchv1.Job{}
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: jobNS, Name: PatchJobName(ns + "/vm1")}, holder); err != nil {
		t.Fatal(err)
	}
	holder.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}}
	if err := w.c.Status().Update(context.Background(), holder); err != nil {
		t.Fatal(err)
	}
	reconcileRun(t, w, ns, "p2")
	if jobs := w.jobs(); len(jobs) != 1 || jobs[0].Annotations[AnnotationRun] != ns+"/p1" {
		t.Fatalf("Jobs %v; want p1's ended Job kept until p1 collected it", jobs)
	}
	reconcileRun(t, w, ns, "p1")
	if o := outcomesOf(runIn(t, w, ns, "p1"))[ns+"/vm1"]; o == "" {
		t.Fatalf("p1 did not collect its ended Job")
	}
	reconcileRun(t, w, ns, "p2")
	reconcileRun(t, w, ns, "p2")
	if jobs := w.jobs(); len(jobs) != 1 || jobs[0].Annotations[AnnotationRun] != ns+"/p2" {
		t.Fatalf("Jobs %v; want p2's own patch Job once p1 collected its Job", jobs)
	}

	w = factsWorld(t, nil, append(patchObjects(nil, "vm1", "vm2"),
		patchRun("ring", map[string]interface{}{"ring": "r1"}, nil),
		patchRun("manual", map[string]interface{}{"targets": []interface{}{ns + "/vm2"}}, nil))...)
	for range 2 {
		reconcileRun(t, w, ns, "ring")
		reconcileRun(t, w, ns, "manual")
		if jobs := w.jobs(); len(jobs) != 1 {
			t.Fatalf("%d Jobs across the ring run and the manual run; maxParallel is 1", len(jobs))
		}
	}
	if run := runIn(t, w, ns, "manual"); outcomesOf(run)[ns+"/vm2"] != "" || final(run.Status.Phase) {
		t.Fatalf("the manual run: phase %q, outcomes %v; want vm2 waiting for a slot", run.Status.Phase, outcomesOf(run))
	}
}

// A run refused before it patched anything ends Failed with the reason, never Succeeded with
// no target; an honestly empty ring (no machine carries its label) is Succeeded and passes.
func TestARefusedRunIsNotAPassedRing(t *testing.T) {
	for _, c := range []struct {
		name   string
		policy map[string]interface{}
		run    *unstructured.Unstructured
		phase  string
		prefix string
	}{
		{"a ring run of a suspended policy", map[string]interface{}{"suspended": true}, patchRun("p1", map[string]interface{}{"ring": "r1"}, nil), v1alpha1.RunFailed, MessagePatchPolicySuspended},
		{"a frozen run whose policy was suspended", map[string]interface{}{"suspended": true},
			patchRun("p1", map[string]interface{}{"ring": "r1"}, map[string]interface{}{"phase": v1alpha1.RunPending, "targets": []interface{}{map[string]interface{}{"machine": ns + "/vm1"}}}), v1alpha1.RunFailed, MessagePatchPolicySuspended},
		{"a run of an invalid policy", map[string]interface{}{"maxParallel": int64(0)}, patchRun("p1", nil, nil), v1alpha1.RunFailed, MessagePatchPolicyInvalid},
		{"a cancelled run whose policy is gone", nil, patchRun("p1", map[string]interface{}{"cancelRequested": true, "policyRef": map[string]interface{}{"kind": v1alpha1.PatchPolicyKind.Kind, "name": "gone"}}, nil), v1alpha1.RunFailed, MessagePatchPolicyMissing},
		{"an empty ring", nil, patchRun("p1", map[string]interface{}{"ring": "r2"}, nil), v1alpha1.RunSucceeded, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := factsWorld(t, nil, append(patchObjects(c.policy, "vm1", "vm2"), c.run)...)
			reconcileRun(t, w, ns, "p1")
			run := readRun(t, w, "p1")
			if run.Status.Phase != c.phase || !strings.HasPrefix(run.Status.Message, c.prefix) || (c.prefix == "") != (run.Status.Message == "") || len(w.jobs()) != 0 {
				t.Fatalf("phase %q, message %q, %d Jobs; want %q, %q, no Job", run.Status.Phase, run.Status.Message, len(w.jobs()), c.phase, c.prefix)
			}
			if RunRefusedBeforeStart(run) != (c.prefix != "") {
				t.Fatalf("the refused run is not marked refused: %+v", run.Status)
			}
		})
	}

	refused := patchRun("refused", map[string]interface{}{"ring": "r1"}, map[string]interface{}{"phase": v1alpha1.RunFailed, "message": MessagePatchPolicySuspended, "targets": []interface{}{}})
	status := map[string]interface{}{"cycle": "c1", "currentRing": "r1", "lastRunName": "refused"}
	w := factsWorld(t, nil, append(patchObjects(map[string]interface{}{"status": status}, "vm1"), refused)...)
	p := reconcilePolicy(t, w, ns, "monthly")
	if p.Status.CurrentRing != "r1" || p.Status.LastRunName == "refused" || p.Status.RingFinishedAt != nil {
		t.Fatalf("after a refused run: ring %q, last run %q, finished %v; want r1 run again, no soak", p.Status.CurrentRing, p.Status.LastRunName, p.Status.RingFinishedAt)
	}
	if c := meta.FindStatusCondition(p.Status.Conditions, ConditionStalled); c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonRunRefused {
		t.Fatalf("Stalled = %v, want True %s", c, ReasonRunRefused)
	}
	for _, r := range runsIn(t, w, ns) {
		if r.Spec.Ring == "r2" {
			t.Fatalf("ring r2 started after a refused ring r1 run")
		}
	}
	if again := runIn(t, w, ns, p.Status.LastRunName); again.Spec.Ring != "r1" {
		t.Fatalf("the replacement run is of ring %q, want r1", again.Spec.Ring)
	}

	empty := patchRun("r1-run", map[string]interface{}{"ring": "r1"}, map[string]interface{}{"phase": v1alpha1.RunSucceeded, "targets": []interface{}{}})
	status = map[string]interface{}{"cycle": "c1", "currentRing": "r1", "lastRunName": "r1-run"}
	w = factsWorld(t, nil, append(patchObjects(map[string]interface{}{"status": status}), empty)...)
	if p := reconcilePolicy(t, w, ns, "monthly"); p.Status.CurrentRing != "r2" {
		t.Fatalf("after an empty ring r1 at the same clock: ring %q, want r2 with no soak", p.Status.CurrentRing)
	}
}

// The policy's cycle ends after its last ring passed, and a removed or cancelled run ends it Stalled.
func TestPatchPolicyLastRingAndRemovedRun(t *testing.T) {
	passed := patchRun("r2-run", map[string]interface{}{"ring": "r2"}, map[string]interface{}{"phase": v1alpha1.RunSucceeded,
		"targets": []interface{}{map[string]interface{}{"machine": ns + "/vm1", "outcome": "Succeeded"}}})
	status := map[string]interface{}{"cycle": "c1", "currentRing": "r2", "lastRunName": "r2-run"}
	w := factsWorld(t, nil, append(patchObjects(map[string]interface{}{"status": status}), passed)...)
	p := reconcilePolicy(t, w, ns, "monthly")
	if p.Status.CurrentRing != "" || p.Status.RingFinishedAt == nil || len(runsIn(t, w, ns)) != 1 {
		t.Fatalf("after the last ring: ring %q, finished %v, %d runs; want the cycle ended, no new run", p.Status.CurrentRing, p.Status.RingFinishedAt, len(runsIn(t, w, ns)))
	}

	status = map[string]interface{}{"cycle": "c1", "currentRing": "r1", "lastRunName": "gone"}
	w = factsWorld(t, nil, patchObjects(map[string]interface{}{"status": status})...)
	p = reconcilePolicy(t, w, ns, "monthly")
	if c := meta.FindStatusCondition(p.Status.Conditions, ConditionStalled); c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonRunCancelled || p.Status.CurrentRing != "" || len(runsIn(t, w, ns)) != 0 {
		t.Fatalf("after a removed run: Stalled %v, ring %q, %d runs; want True %s, no ring, no run", c, p.Status.CurrentRing, len(runsIn(t, w, ns)), ReasonRunCancelled)
	}

	// A run cancelled before it reached a machine (here while it awaited approval) holds no
	// target, and no target is a passed ring: the cancellation must still stall the policy.
	cancelled := patchRun("r1-run", map[string]interface{}{"ring": "r1"}, map[string]interface{}{"phase": v1alpha1.RunCancelled, "targets": []interface{}{}})
	status = map[string]interface{}{"cycle": "c1", "currentRing": "r1", "lastRunName": "r1-run"}
	w = factsWorld(t, nil, append(patchObjects(map[string]interface{}{"status": status}), cancelled)...)
	p = reconcilePolicy(t, w, ns, "monthly")
	if c := meta.FindStatusCondition(p.Status.Conditions, ConditionStalled); c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonRunCancelled || p.Status.CurrentRing != "" || len(runsIn(t, w, ns)) != 1 {
		t.Fatalf("after a cancelled run with no target: Stalled %v, ring %q, %d runs; want True %s, no ring, no run for ring r2", c, p.Status.CurrentRing, len(runsIn(t, w, ns)), ReasonRunCancelled)
	}
}

// A manual target outside the run's ring is refused; a patch result with updates still
// pending or a failed health check is a failure even when no policy check is declared.
func TestPatchTargetsAndResultsRefused(t *testing.T) {
	w := factsWorld(t, nil, append(patchObjects(nil, "vm1"), patchRun("p1", map[string]interface{}{"ring": "r2", "targets": []interface{}{ns + "/vm1"}}, nil))...)
	reconcileRun(t, w, ns, "p1")
	run := readRun(t, w, "p1")
	if len(run.Status.Targets) != 1 || run.Status.Targets[0].Outcome != string(runresult.Refused) || run.Status.Targets[0].Message != MessageOutsidePolicy || len(w.jobs()) != 0 {
		t.Fatalf("targets %+v, %d Jobs; want vm1 Refused %s, no Job", run.Status.Targets, len(w.jobs()), MessageOutsidePolicy)
	}

	no := false
	for _, c := range []struct {
		patch runresult.Patch
		want  string
	}{
		{runresult.Patch{PendingAfter: 1}, MessageUpdatesPending},
		{runresult.Patch{HealthChecksPassed: &no}, MessageHealthChecksFailed},
	} {
		w := factsWorld(t, nil, patchObjects(nil)...)
		r := &v1alpha1.MachineRun{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "p1"},
			Spec: v1alpha1.MachineRunSpec{Kind: v1alpha1.RunKindPatch, PolicyRef: v1alpha1.PolicyRef{Kind: v1alpha1.PatchPolicyKind.Kind, Name: "monthly"}}}
		patch := c.patch
		doc := runresult.Document{Outcome: runresult.Succeeded, Patch: &patch}
		if err := w.runs.writePatch(context.Background(), r, nil, &v1alpha1.RunTarget{}, &doc, metav1.NewTime(t0)); err != nil {
			t.Fatal(err)
		}
		if doc.Outcome != runresult.Failed || doc.Message != c.want {
			t.Fatalf("result %+v: outcome %s %q, want Failed %q", c.patch, doc.Outcome, doc.Message, c.want)
		}
	}
}

// An empty machine selector is refused by the controller: Ready False, no run.
func TestPatchPolicyRefusesAnEmptySelector(t *testing.T) {
	w := factsWorld(t, nil, patchObjects(map[string]interface{}{"machineSelector": map[string]interface{}{}}, "vm1")...)
	p := reconcilePolicy(t, w, ns, "monthly")
	if c := meta.FindStatusCondition(p.Status.Conditions, ConditionReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonInvalidSpec || !strings.Contains(c.Message, "machineSelector is empty") {
		t.Fatalf("Ready = %v, want False %s naming the empty selector", c, ReasonInvalidSpec)
	}
	if runs := runsIn(t, w, ns); len(runs) != 0 {
		t.Fatalf("the refused policy started %d runs", len(runs))
	}
}

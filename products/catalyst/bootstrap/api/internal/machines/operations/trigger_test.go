package operations

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// enrolled is the status of a machine that a facts run enrolled a minute before t0.
func enrolled() map[string]interface{} {
	return enrolledAt(t0.Add(-time.Minute), "True")
}

// enrolledAt is the status of a machine whose condition Enrolled turned to status at the
// given time, with the OS its facts run wrote.
func enrolledAt(at time.Time, status string) map[string]interface{} {
	st := enrolledWithoutOS(at, status)
	st["os"] = map[string]interface{}{"family": "ubuntu", "version": "22.04"}
	return st
}

// enrolledWithoutOS is the status of a machine whose condition Enrolled turned to status
// at the given time and whose OS is not known yet.
func enrolledWithoutOS(at time.Time, status string) map[string]interface{} {
	return map[string]interface{}{"conditions": []interface{}{map[string]interface{}{"type": v1alpha1.ConditionEnrolled, "status": status,
		"reason": "HostKeyPinned", "message": "", "lastTransitionTime": at.UTC().Format(time.RFC3339)}}}
}

// withPhase sets status.phase of a machine object.
func withPhase(u *unstructured.Unstructured, phase string) *unstructured.Unstructured {
	_ = unstructured.SetNestedField(u.Object, phase, "status", "phase")
	return u
}

// inNamespace moves an object to another namespace.
func inNamespace(u *unstructured.Unstructured, namespace string) *unstructured.Unstructured {
	u.SetNamespace(namespace)
	return u
}

// vmPolicy is a scan policy that selects the virtual machines with the given profiles;
// edit changes its spec before it is created.
func vmPolicy(edit func(map[string]interface{}), profiles ...interface{}) *unstructured.Unstructured {
	spec := policySpec("", profiles...)
	spec["machineSelector"] = map[string]interface{}{"matchLabels": map[string]interface{}{v1alpha1.LabelClass: v1alpha1.ClassVirtualMachine}}
	if edit != nil {
		edit(spec)
	}
	return scanPolicy(ns, spec)
}

// trigger reconciles the machine once with the trigger and returns the scan runs.
func (w *world) trigger(name string) []v1alpha1.MachineRun {
	w.t.Helper()
	return w.triggerIn(ns, name, ns)
}

// newTrigger is the trigger of the world, on its clock and with its retention.
func (w *world) newTrigger() *Trigger {
	return &Trigger{Client: w.c, Retention: w.runs.Settings.Retention, Now: func() time.Time { return w.now }}
}

// triggerIn reconciles the machine of a namespace once with the trigger and returns the
// runs of the namespace runs.
func (w *world) triggerIn(namespace, name, runs string) []v1alpha1.MachineRun {
	w.t.Helper()
	if _, err := w.newTrigger().Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}}); err != nil {
		w.t.Fatal(err)
	}
	return w.runsIn(runs)
}

// runsIn returns the runs of a namespace.
func (w *world) runsIn(namespace string) []v1alpha1.MachineRun {
	w.t.Helper()
	var runs []v1alpha1.MachineRun
	for _, u := range w.list(v1alpha1.MachineRunKind, namespace) {
		run, err := v1alpha1.MachineRunFromUnstructured(&u)
		if err != nil {
			w.t.Fatal(err)
		}
		runs = append(runs, *run)
	}
	return runs
}

// A virtual machine that became Active and Enrolled gets one scan run of the policy
// that selects it, aimed at it alone; reconciling it again creates no second run, and
// the run starts one SSH Job with a container per profile.
func TestTriggerStartsOneScanRunWhenAMachineIsEnrolled(t *testing.T) {
	w := factsWorld(t, nil, vmObject("vm-1", enrolled()))
	runs := w.trigger("vm-1")
	if len(runs) != 1 {
		t.Fatalf("%d runs, want 1", len(runs))
	}
	run := runs[0]
	if run.Spec.Kind != v1alpha1.RunKindScan || run.Spec.Reason != ReasonMachineCreated || run.Spec.RequestedBy != v1alpha1.RequestedByController ||
		run.Spec.PolicyRef.Kind != v1alpha1.ScanPolicyKind.Kind || run.Spec.PolicyRef.Name != "nodes" || !slices.Equal(run.Spec.Targets, []string{ns + "/vm-1"}) {
		t.Fatalf("the run is not the machine-created scan of vm-1: %+v", run.Spec)
	}
	if again := w.trigger("vm-1"); len(again) != 1 || again[0].Name != run.Name {
		t.Fatalf("a second reconcile created another run: %d", len(again))
	}
	w.startFacts(run.Name)
	jobs := w.jobs()
	if len(jobs) != 1 {
		t.Fatalf("%d Jobs, want 1", len(jobs))
	}
	pod := jobs[0].Spec.Template.Spec
	if pod.ServiceAccountName != SSHServiceAccount(ns) || len(pod.Containers) != 1 || pod.Containers[0].Name != runner.TaskInventory ||
		!slices.Contains(pod.Containers[0].Args, "--mode=ssh") || !slices.Contains(pod.Containers[0].Args, "--openbao-address="+w.runs.Settings.OpenBaoAddress) {
		t.Fatalf("the scan Job is not the SSH inventory Job: %s %+v", pod.ServiceAccountName, pod.Containers)
	}
}

// No run starts for a machine that is not enrolled, nor from a policy without the
// trigger, a suspended policy or a policy whose selector does not match.
func TestTriggerStartsNoRun(t *testing.T) {
	cases := map[string]struct {
		machine *unstructured.Unstructured
		edit    func(map[string]interface{})
	}{
		"not enrolled":           {vmObject("vm-1", nil), nil},
		"enrolled, OS not known": {vmObject("vm-1", enrolledWithoutOS(t0.Add(-time.Minute), "True")), nil},
		"no trigger":             {vmObject("vm-1", enrolled()), func(s map[string]interface{}) { s["triggers"] = []interface{}{} }},
		"other trigger":          {vmObject("vm-1", enrolled()), func(s map[string]interface{}) { s["triggers"] = []interface{}{v1alpha1.TriggerPatchFinished} }},
		"suspended":              {vmObject("vm-1", enrolled()), func(s map[string]interface{}) { s["suspended"] = true }},
		"other selector": {vmObject("vm-1", enrolled()), func(s map[string]interface{}) {
			s["machineSelector"] = map[string]interface{}{"matchLabels": map[string]interface{}{v1alpha1.LabelClass: v1alpha1.ClassNode}}
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, nil, vmPolicy(c.edit, "inventory"), c.machine)
			if runs := w.trigger("vm-1"); len(runs) != 0 {
				t.Fatalf("%d runs started", len(runs))
			}
		})
	}
}

// A virtual machine is ready when it is Active and Enrolled; a policy without a triggers list
// starts on machine-created and one with an empty list starts on nothing.
func TestTriggerReadinessAndDefault(t *testing.T) {
	ready, waiting := vmObject("vm-1", enrolled()), vmObject("vm-1", nil)
	if !MachineReady(ready) || MachineReady(waiting) {
		t.Fatal("MachineReady does not follow the phase and the condition Enrolled")
	}
	if !(v1alpha1.ScanPolicySpec{}).HasTrigger(v1alpha1.TriggerMachineCreated) || (v1alpha1.ScanPolicySpec{Triggers: []string{}}).HasTrigger(v1alpha1.TriggerMachineCreated) {
		t.Fatal("an unset triggers list is not machine-created, or an empty list is not none")
	}
}

// A virtual machine is ready only in the phase Active with the condition Enrolled true: Stale,
// Retired, Enrolled false, no condition and an object that is not a Machine are not.
func TestTriggerMachineReadyNeedsActiveAndEnrolledTrue(t *testing.T) {
	cases := map[string]struct {
		object client.Object
		want   bool
	}{
		"active and enrolled":  {vmObject("vm-1", enrolled()), true},
		"stale and enrolled":   {withPhase(vmObject("vm-1", enrolled()), v1alpha1.PhaseStale), false},
		"retired and enrolled": {withPhase(vmObject("vm-1", enrolled()), v1alpha1.PhaseRetired), false},
		"enrolled false":       {vmObject("vm-1", enrolledAt(t0.Add(-time.Minute), "False")), false},
		"enrolled, no OS":      {vmObject("vm-1", enrolledWithoutOS(t0.Add(-time.Minute), "True")), false},
		"no condition":         {vmObject("vm-1", nil), false},
		"not a machine":        {&corev1.Pod{}, false},
	}
	for name, c := range cases {
		if got := MachineReady(c.object); got != c.want {
			t.Errorf("%s: MachineReady is %v, want %v", name, got, c.want)
		}
	}
}

// The predicate passes a machine created ready, the initial list's ready machines and an
// update that makes a machine ready, each only within the window after the machine was
// enrolled: one hour, cut to the retention of the runs when that is shorter. It drops
// every other update, a machine enrolled earlier (also when it turns Active again after
// Stale), and every delete and generic event.
func TestTriggerPredicatePassesOnlyANewlyReadyMachineWithinTheWindow(t *testing.T) {
	g := &Trigger{Retention: 720 * time.Hour, Now: func() time.Time { return t0 }}
	p := g.Predicate()
	ready, waiting := vmObject("vm-1", enrolled()), vmObject("vm-1", nil)
	old := vmObject("vm-1", enrolledAt(t0.Add(-2*time.Hour), "True"))
	staleOld := withPhase(vmObject("vm-1", enrolledAt(t0.Add(-48*time.Hour), "True")), v1alpha1.PhaseStale)
	noOS := vmObject("vm-1", enrolledWithoutOS(t0.Add(-time.Minute), "True"))
	checks := []struct {
		name      string
		got, want bool
	}{
		{"create ready", p.Create(event.CreateEvent{Object: ready}), true},
		{"create waiting", p.Create(event.CreateEvent{Object: waiting}), false},
		{"create enrolled, OS not known", p.Create(event.CreateEvent{Object: noOS}), false},
		{"update enrolled to OS known", p.Update(event.UpdateEvent{ObjectOld: noOS, ObjectNew: ready}), true},
		{"create enrolled two hours ago", p.Create(event.CreateEvent{Object: old}), false},
		{"initial list, ready", p.Create(event.CreateEvent{Object: ready, IsInInitialList: true}), true},
		{"initial list, enrolled two hours ago", p.Create(event.CreateEvent{Object: old, IsInInitialList: true}), false},
		{"update waiting to ready", p.Update(event.UpdateEvent{ObjectOld: waiting, ObjectNew: ready}), true},
		{"update ready to ready", p.Update(event.UpdateEvent{ObjectOld: ready, ObjectNew: ready}), false},
		{"update ready to waiting", p.Update(event.UpdateEvent{ObjectOld: ready, ObjectNew: waiting}), false},
		{"update stale to active, enrolled long ago", p.Update(event.UpdateEvent{ObjectOld: staleOld, ObjectNew: withPhase(staleOld.DeepCopy(), v1alpha1.PhaseActive)}), false},
		{"delete", p.Delete(event.DeleteEvent{Object: ready}), false},
		{"generic", p.Generic(event.GenericEvent{Object: ready}), false},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s: the predicate gives %v, want %v", c.name, c.got, c.want)
		}
	}
	at := func(retention, ago time.Duration) bool {
		g := &Trigger{Retention: retention, Now: func() time.Time { return t0 }}
		return g.Predicate().Create(event.CreateEvent{Object: vmObject("vm-1", enrolledAt(t0.Add(-ago), "True"))})
	}
	if at(30*time.Minute, 40*time.Minute) || !at(30*time.Minute, 20*time.Minute) {
		t.Error("a retention of 30 minutes does not cut the window to 30 minutes")
	}
	if !at(0, 59*time.Minute) || at(0, 61*time.Minute) {
		t.Error("without a retention the window is not one hour")
	}
}

// Reconcile starts no run for a machine outside the window, nor for one that is not
// Active, whatever event brought it.
func TestTriggerReconcileStartsNoRunOutsideTheWindow(t *testing.T) {
	cases := map[string]struct {
		machine   *unstructured.Unstructured
		later     time.Duration
		retention time.Duration
	}{
		"enrolled two hours ago":                 {vmObject("vm-1", enrolledAt(t0.Add(-2*time.Hour), "True")), 0, 0},
		"one hour later":                         {vmObject("vm-1", enrolled()), time.Hour, 0},
		"stale":                                  {withPhase(vmObject("vm-1", enrolled()), v1alpha1.PhaseStale), 0, 0},
		"after a retention shorter than an hour": {vmObject("vm-1", enrolledAt(t0.Add(-40*time.Minute), "True")), 0, 30 * time.Minute},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, nil, vmPolicy(nil, "inventory"), c.machine)
			w.now = t0.Add(c.later)
			if c.retention > 0 {
				w.runs.Settings.Retention = c.retention
			}
			if runs := w.trigger("vm-1"); len(runs) != 0 {
				t.Fatalf("%d runs started", len(runs))
			}
		})
	}
}

// newNode is the Machine of a cluster node the inventory created at the given time: Active,
// with the OS the node reports and no condition Enrolled, because no run has reached it.
func newNode(name string, created time.Time, quarantined bool) *unstructured.Unstructured {
	u := machineObject(name, "22.04", quarantined)
	u.SetCreationTimestamp(metav1.NewTime(created))
	return u
}

// A new node without any run gets one scan run of the policy that selects the nodes and
// names no triggers, aimed at it alone. The Job of the run starts at once, not after the
// jitter of the schedule, and a second reconcile creates no second run.
func TestTriggerStartsTheFirstScanOfANewNode(t *testing.T) {
	spec := policySpec("0 2 * * *", "inventory")
	spec["jitter"] = "2h"
	w := newWorld(t, nil, scanPolicy(ns, spec), newNode("node-1", t0.Add(-time.Minute), false))
	if before := w.runsIn(ns); len(before) != 0 {
		t.Fatalf("%d runs before the trigger, want none", len(before))
	}
	runs := w.trigger("node-1")
	if len(runs) != 1 {
		t.Fatalf("%d runs, want 1", len(runs))
	}
	run := runs[0]
	if run.Spec.Kind != v1alpha1.RunKindScan || run.Spec.Reason != ReasonMachineCreated || run.Spec.PolicyRef.Name != "nodes" ||
		!slices.Equal(run.Spec.Targets, []string{ns + "/node-1"}) {
		t.Fatalf("the run is not the machine-created scan of node-1: %+v", run.Spec)
	}
	if again := w.trigger("node-1"); len(again) != 1 || again[0].Name != run.Name {
		t.Fatalf("a second reconcile created another run: %d", len(again))
	}
	w.step(run.Name)
	jobs := w.jobs()
	if len(jobs) != 1 {
		t.Fatalf("%d Jobs, want 1", len(jobs))
	}
	if pod := jobs[0].Spec.Template.Spec; pod.ServiceAccountName != NodeServiceAccount {
		t.Fatalf("the Job runs as %q, not on the node", pod.ServiceAccountName)
	}
}

// The predicate passes the status write that makes a new node Active with its OS, and a
// new node of the initial list. It drops a node the inventory created before the window,
// also when it turns Active again after Stale, a quarantined node and a node whose OS is
// not known; Reconcile starts no run for any of those.
func TestTriggerNodeWindowCountsFromItsCreation(t *testing.T) {
	minute, day := t0.Add(-time.Minute), t0.Add(-24*time.Hour)
	noStatus, noOS := newNode("node-1", minute, false), newNode("node-1", minute, false)
	unstructured.RemoveNestedField(noStatus.Object, "status")
	unstructured.RemoveNestedField(noOS.Object, "status", "os")
	node, old, quarantined := newNode("node-1", minute, false), newNode("node-1", day, false), newNode("node-1", minute, true)
	p := (&Trigger{Now: func() time.Time { return t0 }}).Predicate()
	checks := []struct {
		name      string
		got, want bool
	}{
		{"create without a status", p.Create(event.CreateEvent{Object: noStatus}), false},
		{"update to Active with an OS", p.Update(event.UpdateEvent{ObjectOld: noStatus, ObjectNew: node}), true},
		{"update ready to ready", p.Update(event.UpdateEvent{ObjectOld: node, ObjectNew: node}), false},
		{"initial list, new", p.Create(event.CreateEvent{Object: node, IsInInitialList: true}), true},
		{"initial list, a day old", p.Create(event.CreateEvent{Object: old, IsInInitialList: true}), false},
		{"stale to active, a day old", p.Update(event.UpdateEvent{ObjectOld: withPhase(old.DeepCopy(), v1alpha1.PhaseStale), ObjectNew: old}), false},
		{"quarantined", p.Create(event.CreateEvent{Object: quarantined}), false},
		{"quarantine cleared", p.Update(event.UpdateEvent{ObjectOld: quarantined, ObjectNew: node}), true},
		{"OS not known", p.Create(event.CreateEvent{Object: noOS}), false},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s: the predicate gives %v, want %v", c.name, c.got, c.want)
		}
	}
	for name, machine := range map[string]*unstructured.Unstructured{"a day old": old, "quarantined": quarantined, "OS not known": noOS} {
		w := newWorld(t, nil, scanPolicy(ns, policySpec("", "inventory")), machine)
		if runs := w.trigger("node-1"); len(runs) != 0 {
			t.Errorf("%s: %d runs started", name, len(runs))
		}
	}
}

// Every policy that selects a machine starts its own run, each policy's run per machine
// has its own name, and a machine outside the platform namespace gets the run of a
// policy of its namespace and of a platform policy that lists the namespace. A policy
// of its namespace that lists namespaces is invalid and starts nothing; a platform
// policy that does not list the namespace starts nothing.
func TestTriggerStartsARunPerPolicyAndCoversTheNamespaces(t *testing.T) {
	vmSpec := func(edit func(map[string]interface{})) map[string]interface{} {
		spec := policySpec("", "inventory")
		spec["machineSelector"] = map[string]interface{}{"matchLabels": map[string]interface{}{v1alpha1.LabelClass: v1alpha1.ClassVirtualMachine}}
		if edit != nil {
			edit(spec)
		}
		return map[string]interface{}{"spec": spec}
	}
	teamA := func(s map[string]interface{}) { s["namespaces"] = []interface{}{"team-a"} }
	w := newWorld(t, nil, vmPolicy(nil, "inventory"),
		object(v1alpha1.ScanPolicyKind, ns, "vms-weekly", vmSpec(nil)),
		object(v1alpha1.ScanPolicyKind, ns, "wide", vmSpec(teamA)),
		object(v1alpha1.ScanPolicyKind, "team-a", "local", vmSpec(nil)),
		object(v1alpha1.ScanPolicyKind, "team-a", "invalid", vmSpec(teamA)),
		vmObject("vm-1", enrolled()), vmObject("vm-2", enrolled()), inNamespace(vmObject("vm-3", enrolled()), "team-a"))
	policies := func(runs []v1alpha1.MachineRun, target string) []string {
		var names []string
		for _, r := range runs {
			if slices.Equal(r.Spec.Targets, []string{target}) {
				names = append(names, r.Spec.PolicyRef.Name)
			}
		}
		slices.Sort(names)
		return names
	}
	if got := policies(w.trigger("vm-1"), ns+"/vm-1"); !slices.Equal(got, []string{"nodes", "vms-weekly"}) {
		t.Fatalf("vm-1 got the runs of %v, want nodes and vms-weekly", got)
	}
	runs := w.trigger("vm-2")
	if got := policies(runs, ns+"/vm-2"); len(runs) != 4 || !slices.Equal(got, []string{"nodes", "vms-weekly"}) {
		t.Fatalf("vm-2 got the runs of %v (%d runs in all), want nodes and vms-weekly", got, len(runs))
	}
	names := map[string]bool{}
	for _, r := range runs {
		names[r.Name] = true
	}
	if len(names) != 4 {
		t.Fatalf("the runs of two policies for two machines share names: %v", names)
	}
	platform := w.triggerIn("team-a", "vm-3", ns)
	if got := policies(platform, "team-a/vm-3"); len(platform) != 5 || !slices.Equal(got, []string{"wide"}) {
		t.Fatalf("vm-3 got the platform runs of %v (%d runs in all), want wide", got, len(platform))
	}
	if got := policies(w.runsIn("team-a"), "team-a/vm-3"); !slices.Equal(got, []string{"local"}) {
		t.Fatalf("vm-3 got the runs of %v in its namespace, want local", got)
	}
}

// The run of the trigger starts one SSH Job whose inventory and hardening containers
// carry every argument of the SSH mode: the machine's OS, the evidence store, its
// address, the baseline's profile, release and disabled rules, OpenBao, the pinned host
// keys and the fingerprint. Ending the Job removes its egress policy.
func TestTriggerRunCarriesTheSSHArgumentsAndRemovesItsEgress(t *testing.T) {
	status := enrolled()
	status["os"] = map[string]interface{}{"family": "ubuntu", "version": "22.04"}
	key := "SHA256:" + strings.Repeat("A", 43)
	status["hostKeys"] = []interface{}{map[string]interface{}{"type": "ssh-ed25519", "sha256": key, "pinnedAt": t0.Add(-time.Minute).UTC().Format(time.RFC3339)}}
	status["fingerprint"] = map[string]interface{}{"machineID": "m-1"}
	w := newWorld(t, nil, vmPolicy(nil, "inventory", "hardening"), vmObject("vm-1", status))
	runs := w.trigger("vm-1")
	if len(runs) != 1 {
		t.Fatalf("%d runs, want 1", len(runs))
	}
	name := runs[0].Name
	w.startFacts(name)
	jobs := w.jobs()
	if len(jobs) != 1 {
		t.Fatalf("%d Jobs, want 1", len(jobs))
	}
	common := "--mode=ssh --machine=" + ns + "/vm-1 --run=" + ns + "/" + name + " --os-family=ubuntu --os-version=22.04 --evidence-endpoint=https://s3.example " +
		"--evidence-region=region-1 --evidence-bucket=machine-evidence --evidence-prefix=" + ns + "/vm-1/" + name + "/ --address=10.0.0.5"
	identity := " --openbao-address=http://openbao.openbao.svc.cluster.local:8200" +
		` --pinned-host-keys=[{"type":"ssh-ed25519","sha256":"` + key + `"}] --expected-fingerprint={"machineID":"m-1"}`
	want := map[string]string{
		runner.TaskInventory: "--task=inventory " + common + identity,
		runner.TaskHardening: "--task=hardening " + common + " --profile-id=" + profile + " --content-release=0.1.82 " +
			"--disabled-rules=xccdf_org.ssgproject.content_rule_a,xccdf_org.ssgproject.content_rule_b" + identity,
	}
	pod := jobs[0].Spec.Template.Spec
	if pod.ServiceAccountName != SSHServiceAccount(ns) || len(pod.Containers) != 2 || pod.Containers[0].Name != runner.TaskInventory || pod.Containers[1].Name != runner.TaskHardening {
		t.Fatalf("the scan Job is not the SSH inventory and hardening Job: %s %+v", pod.ServiceAccountName, pod.Containers)
	}
	for _, c := range pod.Containers {
		if got := strings.Join(c.Args, " "); got != want[c.Name] {
			t.Errorf("container %s:\n got %s\nwant %s", c.Name, got, want[c.Name])
		}
		if _, err := runner.ParseArgs(c.Args); err != nil {
			t.Errorf("container %s: the runner refuses its arguments: %v", c.Name, err)
		}
	}
	if n := len(w.list(CiliumNetworkPolicyKind, jobNS)); n != 1 {
		t.Fatalf("%d egress policies while the Job runs, want 1", n)
	}
	w.end(name, "vm-1", "", map[string]string{runner.TaskInventory: inventoryDone(t, name, "vm-1"), runner.TaskHardening: w.hardeningDone(name, "vm-1", true, rule("x", "pass"))})
	run, _ := w.step(name)
	if tg := run.Status.Targets[0]; tg.Outcome != string(runresult.Succeeded) {
		t.Fatalf("the ended scan Job did not succeed: %+v", tg)
	}
	if n := len(w.list(CiliumNetworkPolicyKind, jobNS)); n != 0 {
		t.Fatalf("%d egress policies remain after the scan Job ended", n)
	}
}

// Without the address of OpenBao the run of the trigger is refused as not configured and
// creates no Job.
func TestTriggerRunIsRefusedWithoutOpenBao(t *testing.T) {
	w := newWorld(t, nil, vmPolicy(nil, "inventory"), vmObject("vm-1", enrolled()))
	w.runs.Settings.OpenBaoAddress = ""
	runs := w.trigger("vm-1")
	if len(runs) != 1 {
		t.Fatalf("%d runs, want 1", len(runs))
	}
	run := w.startFacts(runs[0].Name)
	if tg := run.Status.Targets[0]; tg.Outcome != string(runresult.Refused) || !strings.Contains(tg.Message, MessageSSHNotConfigured) || len(w.jobs()) != 0 || len(w.list(CiliumNetworkPolicyKind, jobNS)) != 0 {
		t.Fatalf("the run was not refused as not configured: %+v", tg)
	}
}

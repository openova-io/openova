package operations

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

func rfc(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// nightly is the window "nightly": every day from 00:00 for six hours in the time zone.
func nightly(timeZone string) *unstructured.Unstructured {
	return object(v1alpha1.MaintenanceWindowKind, ns, "nightly", map[string]interface{}{"spec": map[string]interface{}{
		"timeZone": timeZone, "spans": []interface{}{map[string]interface{}{"days": []interface{}{"mo", "tu", "we", "th", "fr", "sa", "su"}, "start": "00:00", "duration": "6h"}},
	}})
}

// testScopeObject is the scope "web": enabled, the virtual machines, the profile
// web-passive, the window "nightly", the approver alice, until a day after t0; with the
// given spec fields on top.
func testScopeObject(spec map[string]interface{}, annotations map[string]string) *unstructured.Unstructured {
	s := map[string]interface{}{
		"enabled":         true,
		"machineSelector": map[string]interface{}{"matchLabels": map[string]interface{}{v1alpha1.LabelClass: v1alpha1.ClassVirtualMachine}},
		"profiles":        []interface{}{runner.ProfileWebPassive},
		"windowRef":       map[string]interface{}{"name": "nightly"},
		"expiresAt":       rfc(t0.Add(24 * time.Hour)),
		"approvers":       []interface{}{"alice@example.com"},
	}
	maps.Copy(s, spec)
	u := object(v1alpha1.TestScopeKind, ns, "web", map[string]interface{}{"spec": s})
	u.SetAnnotations(annotations)
	return u
}

// testRun is a test run of the scope "web" asked by bob an hour before t0, approved by
// alice when approved is set.
func testRun(name string, approved bool, targets ...string) *unstructured.Unstructured {
	spec := map[string]interface{}{"kind": v1alpha1.RunKindTest, "requestedBy": "bob@example.com",
		"policyRef": map[string]interface{}{"kind": v1alpha1.TestScopeKind.Kind, "name": "web"}}
	if approved {
		spec["approvals"] = []interface{}{map[string]interface{}{"by": "alice@example.com", "at": "2026-12-01T00:30:00Z"}}
	}
	if len(targets) > 0 {
		spec["targets"] = toInterfaces(targets)
	}
	u := object(v1alpha1.MachineRunKind, ns, name, map[string]interface{}{"spec": spec})
	u.SetCreationTimestamp(metav1.NewTime(t0.Add(-time.Hour)))
	return u
}

func toInterfaces(in []string) []interface{} {
	out := []interface{}{}
	for _, s := range in {
		out = append(out, s)
	}
	return out
}

// osMachine is a virtual machine at 10.0.0.5 whose operating system is known.
func osMachine(name string) *unstructured.Unstructured {
	return vmObject(name, map[string]interface{}{"os": map[string]interface{}{"family": "ubuntu", "version": "22.04"}})
}

// testWorld is a facts world (the service account of the node Jobs) with testing on.
func testWorld(t *testing.T, funcs *interceptor.Funcs, objects ...client.Object) *world {
	w := factsWorld(t, funcs, objects...)
	w.runs.Settings.TestingEnabled = true
	return w
}

func (w *world) testStep(name string) reconcile.Result {
	w.t.Helper()
	res, err := (&TestRunReconciler{RunReconciler: w.runs}).Reconcile(context.Background(), key(name))
	if err != nil {
		w.t.Fatal(err)
	}
	return res
}

func (w *world) scope() *v1alpha1.TestScope {
	w.t.Helper()
	u := newObject(v1alpha1.TestScopeKind)
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "web"}, u); err != nil {
		w.t.Fatal(err)
	}
	s, err := v1alpha1.TestScopeFromUnstructured(u)
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

// edit changes one object of the world in place.
func (w *world) edit(kind client.Object, namespace, name string, change func(client.Object)) {
	w.t.Helper()
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, kind); err != nil {
		w.t.Fatal(err)
	}
	change(kind)
	if err := w.c.Update(context.Background(), kind); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) approve(name, by string) {
	w.edit(newObject(v1alpha1.MachineRunKind), ns, name, func(o client.Object) {
		u := o.(*unstructured.Unstructured)
		_ = unstructured.SetNestedSlice(u.Object, []interface{}{map[string]interface{}{"by": by, "at": "2026-12-01T00:30:00Z"}}, "spec", "approvals")
	})
}

func (w *world) policyNames() []string {
	var out []string
	for _, p := range w.list(CiliumNetworkPolicyKind, jobNS) {
		out = append(out, p.GetName())
	}
	return out
}

// A test run fixes the machines its scope selects and waits for an approver other than the
// one who asked; then it starts one Job per machine with no OpenBao token, the arguments of
// the task test, a deadline that ends by the scope's expiry, and an egress policy that
// reaches the machine's address on the scope's ports only. A finished run goes after the
// retention.
func TestTestRunStartsAfterApprovalWithItsOwnEgress(t *testing.T) {
	scope := testScopeObject(map[string]interface{}{"ports": []interface{}{int64(443), int64(8443)}, "expiresAt": rfc(t0.Add(30 * time.Minute))}, nil)
	w := testWorld(t, nil, nightly("UTC"), scope, osMachine("vm-1"), testRun("t1", false))
	w.testStep("t1")
	run := readRun(t, w, "t1")
	if run.Status.Phase != v1alpha1.RunAwaitingApproval || len(w.jobs()) != 0 || !maps.Equal(outcomesOf(run), map[string]string{ns + "/vm-1": ""}) {
		t.Fatalf("an unapproved run is %s with %v and %d Jobs", run.Status.Phase, outcomesOf(run), len(w.jobs()))
	}
	s := w.scope()
	ready := meta.FindStatusCondition(s.Status.Conditions, ConditionReady)
	if s.Status.ResolvedTargets != 1 || ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != "Valid" || ready.ObservedGeneration != 1 {
		t.Fatalf("the scope's status is %+v", s.Status)
	}
	w.approve("t1", "bob@example.com")
	w.testStep("t1")
	if run = readRun(t, w, "t1"); run.Status.Phase != v1alpha1.RunAwaitingApproval || len(w.jobs()) != 0 {
		t.Fatalf("a run approved by the one who asked is %s with %d Jobs", run.Status.Phase, len(w.jobs()))
	}
	w.approve("t1", "alice@example.com")
	res := w.testStep("t1")
	run = readRun(t, w, "t1")
	jobs := w.jobs()
	if run.Status.Phase != v1alpha1.RunRunning || run.Status.StartedAt == nil || len(jobs) != 1 {
		t.Fatalf("an approved run is %s with %d Jobs", run.Status.Phase, len(jobs))
	}
	if got := w.scope().Status.ResolvedTargets; got != 1 {
		t.Errorf("a later pass of the run changed the scope's resolved machines to %d", got)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > 30*time.Minute {
		t.Errorf("the run is looked at again after %s, not by the scope's expiry", res.RequeueAfter)
	}
	job := jobs[0]
	if job.Name != JobName(ns+"/t1", ns+"/vm-1") || job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != 1800 {
		t.Errorf("the Job %s has the deadline %v, not the 1800 s left to the scope", job.Name, job.Spec.ActiveDeadlineSeconds)
	}
	pod := job.Spec.Template.Spec
	if slices.ContainsFunc(pod.Volumes, func(v corev1.Volume) bool { return v.Name == identityVolume }) {
		t.Errorf("the test Job carries the OpenBao token: %+v", pod.Volumes)
	}
	if len(pod.Containers) != 1 || pod.Containers[0].Name != runner.TaskTest {
		t.Fatalf("the Job's containers are %+v", pod.Containers)
	}
	if slices.ContainsFunc(pod.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == identityVolume }) {
		t.Errorf("the test container mounts the OpenBao token: %+v", pod.Containers[0].VolumeMounts)
	}
	cfg, err := runner.ParseArgs(pod.Containers[0].Args)
	if err != nil {
		t.Fatalf("the runner refuses the Job's arguments %v: %v", pod.Containers[0].Args, err)
	}
	if cfg.Task != runner.TaskTest || cfg.Mode != runner.ModeSSH || cfg.Address != "10.0.0.5" || !slices.Equal(cfg.TestProfiles, []string{runner.ProfileWebPassive}) ||
		!slices.Equal(cfg.Ports, []int{443, 8443}) || cfg.RequestsPerSec != v1alpha1.DefaultTestRequestsPerSecond || cfg.OpenBaoAddress != "" {
		t.Errorf("the runner reads %+v", cfg)
	}
	policies := w.list(CiliumNetworkPolicyKind, jobNS)
	if len(policies) != 1 || policies[0].GetName() != job.Name {
		t.Fatalf("the egress policies are %v", w.policyNames())
	}
	rules, _, _ := unstructured.NestedSlice(policies[0].Object, "spec", "egress")
	data, _ := json.Marshal(rules[0])
	if string(data) != `{"toCIDR":["10.0.0.5/32"],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"},{"port":"8443","protocol":"TCP"}]}]}` {
		t.Errorf("the machine rule is %s", data)
	}
	w.end("t1", "vm-1", "DeadlineExceeded", nil)
	w.testStep("t1")
	if run = readRun(t, w, "t1"); !testFinal(run.Status.Phase) || run.Status.FinishedAt == nil || run.Status.Targets[0].Outcome == "" {
		t.Fatalf("a run whose Job ended is %s with %v", run.Status.Phase, outcomesOf(run))
	}
	w.now = w.now.Add(721 * time.Hour)
	w.testStep("t1")
	if len(w.list(v1alpha1.MachineRunKind, ns)) != 0 {
		t.Error("a finished run outlived the retention")
	}
}

// Every refusal, kill and wait of a test run, one row each: what the run becomes, whether a
// Job starts, and the reason the scope's condition Ready gives.
func TestTestRunCombinations(t *testing.T) {
	kill := func(at time.Time) map[string]string {
		return map[string]string{v1alpha1.AnnotationKillRequestedAt: rfc(at)}
	}
	for _, c := range []struct {
		name        string
		testingOff  bool
		noScope     bool
		spec        map[string]interface{}
		annotations map[string]string
		zone        string
		later       time.Duration
		approver    string
		phase       string
		message     string
		jobs        int
		reason      string
	}{
		{name: "starts", phase: v1alpha1.RunRunning, jobs: 1, reason: "Valid"},
		{name: "testing switched off", testingOff: true, phase: v1alpha1.RunFailed, message: MessageTestingDisabled, reason: "TestingDisabled"},
		{name: "no scope", noScope: true, phase: v1alpha1.RunFailed, message: MessageScopeMissing},
		{name: "scope disabled", spec: map[string]interface{}{"enabled": false}, phase: v1alpha1.RunFailed, message: MessageScopeDisabled, reason: "Disabled"},
		{name: "expires now", spec: map[string]interface{}{"expiresAt": rfc(t0)}, phase: v1alpha1.RunFailed, message: MessageScopeExpired, reason: "Expired"},
		{name: "expires a second later", spec: map[string]interface{}{"expiresAt": rfc(t0.Add(time.Second))}, phase: v1alpha1.RunRunning, jobs: 1, reason: "Valid"},
		{name: "a profile that is not passive", spec: map[string]interface{}{"profiles": []interface{}{"exploit"}}, phase: v1alpha1.RunFailed, message: MessageScopeInvalid, reason: "InvalidSpec"},
		{name: "the cluster's nodes", spec: map[string]interface{}{"machineSelector": map[string]interface{}{"matchLabels": map[string]interface{}{v1alpha1.LabelClass: v1alpha1.ClassNode}}}, phase: v1alpha1.RunFailed, message: MessageScopeInvalid, reason: "InvalidSpec"},
		{name: "an empty selector", spec: map[string]interface{}{"machineSelector": map[string]interface{}{}}, phase: v1alpha1.RunFailed, message: MessageScopeInvalid, reason: "InvalidSpec"},
		{name: "a rate above the cap", spec: map[string]interface{}{"rateLimit": map[string]interface{}{"requestsPerSecond": int64(51)}}, phase: v1alpha1.RunFailed, message: MessageScopeInvalid, reason: "InvalidSpec"},
		{name: "a run longer than four hours", spec: map[string]interface{}{"maxRunDuration": "5h"}, phase: v1alpha1.RunFailed, message: MessageScopeInvalid, reason: "InvalidSpec"},
		{name: "a port twice", spec: map[string]interface{}{"ports": []interface{}{int64(443), int64(443)}}, phase: v1alpha1.RunFailed, message: MessageScopeInvalid, reason: "InvalidSpec"},
		{name: "the SSH port", spec: map[string]interface{}{"ports": []interface{}{int64(443), int64(22)}}, phase: v1alpha1.RunFailed, message: MessageScopeInvalid, reason: "InvalidSpec"},
		{name: "the secrets store's port", spec: map[string]interface{}{"ports": []interface{}{int64(443), int64(8200)}}, phase: v1alpha1.RunFailed, message: MessageScopeInvalid, reason: "InvalidSpec"},
		{name: "the secrets store's TLS port", spec: map[string]interface{}{"ports": []interface{}{int64(443), int64(8202)}}, phase: v1alpha1.RunFailed, message: MessageScopeInvalid, reason: "InvalidSpec"},
		{name: "no window", spec: map[string]interface{}{"windowRef": map[string]interface{}{"name": "absent"}}, phase: v1alpha1.RunFailed, message: MessagePatchWindowMissing, reason: "WindowNotFound"},
		{name: "a window that cannot be read", zone: "Mars/Base", phase: v1alpha1.RunFailed, message: MessagePatchWindowInvalid, reason: "WindowInvalid"},
		{name: "the window is closed", later: 8 * time.Hour, phase: v1alpha1.RunPending, reason: "Valid"},
		{name: "not approved", approver: "nobody", phase: v1alpha1.RunAwaitingApproval, reason: "Valid"},
		{name: "approved by the one who asked", approver: "bob@example.com", phase: v1alpha1.RunAwaitingApproval, reason: "Valid"},
		{name: "killed before the run was made", annotations: kill(t0.Add(-2 * time.Hour)), phase: v1alpha1.RunKilled, message: MessageKilled, reason: "Killed"},
		{name: "killed after the run was made", annotations: kill(t0.Add(-30 * time.Minute)), phase: v1alpha1.RunKilled, message: MessageKilled, reason: "Killed"},
		{name: "a kill that cannot be read", annotations: map[string]string{v1alpha1.AnnotationKillRequestedAt: "yesterday"}, phase: v1alpha1.RunKilled, message: MessageKilled, reason: "Killed"},
		{name: "re-armed", annotations: kill(t0.Add(-2 * time.Hour)), spec: map[string]interface{}{"rearmAfter": rfc(t0.Add(-90 * time.Minute))}, phase: v1alpha1.RunRunning, jobs: 1, reason: "Valid"},
		{name: "re-arm not yet due", annotations: kill(t0.Add(-2 * time.Hour)), spec: map[string]interface{}{"rearmAfter": rfc(t0.Add(time.Hour))}, phase: v1alpha1.RunKilled, message: MessageKilled, reason: "Killed"},
		{name: "re-arm set before the kill", annotations: kill(t0.Add(-2 * time.Hour)), spec: map[string]interface{}{"rearmAfter": rfc(t0.Add(-3 * time.Hour))}, phase: v1alpha1.RunKilled, message: MessageKilled, reason: "Killed"},
		{name: "re-arm without a kill", spec: map[string]interface{}{"rearmAfter": rfc(t0.Add(-30 * time.Minute))}, phase: v1alpha1.RunRunning, jobs: 1, reason: "Valid"},
		{name: "a run made before the re-arm", annotations: kill(t0.Add(-2 * time.Hour)), spec: map[string]interface{}{"rearmAfter": rfc(t0.Add(-30 * time.Minute))}, phase: v1alpha1.RunKilled, message: MessageKilled, reason: "Valid"},
		{name: "killed, a selector that cannot be read", annotations: kill(t0.Add(-30 * time.Minute)), spec: map[string]interface{}{"machineSelector": map[string]interface{}{"matchExpressions": []interface{}{map[string]interface{}{"key": "tier", "operator": "Near"}}}}, phase: v1alpha1.RunKilled, message: MessageKilled, reason: "Killed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			zone := c.zone
			if zone == "" {
				zone = "UTC"
			}
			objects := []client.Object{nightly(zone), osMachine("vm-1"), testRun("t1", c.approver == "")}
			if !c.noScope {
				objects = append(objects, testScopeObject(c.spec, c.annotations))
			}
			w := testWorld(t, nil, objects...)
			w.runs.Settings.TestingEnabled = !c.testingOff
			w.now = w.now.Add(c.later)
			if c.approver != "" {
				w.approve("t1", c.approver)
			}
			w.testStep("t1")
			run := readRun(t, w, "t1")
			if run.Status.Phase != c.phase || run.Status.Message != c.message || len(w.jobs()) != c.jobs || len(w.policyNames()) != c.jobs {
				t.Fatalf("the run is %s %q with %d Jobs and %v; want %s %q with %d", run.Status.Phase, run.Status.Message, len(w.jobs()), w.policyNames(), c.phase, c.message, c.jobs)
			}
			for _, target := range run.Status.Targets {
				if c.message != "" && (target.Message != c.message || target.FinishedAt == nil) {
					t.Errorf("the target %s ended %s %q", target.Machine, target.Outcome, target.Message)
				}
			}
			if c.noScope {
				return
			}
			ready := meta.FindStatusCondition(w.scope().Status.Conditions, ConditionReady)
			if ready == nil || ready.Reason != c.reason || (ready.Status == metav1.ConditionTrue) != (c.reason == "Valid") {
				t.Errorf("the scope's condition is %+v; want the reason %s", ready, c.reason)
			}
		})
	}
}

// A kill stops every unfinished run of the scope at once: each Job the run made goes with
// its egress policy and the run ends Killed. A Job that names another run is never touched,
// and the scope records the kill.
func TestKillStopsEveryRunOfTheScopeAndOnlyItsOwnJobs(t *testing.T) {
	w := testWorld(t, nil, nightly("UTC"), testScopeObject(nil, nil), osMachine("vm-1"), osMachine("vm-2"),
		testRun("t1", true, ns+"/vm-1"), testRun("t2", true, ns+"/vm-2"))
	w.testStep("t1")
	w.testStep("t2")
	if len(w.jobs()) != 2 || len(w.policyNames()) != 2 {
		t.Fatalf("two approved runs made %d Jobs and the policies %v", len(w.jobs()), w.policyNames())
	}
	r := &TestRunReconciler{RunReconciler: w.runs}
	scope := newObject(v1alpha1.TestScopeKind)
	scope.SetNamespace(ns)
	scope.SetName("web")
	if got := r.scopeRuns(context.Background(), scope); len(got) != 2 {
		t.Fatalf("the scope's unfinished runs are %v", got)
	}
	if got := r.windowRuns(context.Background(), nightly("UTC")); len(got) != 2 {
		t.Fatalf("the window's unfinished test runs are %v", got)
	}
	other := JobName(ns+"/t2", ns+"/vm-2")
	w.edit(&batchv1.Job{}, jobNS, other, func(o client.Object) {
		o.SetAnnotations(map[string]string{AnnotationRun: ns + "/another"})
	})
	killAt := t0.Add(time.Minute)
	w.edit(newObject(v1alpha1.TestScopeKind), ns, "web", func(o client.Object) {
		o.SetAnnotations(map[string]string{v1alpha1.AnnotationKillRequestedAt: rfc(killAt)})
	})
	w.now = t0.Add(2 * time.Minute)
	w.testStep("t1")
	w.testStep("t2")
	for _, name := range []string{"t1", "t2"} {
		run := readRun(t, w, name)
		if run.Status.Phase != v1alpha1.RunKilled || run.Status.Targets[0].Outcome != string(runresult.Killed) || run.Status.Counts[string(runresult.Killed)] != 1 {
			t.Errorf("the run %s is %s with %+v", name, run.Status.Phase, run.Status.Targets)
		}
	}
	if jobs := w.jobs(); len(jobs) != 1 || jobs[0].Name != other {
		t.Errorf("after the kill the Jobs are %v", jobs)
	}
	if got := w.policyNames(); !slices.Equal(got, []string{other}) {
		t.Errorf("after the kill the egress policies are %v", got)
	}
	if s := w.scope(); s.Status.KilledAt == nil || !s.Status.KilledAt.Time.Equal(killAt) {
		t.Errorf("the scope records the kill at %v", s.Status.KilledAt)
	}
	if got := r.scopeRuns(context.Background(), scope); len(got) != 0 {
		t.Errorf("killed runs are still the scope's unfinished runs: %v", got)
	}
}

// A Job made in a pass whose status write failed is not in the run's status. A kill, or a
// refusal of the scope, before the next pass still stops it with its egress policy: by the
// name the run gives the Job of a machine it names, and by the run the Job names when the
// scope chose the machines. A kill also finds, by the name the run gives it, the Job of a
// machine the scope selects that does not carry the label of the Jobs this controller makes.
func TestAJobTheRunStatusDoesNotRecordIsStopped(t *testing.T) {
	kill := func(o client.Object) {
		o.SetAnnotations(map[string]string{v1alpha1.AnnotationKillRequestedAt: rfc(t0.Add(time.Minute))})
	}
	disable := func(o client.Object) {
		_ = unstructured.SetNestedField(o.(*unstructured.Unstructured).Object, false, "spec", "enabled")
	}
	for _, c := range []struct {
		name    string
		targets []string
		bare    bool
		change  func(client.Object)
		phase   string
		message string
		outcome runresult.Outcome
		ends    []string
	}{
		{name: "killed, a machine the run names", targets: []string{ns + "/vm-1"}, change: kill, phase: v1alpha1.RunKilled, message: MessageKilled, outcome: runresult.Killed, ends: []string{ns + "/vm-1"}},
		{name: "killed, the scope's machines", change: kill, phase: v1alpha1.RunKilled, message: MessageKilled, outcome: runresult.Killed, ends: []string{ns + "/vm-1"}},
		{name: "killed, a machine the run names, the Job unlabelled", targets: []string{ns + "/vm-1"}, bare: true, change: kill, phase: v1alpha1.RunKilled, message: MessageKilled, outcome: runresult.Killed, ends: []string{ns + "/vm-1"}},
		{name: "killed, the scope's machines, the Job unlabelled", bare: true, change: kill, phase: v1alpha1.RunKilled, message: MessageKilled, outcome: runresult.Killed, ends: []string{ns + "/vm-1"}},
		{name: "refused, a machine the run names", targets: []string{ns + "/vm-1"}, change: disable, phase: v1alpha1.RunFailed, message: MessageScopeDisabled, outcome: runresult.Refused, ends: []string{ns + "/vm-1"}},
		{name: "refused, the scope's machines", change: disable, phase: v1alpha1.RunFailed, message: MessageScopeDisabled},
	} {
		t.Run(c.name, func(t *testing.T) {
			fail := false
			w := testWorld(t, &interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if u, ok := obj.(*unstructured.Unstructured); ok && fail && u.GroupVersionKind().Kind == v1alpha1.MachineRunKind.Kind {
					return errors.New("the status write failed")
				}
				return cl.SubResource(sub).Update(ctx, obj, opts...)
			}}, nightly("UTC"), testScopeObject(nil, nil), osMachine("vm-1"), testRun("t1", true, c.targets...))
			fail = true
			if _, err := (&TestRunReconciler{RunReconciler: w.runs}).Reconcile(context.Background(), key("t1")); err == nil {
				t.Fatal("the reconcile hid a failed status write")
			}
			fail = false
			if run := readRun(t, w, "t1"); run.Status.Phase != "" || len(w.jobs()) != 1 || len(w.policyNames()) != 1 {
				t.Fatalf("the pass whose write failed left the run %q with %d Jobs and the policies %v", run.Status.Phase, len(w.jobs()), w.policyNames())
			}
			if c.bare {
				w.edit(&batchv1.Job{}, jobNS, JobName(ns+"/t1", ns+"/vm-1"), func(o client.Object) {
					labels := o.GetLabels()
					delete(labels, LabelManagedBy)
					o.SetLabels(labels)
				})
			}
			w.edit(newObject(v1alpha1.TestScopeKind), ns, "web", c.change)
			w.now = t0.Add(2 * time.Minute)
			w.testStep("t1")
			run := readRun(t, w, "t1")
			if run.Status.Phase != c.phase || run.Status.Message != c.message || len(w.jobs()) != 0 || len(w.policyNames()) != 0 {
				t.Fatalf("the run is %s %q with %d Jobs and the policies %v", run.Status.Phase, run.Status.Message, len(w.jobs()), w.policyNames())
			}
			var machines []string
			for _, target := range run.Status.Targets {
				machines = append(machines, target.Machine)
			}
			if !slices.Equal(machines, c.ends) {
				t.Fatalf("the targets are %+v; want the machines %v", run.Status.Targets, c.ends)
			}
			for _, target := range run.Status.Targets {
				if target.Outcome != string(c.outcome) || target.FinishedAt == nil {
					t.Errorf("the target %s ended %s %q", target.Machine, target.Outcome, target.Message)
				}
			}
		})
	}
}

// A kill stops every unfinished run of a killed scope, whenever the run was made and whether
// or not it had started: a run that started before the kill, a run made after an earlier kill
// and its re-arm that is killed again, and a running run of a scope whose kill request cannot
// be read while its status holds it killed, or after its re-arm. Each ends Killed with its Job
// gone by the name the run gives it, although its status does not record the Job and the Job
// does not carry the label of the Jobs this controller makes, and its egress policy gone. A
// request that cannot be read is named in the scope's condition and never brings back an
// older kill.
func TestAKilledScopeStopsEveryUnfinishedRun(t *testing.T) {
	for _, c := range []struct {
		name       string
		killedAt   time.Time
		rearm      time.Time
		request    string
		at         time.Time
		unreadable bool
	}{
		{name: "a run that started before the kill", request: rfc(t0.Add(-30 * time.Minute)), at: t0.Add(-30 * time.Minute)},
		{name: "a run made after a kill and a re-arm, then killed again", killedAt: t0.Add(-3 * time.Hour), rearm: t0.Add(-2 * time.Hour),
			request: rfc(t0.Add(-30 * time.Minute)), at: t0.Add(-30 * time.Minute)},
		{name: "a request that cannot be read on a scope its status holds killed", killedAt: t0.Add(-3 * time.Hour), request: "soon",
			at: t0.Add(-3 * time.Hour), unreadable: true},
		{name: "a request that cannot be read on a scope re-armed after its kill", killedAt: t0.Add(-3 * time.Hour), rearm: t0.Add(-2 * time.Hour),
			request: "soon", at: t0, unreadable: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			spec := map[string]interface{}{}
			if !c.rearm.IsZero() {
				spec["rearmAfter"] = rfc(c.rearm)
			}
			scope := testScopeObject(spec, map[string]string{v1alpha1.AnnotationKillRequestedAt: c.request})
			if !c.killedAt.IsZero() {
				scope.Object["status"] = map[string]interface{}{"killedAt": rfc(c.killedAt)}
			}
			run := testRun("t1", true)
			run.Object["status"] = map[string]interface{}{"phase": v1alpha1.RunRunning, "startedAt": rfc(t0.Add(-50 * time.Minute)),
				"targets": []interface{}{map[string]interface{}{"machine": ns + "/vm-1"}}}
			name := JobName(ns+"/t1", ns+"/vm-1")
			job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: jobNS, Name: name, UID: "uid-job", Annotations: map[string]string{AnnotationRun: ns + "/t1"}}}
			policy := object(CiliumNetworkPolicyKind, jobNS, name, map[string]interface{}{"spec": map[string]interface{}{}})
			w := testWorld(t, nil, nightly("UTC"), scope, osMachine("vm-1"), run, job, policy)
			w.testStep("t1")
			got := readRun(t, w, "t1")
			if got.Status.Phase != v1alpha1.RunKilled || got.Status.Message != MessageKilled || len(w.jobs()) != 0 || len(w.policyNames()) != 0 {
				t.Fatalf("the run is %s %q with %d Jobs and the policies %v", got.Status.Phase, got.Status.Message, len(w.jobs()), w.policyNames())
			}
			if len(got.Status.Targets) != 1 || got.Status.Targets[0].Machine != ns+"/vm-1" || got.Status.Targets[0].Outcome != string(runresult.Killed) || got.Status.Targets[0].FinishedAt == nil {
				t.Fatalf("the targets are %+v", got.Status.Targets)
			}
			s := w.scope()
			if s.Status.KilledAt == nil || !s.Status.KilledAt.Time.Equal(c.at) {
				t.Errorf("the scope records the kill at %v; want %s", s.Status.KilledAt, c.at)
			}
			ready := meta.FindStatusCondition(s.Status.Conditions, ConditionReady)
			if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "Killed" ||
				strings.Contains(ready.Message, v1alpha1.AnnotationKillRequestedAt) != c.unreadable {
				t.Errorf("the scope's condition is %+v", ready)
			}
		})
	}
}

// A kill of a run whose machines are not fixed yet, when the scope's machines cannot be read,
// still stops at once every Job the run made, with its egress policy, and fails the pass
// without ending the run; the next pass that reads the machines ends it Killed on them.
func TestAKillWhoseMachinesCannotBeReadStopsTheJobsAndTriesAgain(t *testing.T) {
	fail := true
	name := JobName(ns+"/t1", ns+"/vm-1")
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: jobNS, Name: name, UID: "uid-job",
		Labels: map[string]string{LabelManagedBy: ManagedBy}, Annotations: map[string]string{AnnotationRun: ns + "/t1"}}}
	w := testWorld(t, &interceptor.Funcs{List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if u, ok := list.(*unstructured.UnstructuredList); ok && fail && u.GetKind() == v1alpha1.MachineKind.Kind+"List" {
			return errors.New("the machines cannot be read")
		}
		return cl.List(ctx, list, opts...)
	}}, nightly("UTC"), testScopeObject(nil, map[string]string{v1alpha1.AnnotationKillRequestedAt: rfc(t0.Add(-30 * time.Minute))}),
		osMachine("vm-1"), testRun("t1", true), job, object(CiliumNetworkPolicyKind, jobNS, name, map[string]interface{}{"spec": map[string]interface{}{}}))
	if _, err := (&TestRunReconciler{RunReconciler: w.runs}).Reconcile(context.Background(), key("t1")); err == nil {
		t.Fatal("the kill hid that the scope's machines cannot be read")
	}
	if run := readRun(t, w, "t1"); run.Status.Phase != "" || len(w.jobs()) != 0 || len(w.policyNames()) != 0 {
		t.Fatalf("the failed pass left the run %q with %d Jobs and the policies %v", run.Status.Phase, len(w.jobs()), w.policyNames())
	}
	fail = false
	w.testStep("t1")
	run := readRun(t, w, "t1")
	if run.Status.Phase != v1alpha1.RunKilled || len(run.Status.Targets) != 1 || run.Status.Targets[0].Machine != ns+"/vm-1" || run.Status.Targets[0].Outcome != string(runresult.Killed) {
		t.Fatalf("the next pass left the run %s with %+v", run.Status.Phase, run.Status.Targets)
	}
}

// The kill route writes status.killedAt and nothing else, which changes neither the
// generation nor the annotations of the scope: the scope controller wakes on it and sets
// Ready to Killed. Its own writes of the rest of the status do not wake it.
func TestTheScopeControllerWakesOnAKillInTheStatus(t *testing.T) {
	w := testWorld(t, nil, nightly("UTC"), testScopeObject(nil, nil), osMachine("vm-1"))
	r := &TestScopeReconciler{RunReconciler: w.runs}
	step := func(status metav1.ConditionStatus, reason string) {
		t.Helper()
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: "web"}}); err != nil {
			t.Fatal(err)
		}
		if c := meta.FindStatusCondition(w.scope().Status.Conditions, ConditionReady); c == nil || c.Status != status || c.Reason != reason {
			t.Errorf("the scope's condition is %+v; want %s %s", c, status, reason)
		}
	}
	step(metav1.ConditionTrue, scopeReasons[""])

	old := testScopeObject(nil, nil)
	changed := func(value interface{}, field string) *unstructured.Unstructured {
		u := old.DeepCopy()
		if err := unstructured.SetNestedField(u.Object, value, "status", field); err != nil {
			t.Fatal(err)
		}
		return u
	}
	first, second := changed(rfc(t0), "killedAt"), changed(rfc(t0.Add(time.Minute)), "killedAt")
	for _, c := range []struct {
		name     string
		from, to *unstructured.Unstructured
		wakes    bool
	}{
		{"a first kill", old, first, true},
		{"a second kill", first, second, true},
		{"the same status again", first, first.DeepCopy(), false},
		{"the resolved targets", old, changed(int64(3), "resolvedTargets"), false},
	} {
		if got := scopeChanged.Update(event.UpdateEvent{ObjectOld: c.from, ObjectNew: c.to}); got != c.wakes {
			t.Errorf("%s wakes the scope controller: %t, want %t", c.name, got, c.wakes)
		}
	}

	scope := newObject(v1alpha1.TestScopeKind)
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "web"}, scope); err != nil {
		t.Fatal(err)
	}
	patch := client.RawPatch(types.MergePatchType, []byte(`{"status":{"killedAt":"`+rfc(t0)+`"}}`))
	if err := w.c.Status().Patch(context.Background(), scope, patch); err != nil {
		t.Fatal(err)
	}
	step(metav1.ConditionFalse, "Killed")
	if s := w.scope(); s.Status.KilledAt == nil || !s.Status.KilledAt.Time.Equal(t0) {
		t.Errorf("the scope records the kill at %v, want %s", s.Status.KilledAt, rfc(t0))
	}
}

// A scope keeps its own status without a run: a kill made while it has no unfinished run is
// recorded and holds once its request is removed, until the scope is re-armed, so a run made
// after the kill ends Killed; Ready follows the scope as it is re-armed, disabled or expires;
// and the scope is looked at again at its re-arm time or its expiry, whichever is first.
func TestTestScopeStatusWithoutARun(t *testing.T) {
	ctx := context.Background()
	killAt := t0.Add(-2 * time.Hour)
	w := testWorld(t, nil, nightly("UTC"), testScopeObject(nil, map[string]string{v1alpha1.AnnotationKillRequestedAt: rfc(killAt)}),
		osMachine("vm-1"), testRun("t1", true))
	r := &TestScopeReconciler{RunReconciler: w.runs}
	step := func() reconcile.Result {
		t.Helper()
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: "web"}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	ready := func(status metav1.ConditionStatus, reason string) {
		t.Helper()
		if c := meta.FindStatusCondition(w.scope().Status.Conditions, ConditionReady); c == nil || c.Status != status || c.Reason != reason {
			t.Errorf("the scope's condition is %+v; want %s %s", c, status, reason)
		}
	}
	editSpec := func(field string, value interface{}) {
		t.Helper()
		w.edit(newObject(v1alpha1.TestScopeKind), ns, "web", func(o client.Object) {
			_ = unstructured.SetNestedField(o.(*unstructured.Unstructured).Object, value, "spec", field)
		})
	}
	if got := r.windowScopes(ctx, nightly("UTC")); len(got) != 1 || got[0].Name != "web" {
		t.Errorf("the window's scopes are %v", got)
	}
	if res := step(); res.RequeueAfter != 24*time.Hour {
		t.Errorf("the scope is looked at again after %s, not at its expiry", res.RequeueAfter)
	}
	if s := w.scope(); s.Status.KilledAt == nil || !s.Status.KilledAt.Time.Equal(killAt) {
		t.Fatalf("the scope records the kill at %v", s.Status.KilledAt)
	}
	ready(metav1.ConditionFalse, "Killed")
	w.edit(newObject(v1alpha1.TestScopeKind), ns, "web", func(o client.Object) { o.SetAnnotations(nil) })
	step()
	ready(metav1.ConditionFalse, "Killed")
	w.testStep("t1")
	if run := readRun(t, w, "t1"); run.Status.Phase != v1alpha1.RunKilled || run.Status.Message != MessageKilled || len(w.jobs()) != 0 {
		t.Fatalf("a run of a killed scope, made after the kill, the request removed, is %s %q with %d Jobs", run.Status.Phase, run.Status.Message, len(w.jobs()))
	}
	rearm := t0.Add(30 * time.Minute)
	editSpec("rearmAfter", rfc(rearm))
	if res := step(); res.RequeueAfter != 30*time.Minute {
		t.Errorf("the scope is looked at again after %s, not at its re-arm time", res.RequeueAfter)
	}
	ready(metav1.ConditionFalse, "Killed")
	w.now = rearm
	step()
	ready(metav1.ConditionTrue, "Valid")
	editSpec("enabled", false)
	step()
	ready(metav1.ConditionFalse, "Disabled")
	editSpec("enabled", true)
	w.now = t0.Add(24 * time.Hour)
	if res := step(); res.RequeueAfter != 0 {
		t.Errorf("an expired scope is looked at again after %s", res.RequeueAfter)
	}
	ready(metav1.ConditionFalse, "Expired")
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: "absent"}}); err != nil {
		t.Errorf("a scope that is gone gave %v", err)
	}
}

// A scope selects, by label, only machines a test can reach: an empty selector selects
// nothing, the cluster's nodes and quarantined machines are never selected, a scope of an
// Organization reaches no other namespace, and a run that names a machine the scope does not
// select has it refused while the others start.
func TestTestScopeSelectsOnlyReachableMachines(t *testing.T) {
	label := func(u *unstructured.Unstructured, labels map[string]string) *unstructured.Unstructured {
		u.SetLabels(labels)
		return u
	}
	web := map[string]string{v1alpha1.LabelClass: v1alpha1.ClassVirtualMachine, "tier": "web"}
	quarantined := vmObject("vm-q", map[string]interface{}{"os": map[string]interface{}{"family": "ubuntu", "version": "22.04"}, "conditions": identityQuarantine(t0)})
	w := testWorld(t, nil, nightly("UTC"),
		testScopeObject(map[string]interface{}{"machineSelector": map[string]interface{}{"matchLabels": map[string]interface{}{"tier": "web"}}}, nil),
		label(osMachine("vm-1"), web), osMachine("vm-2"), label(quarantined, web),
		label(osMachine("n1"), map[string]string{v1alpha1.LabelClass: v1alpha1.ClassNode, "tier": "web"}),
		testRun("t1", true, ns+"/vm-1", ns+"/vm-2"))
	s := w.scope()
	got, err := testSelected(context.Background(), w.c, s)
	if err != nil || !maps.Equal(got, map[string]bool{ns + "/vm-1": true}) {
		t.Fatalf("the scope selects %v (%v)", got, err)
	}
	empty := *s
	empty.Spec.MachineSelector = metav1.LabelSelector{}
	if got, err := testSelected(context.Background(), w.c, &empty); err != nil || len(got) != 0 {
		t.Errorf("an empty selector selects %v (%v)", got, err)
	}
	org := *s
	org.Namespace, org.Spec.Namespaces = "org-a", []string{ns}
	if got, err := testSelected(context.Background(), w.c, &org); err == nil {
		t.Errorf("a scope of an Organization reaches the platform's namespace: %v", got)
	}
	w.testStep("t1")
	run := readRun(t, w, "t1")
	if want := map[string]string{ns + "/vm-1": "", ns + "/vm-2": string(runresult.Refused)}; !maps.Equal(outcomesOf(run), want) || run.Status.Targets[1].Message != MessageOutsidePolicy {
		t.Fatalf("the targets are %+v", run.Status.Targets)
	}
	if len(w.jobs()) != 1 || w.scope().Status.ResolvedTargets != 1 {
		t.Errorf("%d Jobs; the scope resolved %d machines", len(w.jobs()), w.scope().Status.ResolvedTargets)
	}
}

// A machine whose operating system is not known is refused; no Job and no policy is made.
func TestTestRunRefusesAMachineWithAnUnknownOS(t *testing.T) {
	w := testWorld(t, nil, nightly("UTC"), testScopeObject(nil, nil), vmObject("vm-1", nil), testRun("t1", true))
	w.testStep("t1")
	run := readRun(t, w, "t1")
	if len(run.Status.Targets) != 1 || run.Status.Targets[0].Outcome != string(runresult.Refused) || run.Status.Targets[0].Message != MessageTestOSUnknown || !testFinal(run.Status.Phase) {
		t.Fatalf("the run is %s with %+v", run.Status.Phase, run.Status.Targets)
	}
	if len(w.jobs()) != 0 || len(w.policyNames()) != 0 {
		t.Errorf("a refused machine got %d Jobs and the policies %v", len(w.jobs()), w.policyNames())
	}
}

// A scope that cannot be read fails the reconcile and writes nothing: no status, no Job.
func TestTestRunWritesNothingWhenTheScopeCannotBeRead(t *testing.T) {
	funcs := &interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind().Kind == v1alpha1.TestScopeKind.Kind {
			return errors.New("the API server is unavailable")
		}
		return c.Get(ctx, key, obj, opts...)
	}}
	w := testWorld(t, funcs, nightly("UTC"), testScopeObject(nil, nil), osMachine("vm-1"), testRun("t1", true))
	if _, err := (&TestRunReconciler{RunReconciler: w.runs}).Reconcile(context.Background(), key("t1")); err == nil {
		t.Fatal("a scope that cannot be read gave no error")
	}
	if run := readRun(t, w, "t1"); run.Status.Phase != "" || len(run.Status.Targets) != 0 || len(w.jobs()) != 0 {
		t.Errorf("the run became %s with %d Jobs", run.Status.Phase, len(w.jobs()))
	}
}

func TestCheckTestScope(t *testing.T) {
	valid := func() *v1alpha1.TestScope {
		return &v1alpha1.TestScope{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "web"}, Spec: v1alpha1.TestScopeSpec{
			Enabled:         true,
			MachineSelector: metav1.LabelSelector{MatchLabels: map[string]string{"tier": "web"}},
			Profiles:        []string{runner.ProfileWebPassive, runner.ProfileNetworkPassive},
			Approvers:       []string{"alice@example.com"},
			ExpiresAt:       metav1.NewTime(t0.Add(time.Hour)),
		}}
	}
	for _, c := range []struct {
		name   string
		change func(*v1alpha1.TestScope)
		ok     bool
	}{
		{name: "valid", change: func(*v1alpha1.TestScope) {}, ok: true},
		{name: "its own namespace named", change: func(s *v1alpha1.TestScope) { s.Spec.Namespaces = []string{"org-a"} }, ok: true},
		{name: "every port and the highest rate and duration", change: func(s *v1alpha1.TestScope) {
			s.Spec.Ports, s.Spec.MaxRunDuration = []int32{1, 65535}, "4h"
			s.Spec.RateLimit = &v1alpha1.RateLimit{RequestsPerSecond: v1alpha1.MaxTestRequestsPerSecond}
		}, ok: true},
		{name: "no profile", change: func(s *v1alpha1.TestScope) { s.Spec.Profiles = nil }},
		{name: "an active profile", change: func(s *v1alpha1.TestScope) { s.Spec.Profiles = []string{"exploit"} }},
		{name: "a profile twice", change: func(s *v1alpha1.TestScope) {
			s.Spec.Profiles = []string{runner.ProfileWebPassive, runner.ProfileWebPassive}
		}},
		{name: "port 0", change: func(s *v1alpha1.TestScope) { s.Spec.Ports = []int32{0} }},
		{name: "port 65536", change: func(s *v1alpha1.TestScope) { s.Spec.Ports = []int32{65536} }},
		{name: "a port twice", change: func(s *v1alpha1.TestScope) { s.Spec.Ports = []int32{80, 80} }},
		{name: "the SSH port", change: func(s *v1alpha1.TestScope) { s.Spec.Ports = []int32{443, 22} }},
		{name: "the secrets store's port", change: func(s *v1alpha1.TestScope) { s.Spec.Ports = []int32{443, 8200} }},
		{name: "the secrets store's TLS port", change: func(s *v1alpha1.TestScope) { s.Spec.Ports = []int32{443, 8202} }},
		{name: "a negative rate", change: func(s *v1alpha1.TestScope) { s.Spec.RateLimit = &v1alpha1.RateLimit{RequestsPerSecond: -1} }},
		{name: "a rate above the cap", change: func(s *v1alpha1.TestScope) { s.Spec.RateLimit = &v1alpha1.RateLimit{RequestsPerSecond: 51} }},
		{name: "a duration above four hours", change: func(s *v1alpha1.TestScope) { s.Spec.MaxRunDuration = "4h1s" }},
		{name: "a duration of zero", change: func(s *v1alpha1.TestScope) { s.Spec.MaxRunDuration = "0s" }},
		{name: "a duration that is not one", change: func(s *v1alpha1.TestScope) { s.Spec.MaxRunDuration = "a while" }},
		{name: "an empty selector", change: func(s *v1alpha1.TestScope) { s.Spec.MachineSelector = metav1.LabelSelector{} }},
		{name: "a selector that cannot be read", change: func(s *v1alpha1.TestScope) {
			s.Spec.MachineSelector = metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "tier", Operator: "Near"}}}
		}},
		{name: "the cluster's nodes", change: func(s *v1alpha1.TestScope) {
			s.Spec.MachineSelector.MatchLabels = map[string]string{v1alpha1.LabelClass: v1alpha1.ClassNode}
		}},
		{name: "no approver", change: func(s *v1alpha1.TestScope) { s.Spec.Approvers = nil }},
		{name: "no expiry", change: func(s *v1alpha1.TestScope) { s.Spec.ExpiresAt = metav1.Time{} }},
		{name: "another namespace", change: func(s *v1alpha1.TestScope) { s.Spec.Namespaces = []string{"org-a", "org-b"} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := valid()
			c.change(s)
			if err := CheckTestScope(s); (err == nil) != c.ok {
				t.Errorf("CheckTestScope = %v; want ok %v", err, c.ok)
			}
		})
	}
}

func TestKillState(t *testing.T) {
	ptr := func(at time.Time) *metav1.Time { m := metav1.NewTime(at); return &m }
	for _, c := range []struct {
		name       string
		killedAt   *metav1.Time
		annotation string
		rearm      *metav1.Time
		at         time.Time
		killed     bool
		unreadable bool
	}{
		{name: "never killed"},
		{name: "never killed, re-arm set", rearm: ptr(t0.Add(-time.Hour))},
		{name: "killed by the status", killedAt: ptr(t0.Add(-time.Hour)), at: t0.Add(-time.Hour), killed: true},
		{name: "a later request", killedAt: ptr(t0.Add(-2 * time.Hour)), annotation: rfc(t0.Add(-time.Hour)), at: t0.Add(-time.Hour), killed: true},
		{name: "an earlier request", killedAt: ptr(t0.Add(-time.Hour)), annotation: rfc(t0.Add(-2 * time.Hour)), at: t0.Add(-time.Hour), killed: true},
		{name: "a request that cannot be read", annotation: "soon", at: t0, killed: true, unreadable: true},
		// An unreadable request never revives an older kill as a boundary: a scope re-armed
		// after its last kill is killed again from now.
		{name: "a request that cannot be read, re-armed", killedAt: ptr(t0.Add(-2 * time.Hour)), annotation: "soon", rearm: ptr(t0.Add(-time.Hour)), at: t0, killed: true, unreadable: true},
		{name: "a request that cannot be read, the kill holding", killedAt: ptr(t0.Add(-2 * time.Hour)), annotation: "soon", rearm: ptr(t0.Add(time.Hour)), at: t0.Add(-2 * time.Hour), killed: true, unreadable: true},
		{name: "a request that cannot be read on a killed scope", killedAt: ptr(t0.Add(-2 * time.Hour)), annotation: "soon", at: t0.Add(-2 * time.Hour), killed: true, unreadable: true},
		{name: "re-armed", annotation: rfc(t0.Add(-2 * time.Hour)), rearm: ptr(t0.Add(-time.Hour)), at: t0.Add(-2 * time.Hour)},
		{name: "re-armed now", annotation: rfc(t0.Add(-2 * time.Hour)), rearm: ptr(t0), at: t0.Add(-2 * time.Hour)},
		{name: "re-arm due later", annotation: rfc(t0.Add(-2 * time.Hour)), rearm: ptr(t0.Add(time.Second)), at: t0.Add(-2 * time.Hour), killed: true},
		{name: "re-arm at the kill", annotation: rfc(t0.Add(-2 * time.Hour)), rearm: ptr(t0.Add(-2 * time.Hour)), at: t0.Add(-2 * time.Hour), killed: true},
		{name: "killed again after a re-arm", annotation: rfc(t0.Add(-time.Minute)), rearm: ptr(t0.Add(-time.Hour)), at: t0.Add(-time.Minute), killed: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := &v1alpha1.TestScope{}
			s.Status.KilledAt, s.Spec.RearmAfter = c.killedAt, c.rearm
			if c.annotation != "" {
				s.Annotations = map[string]string{v1alpha1.AnnotationKillRequestedAt: c.annotation}
			}
			at, killed, unreadable := KillState(s, t0)
			if !at.Equal(c.at) || killed != c.killed || unreadable != c.unreadable {
				t.Errorf("KillState = %v %v %v; want %v %v %v", at, killed, unreadable, c.at, c.killed, c.unreadable)
			}
		})
	}
}

// The egress policy of a test Job reaches the machine's address on the scope's ports only
// (never the SSH port or a port of the secrets store), the evidence store and DNS; a name,
// no port, a port out of range, the SSH port or a port of the secrets store gives no policy.
func TestTestEgressReachesTheMachineOnTheScopesPortsOnly(t *testing.T) {
	s := Settings{JobNamespace: jobNS, OpenBaoAddress: "http://openbao.openbao.svc.cluster.local:8200", EvidenceEndpoint: "https://s3.example"}
	u, err := s.TestEgress("j", "10.0.0.5", []int32{80, 443})
	if err != nil {
		t.Fatal(err)
	}
	if u.GetNamespace() != jobNS || u.GetName() != "j" || u.GroupVersionKind() != CiliumNetworkPolicyKind {
		t.Fatalf("the policy is %s %s/%s", u.GroupVersionKind(), u.GetNamespace(), u.GetName())
	}
	data, err := json.Marshal(u.Object["spec"])
	if err != nil {
		t.Fatal(err)
	}
	want := `{"egress":[` +
		`{"toCIDR":["10.0.0.5/32"],"toPorts":[{"ports":[{"port":"80","protocol":"TCP"},{"port":"443","protocol":"TCP"}]}]},` +
		`{"toFQDNs":[{"matchName":"s3.example"}],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]},` +
		`{"toEndpoints":[{"matchLabels":{"k8s-app":"kube-dns","k8s:io.kubernetes.pod.namespace":"kube-system"}}],` +
		`"toPorts":[{"ports":[{"port":"53","protocol":"UDP"},{"port":"53","protocol":"TCP"}],"rules":{"dns":[{"matchPattern":"*"}]}}]}],` +
		`"endpointSelector":{"matchLabels":{"batch.kubernetes.io/job-name":"j"}}}`
	if string(data) != want {
		t.Fatalf("the policy is\n%s\nwant\n%s", data, want)
	}
	if u, err = s.TestEgress("j", "fd00::5", []int32{443}); err != nil {
		t.Fatal(err)
	}
	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "egress")
	if cidr := rules[0].(map[string]interface{})["toCIDR"]; cidr.([]interface{})[0] != "fd00::5/128" {
		t.Errorf("the machine rule of an IPv6 address is %v", cidr)
	}
	for _, c := range []struct {
		address string
		ports   []int32
	}{{"vm-1.example", []int32{443}}, {"10.0.0.5", nil}, {"10.0.0.5", []int32{0}}, {"10.0.0.5", []int32{65536}}, {"10.0.0.5", []int32{443, 22}}, {"10.0.0.5", []int32{443, 8200}}, {"10.0.0.5", []int32{443, 8202}}} {
		if _, err := s.TestEgress("j", c.address, c.ports); err == nil {
			t.Errorf("%s on %v gave a policy", c.address, c.ports)
		}
	}
}

// The reconciler of test runs leaves every other kind of run alone, and the reconciler of
// scans leaves test runs alone.
func TestTestRunsHaveOneReconciler(t *testing.T) {
	w := testWorld(t, nil, nightly("UTC"), testScopeObject(nil, nil), osMachine("vm-1"), testRun("t1", true), factsRun("f1"))
	if _, err := (&TestRunReconciler{RunReconciler: w.runs}).Reconcile(context.Background(), key("f1")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.runs.Reconcile(context.Background(), key("t1")); err != nil {
		t.Fatal(err)
	}
	if f, r := readRun(t, w, "f1"), readRun(t, w, "t1"); f.Status.Phase != "" || r.Status.Phase != "" || len(w.jobs()) != 0 {
		t.Errorf("the facts run is %q and the test run %q with %d Jobs", f.Status.Phase, r.Status.Phase, len(w.jobs()))
	}
}

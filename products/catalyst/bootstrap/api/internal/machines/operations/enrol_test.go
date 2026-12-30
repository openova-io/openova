package operations

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// fakeEraser is the versions of the enrolment credentials held in OpenBao, each named
// path@version: held marks the versions that are there, paths records every destroy in
// order, and err makes every destroy fail.
type fakeEraser struct {
	held  map[string]bool
	paths []string
	err   error
}

func versionAt(path string, version int64) string {
	return path + "@" + strconv.FormatInt(version, 10)
}

func (e *fakeEraser) Destroy(_ context.Context, path string, version int64) error {
	if e.err != nil {
		return e.err
	}
	e.paths = append(e.paths, versionAt(path, version))
	delete(e.held, versionAt(path, version))
	return nil
}

// enrolRun is an enrol run of machine made with version 1 of its credential.
func enrolRun(name, machine string) *unstructured.Unstructured {
	u := runObject(name, ns+"/"+machine)
	_ = unstructured.SetNestedField(u.Object, v1alpha1.RunKindEnrol, "spec", "kind")
	_ = unstructured.SetNestedField(u.Object, int64(1), "spec", "credentialVersion")
	return u
}

// enrolWorld is a world whose policy "nodes" selects the virtual machines and has the
// profile vulnerability, so a run of it that is not an enrol run ends with a match.
func enrolWorld(t *testing.T, objects ...client.Object) (*world, *fakeEraser) {
	spec := policySpec("", "inventory", "vulnerability")
	spec["machineSelector"] = map[string]interface{}{"matchLabels": map[string]interface{}{v1alpha1.LabelClass: v1alpha1.ClassVirtualMachine}}
	node := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: NodeServiceAccount, Namespace: jobNS},
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "pull"}}}
	w := newWorld(t, nil, append([]client.Object{scanPolicy(ns, spec), node}, objects...)...)
	eraser := &fakeEraser{held: map[string]bool{}}
	w.runs.Eraser = eraser
	return w, eraser
}

var (
	vm1Credential = runner.EnrolSecret(runner.Ref{Namespace: ns, Name: "vm-1"})
	vm1Version1   = versionAt(vm1Credential, 1)
)

// An enrol run on a machine not yet enrolled starts one SSH Job with the task enrol and
// no pin, and erases nothing while the Job runs. The Job's result pins the host keys the
// machine offered after the enrolment, which marks it enrolled; the run ends without a
// match although its policy has the profile vulnerability, the egress policy of the Job
// is removed and the one-time credential of the machine is erased.
func TestEnrolRunPinsTheMachineAndErasesItsCredential(t *testing.T) {
	w, eraser := enrolWorld(t, vmObject("vm-1", nil), enrolRun("enrol-1", "vm-1"))
	run := w.startFacts("enrol-1")
	job := JobName(ns+"/enrol-1", ns+"/vm-1")
	if run.Status.Targets[0].JobName != job || len(w.jobs()) != 1 {
		t.Fatalf("the target did not start its Job: %+v", run.Status.Targets[0])
	}
	pod := w.jobs()[0].Spec.Template.Spec
	if pod.ServiceAccountName != SSHServiceAccount(ns) || len(pod.Containers) != 1 || pod.Containers[0].Name != runner.TaskEnrol ||
		pod.Containers[0].Args[0] != "--task="+runner.TaskEnrol || !slices.Contains(pod.Containers[0].Args, "--mode="+runner.ModeSSH) ||
		!slices.Contains(pod.Containers[0].Args, "--openbao-address="+w.runs.Settings.OpenBaoAddress) {
		t.Fatalf("the Job is not the enrol Job: %s %+v", pod.ServiceAccountName, pod.Containers)
	}
	if slices.ContainsFunc(pod.Containers[0].Args, func(a string) bool { return strings.HasPrefix(a, "--pinned-host-keys=") }) {
		t.Fatal("the enrol Job carries a pin")
	}
	if !slices.Contains(pod.Containers[0].Args, "--enrol-version=1") {
		t.Fatalf("the enrol Job does not read the version of the credential its run names: %v", pod.Containers[0].Args)
	}
	if len(w.list(CiliumNetworkPolicyKind, jobNS)) != 1 || len(eraser.paths) != 0 {
		t.Fatalf("the running Job has no egress policy, or the credential was erased while it runs: %v", eraser.paths)
	}
	w.now = w.now.Add(time.Minute)
	w.end("enrol-1", "vm-1", "", map[string]string{runner.TaskEnrol: factsDone(t, runresult.Succeeded, "enrolled as catalyst-ops; ", "key-a")})
	run, after := w.step("enrol-1")
	if run.Status.Phase != v1alpha1.RunSucceeded || run.Status.Targets[0].Outcome != string(runresult.Succeeded) || run.Status.Match != nil {
		t.Fatalf("the run did not end Succeeded without a match: %s %+v %+v", run.Status.Phase, run.Status.Targets[0], run.Status.Match)
	}
	if after != w.runs.Settings.Retention {
		t.Fatalf("the ended run asked for %s, want the retention", after)
	}
	m := w.machine("vm-1")
	if !Enrolled(m) || m.Status.HostKeys[0].SHA256 != "key-a" || !meta.IsStatusConditionTrue(m.Status.Conditions, v1alpha1.ConditionEnrolled) {
		t.Fatalf("the run did not pin the key and enrol the machine: %+v %+v", m.Status.HostKeys, m.Status.Conditions)
	}
	if n := len(w.list(CiliumNetworkPolicyKind, jobNS)); n != 0 {
		t.Fatalf("%d egress policies remain after the Job ended", n)
	}
	if !slices.Equal(eraser.paths, []string{vm1Version1}) {
		t.Fatalf("erased %v, want version 1 of the credential of vm-1 %s", eraser.paths, vm1Version1)
	}
}

// An ended enrol run destroys only the version of the credential it was made with: run 1
// ends and erases version 1, enrolment 2 writes version 2, and run 1, reconciled again
// before its retention ends, destroys version 1 again and leaves version 2 for run 2.
func TestEnrolRunErasesOnlyItsOwnCredential(t *testing.T) {
	w, eraser := enrolWorld(t, vmObject("vm-1", nil), enrolRun("enrol-1", "vm-1"))
	eraser.held[vm1Version1] = true
	w.startFacts("enrol-1")
	w.end("enrol-1", "vm-1", "", map[string]string{runner.TaskEnrol: factsDone(t, runresult.AuthFailed, "refused")})
	if run, _ := w.step("enrol-1"); run.Status.Phase != v1alpha1.RunFailed || eraser.held[vm1Version1] {
		t.Fatalf("the ended run did not destroy version 1: %s %v", run.Status.Phase, eraser.held)
	}
	vm1Version2 := versionAt(vm1Credential, 2)
	eraser.held[vm1Version2] = true
	w.now = w.now.Add(time.Minute)
	if _, after := w.step("enrol-1"); after <= 0 {
		t.Fatalf("the ended run did not wait for its retention: %s", after)
	}
	if !eraser.held[vm1Version2] || !slices.Equal(eraser.paths, []string{vm1Version1, vm1Version1}) {
		t.Fatalf("run 1 destroyed %v and left %v, want version 1 twice and version 2 held", eraser.paths, eraser.held)
	}
}

// The enrol Job reads the version of the credential its run names; a run that names none
// starts no Job.
func TestEnrolArgsNameTheCredentialVersion(t *testing.T) {
	w, _ := enrolWorld(t)
	m, err := v1alpha1.MachineFromUnstructured(vmObject("vm-1", nil))
	if err != nil {
		t.Fatal(err)
	}
	u := enrolRun("enrol-1", "vm-1")
	_ = unstructured.SetNestedField(u.Object, int64(7), "spec", "credentialVersion")
	run, err := v1alpha1.MachineRunFromUnstructured(u)
	if err != nil {
		t.Fatal(err)
	}
	args, err := w.runs.Settings.EnrolArgs(run, m)
	if err != nil || args[0] != "--task="+runner.TaskEnrol || args[len(args)-1] != "--enrol-version=7" {
		t.Fatalf("the enrol arguments are %v (%v), want the task enrol and --enrol-version=7", args, err)
	}
	run.Spec.CredentialVersion = 0
	if args, err := w.runs.Settings.EnrolArgs(run, m); err == nil || !strings.Contains(err.Error(), ns+"/enrol-1") {
		t.Fatalf("a run without a credential version gave %v (%v)", args, err)
	}
}

// An enrol run holds the credential of its machine until it ends, in any way it ends;
// another machine's run, or a run of another kind, holds none.
func TestEnrolLive(t *testing.T) {
	target := ns + "/vm-1"
	for _, c := range []struct {
		name, kind, target, phase string
		want                      bool
	}{
		{"not started", v1alpha1.RunKindEnrol, target, "", true},
		{"pending", v1alpha1.RunKindEnrol, target, v1alpha1.RunPending, true},
		{"running", v1alpha1.RunKindEnrol, target, v1alpha1.RunRunning, true},
		{"succeeded", v1alpha1.RunKindEnrol, target, v1alpha1.RunSucceeded, false},
		{"partially failed", v1alpha1.RunKindEnrol, target, v1alpha1.RunPartiallyFailed, false},
		{"failed", v1alpha1.RunKindEnrol, target, v1alpha1.RunFailed, false},
		{"cancelled", v1alpha1.RunKindEnrol, target, v1alpha1.RunCancelled, false},
		{"killed", v1alpha1.RunKindEnrol, target, v1alpha1.RunKilled, false},
		{"another machine", v1alpha1.RunKindEnrol, ns + "/vm-2", v1alpha1.RunRunning, false},
		{"a facts run", v1alpha1.RunKindFacts, target, v1alpha1.RunRunning, false},
	} {
		run := &v1alpha1.MachineRun{Spec: v1alpha1.MachineRunSpec{Kind: c.kind, Targets: []string{c.target}}, Status: v1alpha1.MachineRunStatus{Phase: c.phase}}
		if got := EnrolLive(run, target); got != c.want {
			t.Errorf("%s: live %v, want %v", c.name, got, c.want)
		}
	}
}

// Whatever the outcome, the credential is erased when the run ends: the Job failed, the
// machine is enrolled already and the run is refused, or SSH is not configured.
func TestEnrolRunErasesTheCredentialOnEveryEnd(t *testing.T) {
	for _, c := range []struct {
		name    string
		status  map[string]interface{}
		noBao   bool
		job     string
		outcome runresult.Outcome
		message string
	}{
		{name: "the runner was refused", job: factsDone(t, runresult.AuthFailed, "the machine refused the enrolment credential"), outcome: runresult.AuthFailed},
		{name: "the Job failed", job: factsDone(t, runresult.Failed, "the step sudoers failed"), outcome: runresult.Failed},
		{name: "already enrolled", status: map[string]interface{}{"hostKeys": []interface{}{map[string]interface{}{"type": "ssh-ed25519", "sha256": "key-a", "pinnedAt": t0.UTC().Format(time.RFC3339)}}},
			outcome: runresult.Refused, message: MessageOutsidePolicy},
		{name: "a pinned record only", status: map[string]interface{}{"pinnedFingerprint": map[string]interface{}{"machineID": "m-1"}},
			outcome: runresult.Refused, message: MessageOutsidePolicy},
		{name: "SSH not configured", noBao: true, outcome: runresult.Refused, message: MessageSSHNotConfigured},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, eraser := enrolWorld(t, vmObject("vm-1", c.status), enrolRun("enrol-1", "vm-1"))
			if c.noBao {
				w.runs.Settings.OpenBaoAddress = ""
			}
			run := w.startFacts("enrol-1")
			if c.job != "" {
				w.end("enrol-1", "vm-1", "", map[string]string{runner.TaskEnrol: c.job})
				run, _ = w.step("enrol-1")
			}
			if run.Status.Phase != v1alpha1.RunFailed || run.Status.Targets[0].Outcome != string(c.outcome) || c.message != "" && run.Status.Targets[0].Message != c.message {
				t.Fatalf("the run did not fail with %s %q: %s %+v", c.outcome, c.message, run.Status.Phase, run.Status.Targets[0])
			}
			if !slices.Contains(eraser.paths, vm1Version1) {
				t.Fatalf("the credential was not erased: %v", eraser.paths)
			}
			if c.status == nil && Enrolled(w.machine("vm-1")) {
				t.Fatal("a run that failed enrolled the machine")
			}
		})
	}
}

// An erase that fails keeps the ended run and is tried again: the reconcile returns the
// error, and the next reconcile of the ended run erases before it waits for the retention.
func TestEnrolRunTriesTheEraseAgainUntilItSucceeds(t *testing.T) {
	w, eraser := enrolWorld(t, vmObject("vm-1", nil), enrolRun("enrol-1", "vm-1"))
	w.startFacts("enrol-1")
	w.end("enrol-1", "vm-1", "", map[string]string{runner.TaskEnrol: factsDone(t, runresult.AuthFailed, "refused")})
	eraser.err = errors.New("openbao answered 503")
	// The ending reconcile writes the outcome, then fails on the erase; so does every
	// later one, also past the retention, and the run is not deleted.
	for _, now := range []time.Time{w.now, w.now.Add(time.Minute), w.now.Add(w.runs.Settings.Retention + time.Hour)} {
		w.now = now
		if _, err := w.runs.Reconcile(context.Background(), key("enrol-1")); err == nil || !strings.Contains(err.Error(), ns+"/vm-1") {
			t.Fatalf("a failed erase was not returned at %s: %v", now, err)
		}
	}
	if runs := w.list(v1alpha1.MachineRunKind, ns); len(runs) != 1 {
		t.Fatal("the run was deleted before its credential was erased")
	}
	run, err := v1alpha1.MachineRunFromUnstructured(&w.list(v1alpha1.MachineRunKind, ns)[0])
	if err != nil || run.Status.Phase != v1alpha1.RunFailed {
		t.Fatalf("the outcome was not written before the erase: %+v %v", run.Status, err)
	}
	eraser.err = nil
	w.now = t0.Add(time.Minute)
	if _, after := w.step("enrol-1"); after <= 0 || !slices.Equal(eraser.paths, []string{vm1Version1}) {
		t.Fatalf("the next reconcile did not erase and wait for the retention: %s %v", after, eraser.paths)
	}
}

// Without an eraser an ended enrol run is an error, never a credential kept in silence;
// a run of another kind needs none.
func TestEnrolRunWithoutAnEraserIsAnError(t *testing.T) {
	w, _ := enrolWorld(t, vmObject("vm-1", nil), enrolRun("enrol-1", "vm-1"), factsRun("f1"))
	w.runs.Eraser = nil
	w.startFacts("enrol-1")
	w.end("enrol-1", "vm-1", "", map[string]string{runner.TaskEnrol: factsDone(t, runresult.AuthFailed, "refused")})
	if _, err := w.runs.Reconcile(context.Background(), key("enrol-1")); err == nil || !strings.Contains(err.Error(), "OpenBao is not configured") {
		t.Fatalf("an ended enrol run without an eraser gave %v", err)
	}
	w.startFacts("f1")
	w.end("f1", "vm-1", "", map[string]string{runner.TaskFacts: factsDone(t, runresult.AuthFailed, "refused")})
	if run, _ := w.step("f1"); run.Status.Phase != v1alpha1.RunFailed {
		t.Fatalf("the facts run did not end: %s", run.Status.Phase)
	}
}

// An enrol run reaches only a machine over SSH that is not enrolled yet.
func TestEnrolEligibility(t *testing.T) {
	r := &RunReconciler{}
	keys := []interface{}{map[string]interface{}{"type": "ssh-ed25519", "sha256": "key-a", "pinnedAt": t0.UTC().Format(time.RFC3339)}}
	for _, c := range []struct {
		name string
		u    *unstructured.Unstructured
		want bool
	}{
		{"a virtual machine not enrolled", vmObject("vm-1", nil), true},
		{"enrolled with host keys", vmObject("vm-1", map[string]interface{}{"hostKeys": keys}), false},
		{"enrolled with a pinned record", vmObject("vm-1", map[string]interface{}{"pinnedFingerprint": map[string]interface{}{"machineID": "m-1"}}), false},
		{"without an address", vmObject("vm-1", map[string]interface{}{"primaryAddress": ""}), false},
		{"stale", vmObject("vm-1", map[string]interface{}{"phase": v1alpha1.PhaseStale}), false},
		{"quarantined", vmObject("vm-1", map[string]interface{}{"conditions": identityQuarantine(t0)}), false},
		{"a node", machineObject("n-1", "22.04", false), false},
	} {
		m, err := v1alpha1.MachineFromUnstructured(c.u)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := r.eligible(context.Background(), v1alpha1.RunKindEnrol, c.u, m); err != nil || got != c.want {
			t.Errorf("%s: eligible %v (%v), want %v", c.name, got, err, c.want)
		}
	}
}

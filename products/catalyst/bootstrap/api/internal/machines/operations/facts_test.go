package operations

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// vmObject is an active virtual machine at 10.0.0.5, seen by the enumeration "e1" of the
// source "vms", with the given status fields on top.
func vmObject(name string, status map[string]interface{}) *unstructured.Unstructured {
	st := map[string]interface{}{"phase": v1alpha1.PhaseActive, "primaryAddress": "10.0.0.5", "lastEnumerationId": "e1"}
	for k, v := range status {
		st[k] = v
	}
	u := object(v1alpha1.MachineKind, ns, name, map[string]interface{}{
		"spec":   map[string]interface{}{"sourceRef": map[string]interface{}{"name": "vms"}, "externalId": name, "class": v1alpha1.ClassVirtualMachine},
		"status": st,
	})
	u.SetLabels(map[string]string{v1alpha1.LabelClass: v1alpha1.ClassVirtualMachine})
	return u
}

// identityQuarantine is the condition of a machine quarantined for its identity at t.
func identityQuarantine(t time.Time) []interface{} {
	return []interface{}{map[string]interface{}{"type": v1alpha1.ConditionQuarantined, "status": "True",
		"reason": v1alpha1.ReasonIdentityMismatch, "message": MessageHostKeyChanged, "lastTransitionTime": t.UTC().Format(time.RFC3339)}}
}

// factsWorld is a world whose policy "nodes" selects the virtual machines, with the
// service account of the node Jobs (and its pull secret) and the given objects.
func factsWorld(t *testing.T, funcs *interceptor.Funcs, objects ...client.Object) *world {
	spec := policySpec("", "inventory")
	spec["machineSelector"] = map[string]interface{}{"matchLabels": map[string]interface{}{v1alpha1.LabelClass: v1alpha1.ClassVirtualMachine}}
	node := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: NodeServiceAccount, Namespace: jobNS},
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "pull"}}}
	return newWorld(t, funcs, append([]client.Object{scanPolicy(ns, spec), node}, objects...)...)
}

// recordCreates records the kind and name of every object created, in order.
func recordCreates(created *[]string) *interceptor.Funcs {
	return &interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		kind := obj.GetObjectKind().GroupVersionKind().Kind
		switch obj.(type) {
		case *corev1.ServiceAccount:
			kind = "ServiceAccount"
		case *batchv1.Job:
			kind = "Job"
		}
		*created = append(*created, kind+"/"+obj.GetName())
		return c.Create(ctx, obj, opts...)
	}}
}

func factsRun(name string) *unstructured.Unstructured {
	u := runObject(name)
	_ = unstructured.SetNestedField(u.Object, v1alpha1.RunKindFacts, "spec", "kind")
	return u
}

// startFacts steps the run until its one target started or finished.
func (w *world) startFacts(name string) *v1alpha1.MachineRun {
	w.t.Helper()
	for i := 0; i < 4; i++ {
		run, _ := w.step(name)
		if run != nil && len(run.Status.Targets) == 1 && (run.Status.Targets[0].JobName != "" || run.Status.Targets[0].Outcome != "") {
			return run
		}
	}
	w.t.Fatalf("the run %s started no target", name)
	return nil
}

func (w *world) machine(name string) *v1alpha1.Machine {
	w.t.Helper()
	for _, u := range w.list(v1alpha1.MachineKind, ns) {
		if u.GetName() == name {
			m, err := v1alpha1.MachineFromUnstructured(&u)
			if err != nil {
				w.t.Fatal(err)
			}
			return m
		}
	}
	w.t.Fatalf("no machine %s", name)
	return nil
}

func factsDone(t *testing.T, outcome runresult.Outcome, message string, keys ...string) string {
	return factsDoneAs(t, &runresult.Fingerprint{MachineID: "m-1"}, outcome, message, keys...)
}

// factsDoneAs is the result of a facts run that read the identifiers f.
func factsDoneAs(t *testing.T, f *runresult.Fingerprint, outcome runresult.Outcome, message string, keys ...string) string {
	d := runresult.Document{Outcome: outcome, Completed: true, Message: message, Fingerprint: f}
	for _, k := range keys {
		d.HostKeys = append(d.HostKeys, runresult.HostKey{Type: "ssh-ed25519", SHA256: k})
	}
	return encode(t, d)
}

// A facts run on a virtual machine creates, in this order, the service account of the
// machine's namespace (with the pull secrets of the node account), the egress policy of
// the Job and the Job; collecting it removes the policy and pins the host key the machine
// offered, which marks it enrolled. The next run carries the pin, and a run whose machine
// offered another key quarantines the machine.
func TestFactsRunPinsTheHostKeysAndQuarantinesOnAChange(t *testing.T) {
	var created []string
	w := factsWorld(t, recordCreates(&created), vmObject("vm-1", nil), factsRun("f1"))
	run := w.startFacts("f1")
	job := JobName(ns+"/f1", ns+"/vm-1")
	if run.Status.Targets[0].JobName != job {
		t.Fatalf("the target did not start the Job: %+v", run.Status.Targets[0])
	}
	sa := SSHServiceAccount(ns)
	if want := []string{"ServiceAccount/" + sa, "CiliumNetworkPolicy/" + job, "Job/" + job}; !slices.Equal(created, want) {
		t.Fatalf("created %v, want %v", created, want)
	}
	// The Job owns its policy, so the policy goes with the Job also when the run is
	// deleted before it collected the Job.
	egress := w.list(CiliumNetworkPolicyKind, jobNS)
	if len(egress) != 1 || len(egress[0].GetOwnerReferences()) != 1 {
		t.Fatalf("the egress policy has no single owner: %+v", egress)
	}
	if owner := egress[0].GetOwnerReferences()[0]; owner.APIVersion != "batch/v1" || owner.Kind != "Job" || owner.Name != job ||
		owner.UID == "" || owner.UID != w.jobs()[0].UID {
		t.Fatalf("the egress policy is not owned by the Job %s (uid %s): %+v", job, w.jobs()[0].UID, owner)
	}
	got := &corev1.ServiceAccount{}
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: jobNS, Name: sa}, got); err != nil || len(got.ImagePullSecrets) != 1 || got.ImagePullSecrets[0].Name != "pull" {
		t.Fatalf("the service account %s does not carry the pull secret of the node account: %+v %v", sa, got.ImagePullSecrets, err)
	}
	pod := w.jobs()[0].Spec.Template.Spec
	if pod.ServiceAccountName != sa || len(pod.Containers) != 1 || pod.Containers[0].Name != runner.TaskFacts ||
		!slices.Contains(pod.Containers[0].Args, "--openbao-address="+w.runs.Settings.OpenBaoAddress) {
		t.Fatalf("the Job is not the facts Job of %s: %s %+v", sa, pod.ServiceAccountName, pod.Containers)
	}
	if g := pod.TerminationGracePeriodSeconds; g == nil || time.Duration(*g)*time.Second < runner.CancelGrace {
		t.Fatalf("the pod may be killed before a cancelled run has removed its work folder from the machine: grace period %v", g)
	}
	if slices.ContainsFunc(pod.Containers[0].Args, func(a string) bool { return strings.HasPrefix(a, "--pinned-host-keys=") }) {
		t.Fatal("the first run carries a pin")
	}
	w.end("f1", "vm-1", "", map[string]string{runner.TaskFacts: factsDone(t, runresult.Succeeded, "", "key-a")})
	run, _ = w.step("f1")
	if run.Status.Targets[0].Outcome != string(runresult.Succeeded) {
		t.Fatalf("the target did not succeed: %+v", run.Status.Targets[0])
	}
	if n := len(w.list(CiliumNetworkPolicyKind, jobNS)); n != 0 {
		t.Fatalf("%d egress policies remain after the Job ended", n)
	}
	m := w.machine("vm-1")
	if len(m.Status.HostKeys) != 1 || m.Status.HostKeys[0].SHA256 != "key-a" || !meta.IsStatusConditionTrue(m.Status.Conditions, v1alpha1.ConditionEnrolled) ||
		m.Status.PinnedFingerprint == nil || m.Status.PinnedFingerprint.MachineID != "m-1" {
		t.Fatalf("the first run did not pin the key, record the identifiers and enrol the machine: %+v %+v %+v", m.Status.HostKeys, m.Status.PinnedFingerprint, m.Status.Conditions)
	}

	if err := w.c.Create(context.Background(), factsRun("f2")); err != nil {
		t.Fatal(err)
	}
	w.startFacts("f2")
	second := slices.IndexFunc(w.jobs(), func(j batchv1.Job) bool { return j.Name == JobName(ns+"/f2", ns+"/vm-1") })
	if second < 0 || !slices.Contains(w.jobs()[second].Spec.Template.Spec.Containers[0].Args, `--pinned-host-keys=[{"type":"ssh-ed25519","sha256":"key-a"}]`) {
		t.Fatalf("the second run does not carry the pin: %d", second)
	}
	w.now = w.now.Add(time.Minute)
	w.end("f2", "vm-1", "", map[string]string{runner.TaskFacts: factsDone(t, runresult.IdentityMismatch, MessageHostKeyChanged, "key-b")})
	run, _ = w.step("f2")
	m = w.machine("vm-1")
	c := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionQuarantined)
	if run.Status.Targets[0].Outcome != string(runresult.IdentityMismatch) || c == nil || c.Status != metav1.ConditionTrue ||
		c.Reason != v1alpha1.ReasonIdentityMismatch || m.Status.HostKeys[0].SHA256 != "key-a" {
		t.Fatalf("a changed host key did not quarantine the machine and keep the pin: %+v %+v %+v", run.Status.Targets[0], c, m.Status.HostKeys)
	}
}

// A machine quarantined for its identity is refused until a complete enumeration of its
// source saw it after the quarantine began; then a facts run that reads the recorded
// identifiers clears the quarantine and pins the keys it offered.
func TestFactsRunClearsAnIdentityQuarantineAfterAnEnumeration(t *testing.T) {
	since := t0.Add(-time.Hour)
	vm := vmObject("vm-1", map[string]interface{}{"conditions": identityQuarantine(since), "pinnedFingerprint": map[string]interface{}{"machineID": "m-1"},
		"hostKeys": []interface{}{map[string]interface{}{"type": "ssh-ed25519", "sha256": "key-a", "pinnedAt": since.Add(-time.Hour).UTC().Format(time.RFC3339)}}})
	w := factsWorld(t, nil, vm, factsRun("f1"))
	w.step("f1")
	run, _ := w.step("f1")
	if len(w.jobs()) != 0 || slices.ContainsFunc(run.Status.Targets, func(t v1alpha1.RunTarget) bool { return t.JobName != "" }) {
		t.Fatalf("a quarantined machine with no enumeration since was run: %+v", run.Status.Targets)
	}
	source := object(v1alpha1.MachineSourceKind, ns, "vms", map[string]interface{}{"status": map[string]interface{}{"lastEnumeration": map[string]interface{}{
		"id": "e1", "complete": true, "sightings": int64(1), "created": int64(0), "markedStale": int64(0),
		"startedAt": t0.Add(-40 * time.Minute).UTC().Format(time.RFC3339), "finishedAt": t0.Add(-30 * time.Minute).UTC().Format(time.RFC3339)}}})
	if err := w.c.Create(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	if err := w.c.Create(context.Background(), factsRun("f2")); err != nil {
		t.Fatal(err)
	}
	if run = w.startFacts("f2"); run.Status.Targets[0].JobName == "" {
		t.Fatalf("a clearable machine was not run: %+v", run.Status.Targets[0])
	}
	// The clearing run carries no pin: with the old key pinned the runner would refuse
	// the key of the rebuilt machine, and the quarantine would never clear.
	clearingJob := slices.IndexFunc(w.jobs(), func(j batchv1.Job) bool { return j.Name == JobName(ns+"/f2", ns+"/vm-1") })
	if clearingJob < 0 {
		t.Fatal("no Job of the clearing run")
	}
	if args := w.jobs()[clearingJob].Spec.Template.Spec.Containers[0].Args; slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--pinned-host-keys=") }) {
		t.Fatalf("the clearing run carries the old pin: %v", args)
	}
	w.end("f2", "vm-1", "", map[string]string{runner.TaskFacts: factsDone(t, runresult.Succeeded, "", "key-b")})
	w.step("f2")
	m := w.machine("vm-1")
	if meta.IsStatusConditionTrue(m.Status.Conditions, v1alpha1.ConditionQuarantined) || len(m.Status.HostKeys) != 1 || m.Status.HostKeys[0].SHA256 != "key-b" {
		t.Fatalf("the run did not clear the quarantine and pin the new key: %+v %+v", m.Status.Conditions, m.Status.HostKeys)
	}
}

// factsRunWith creates the facts run name, starts it on vm-1 and collects it with the
// result doc; it returns the run's one target.
func (w *world) factsRunWith(run *unstructured.Unstructured, doc string) v1alpha1.RunTarget {
	w.t.Helper()
	if err := w.c.Create(context.Background(), run); err != nil {
		w.t.Fatal(err)
	}
	w.startFacts(run.GetName())
	w.now = w.now.Add(time.Minute)
	w.end(run.GetName(), "vm-1", "", map[string]string{runner.TaskFacts: doc})
	got, _ := w.step(run.GetName())
	return got.Status.Targets[0]
}

// The review's scenario: a clone made from the enrolled machine's image, with its baked
// host keys and machine id, answers at the address. Its firmware identifier is not the
// recorded one, so the machine is quarantined and the pin and record are kept.
func TestFactsRunQuarantinesACloneWithTheBakedHostKeys(t *testing.T) {
	w := factsWorld(t, nil, vmObject("vm-1", nil))
	enrolled := &runresult.Fingerprint{FirmwareUUID: "fw-1", MachineID: "m-1"}
	if tg := w.factsRunWith(factsRun("f1"), factsDoneAs(t, enrolled, runresult.Succeeded, "", "key-a")); tg.Outcome != string(runresult.Succeeded) {
		t.Fatalf("the first run did not succeed: %+v", tg)
	}
	clone := &runresult.Fingerprint{FirmwareUUID: "fw-2", MachineID: "m-1"}
	tg := w.factsRunWith(factsRun("f2"), factsDoneAs(t, clone, runresult.Succeeded, "", "key-a"))
	m := w.machine("vm-1")
	c := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionQuarantined)
	if tg.Outcome != string(runresult.IdentityMismatch) || c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonIdentityMismatch ||
		c.Message != MessageFingerprintChanged || m.Status.PinnedFingerprint == nil || m.Status.PinnedFingerprint.FirmwareUUID != "fw-1" {
		t.Fatalf("the clone was accepted as the enrolled machine: %+v %+v %+v", tg, c, m.Status.PinnedFingerprint)
	}
}

// A machine of the declared source whose source reports no identifier is enrolled by
// its first run with the identifiers that run read; a later run that reads another
// machine id quarantines it, and a run that read only an identifier the record does
// not hold compared nothing: it is not a match and changes nothing.
func TestFactsRunRecordsTheIdentityWhenTheSourceReportsNone(t *testing.T) {
	w := factsWorld(t, nil, vmObject("vm-1", nil))
	if m := w.machine("vm-1"); m.Spec.SourceRef.Name != "vms" || m.Status.Fingerprint != nil {
		t.Fatalf("the machine is not one of the source with no identifier: %+v %+v", m.Spec.SourceRef, m.Status.Fingerprint)
	}
	w.factsRunWith(factsRun("f1"), factsDone(t, runresult.Succeeded, "", "key-a"))
	m := w.machine("vm-1")
	if m.Status.PinnedFingerprint == nil || m.Status.PinnedFingerprint.MachineID != "m-1" || !meta.IsStatusConditionTrue(m.Status.Conditions, v1alpha1.ConditionEnrolled) {
		t.Fatalf("the first run did not enrol the machine with its identifiers: %+v %+v", m.Status.PinnedFingerprint, m.Status.Conditions)
	}
	pinnedAt := m.Status.HostKeys[0].PinnedAt
	tg := w.factsRunWith(factsRun("f2"), factsDoneAs(t, &runresult.Fingerprint{FirmwareUUID: "fw-9"}, runresult.Succeeded, "", "key-a"))
	if m = w.machine("vm-1"); tg.Outcome != string(runresult.Failed) || !strings.Contains(tg.Message, MessageIdentityNotCompared) ||
		meta.IsStatusConditionTrue(m.Status.Conditions, v1alpha1.ConditionQuarantined) || !m.Status.HostKeys[0].PinnedAt.Equal(&pinnedAt) {
		t.Fatalf("a run with nothing to compare was taken as a match: %+v %+v %+v", tg, m.Status.Conditions, m.Status.HostKeys)
	}
	tg = w.factsRunWith(factsRun("f3"), factsDoneAs(t, &runresult.Fingerprint{MachineID: "m-2"}, runresult.Succeeded, "", "key-a"))
	m = w.machine("vm-1")
	if c := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionQuarantined); tg.Outcome != string(runresult.IdentityMismatch) ||
		c == nil || c.Reason != v1alpha1.ReasonIdentityMismatch || m.Status.PinnedFingerprint.MachineID != "m-1" {
		t.Fatalf("another machine id did not quarantine the machine: %+v %+v %+v", tg, c, m.Status.PinnedFingerprint)
	}
}

// A first run pins nothing while a quarantine the inventory set during the run holds.
func TestFirstFactsRunNeverPinsWhileAQuarantineHolds(t *testing.T) {
	w := factsWorld(t, nil, vmObject("vm-1", nil), factsRun("f1"))
	w.startFacts("f1")
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(v1alpha1.MachineKind)
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "vm-1"}, u); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedSlice(u.Object, []interface{}{map[string]interface{}{"type": v1alpha1.ConditionQuarantined, "status": "True",
		"reason": v1alpha1.ReasonAddressConflict, "message": "another machine has the address", "lastTransitionTime": t0.UTC().Format(time.RFC3339)}}, "status", "conditions")
	if err := w.c.Status().Update(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	w.end("f1", "vm-1", "", map[string]string{runner.TaskFacts: factsDone(t, runresult.Succeeded, "", "key-a")})
	run, _ := w.step("f1")
	m := w.machine("vm-1")
	if tg := run.Status.Targets[0]; tg.Outcome != string(runresult.Failed) || !strings.Contains(tg.Message, ReasonQuarantineHeld) ||
		len(m.Status.HostKeys) != 0 || m.Status.PinnedFingerprint != nil || meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionQuarantined).Reason != v1alpha1.ReasonAddressConflict {
		t.Fatalf("the first run pinned under a quarantine: %+v %+v %+v", tg, m.Status.HostKeys, m.Status.Conditions)
	}
}

// A Job's result is applied only to the Machine it was made for: a Machine deleted and
// made again under the same name has another uid, and the result is dropped.
func TestFactsResultForAnotherMachineUIDIsDropped(t *testing.T) {
	vm := vmObject("vm-1", nil)
	vm.SetUID("uid-old")
	w := factsWorld(t, nil, vm, factsRun("f1"))
	w.startFacts("f1")
	if got := w.jobs()[0].Annotations[AnnotationMachineUID]; got != "uid-old" {
		t.Fatalf("the Job carries the machine uid %q", got)
	}
	if err := w.c.Delete(context.Background(), vm.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	again := vmObject("vm-1", nil)
	if err := w.c.Create(context.Background(), again); err != nil {
		t.Fatal(err)
	}
	w.end("f1", "vm-1", "", map[string]string{runner.TaskFacts: factsDone(t, runresult.Succeeded, "", "key-a")})
	run, _ := w.step("f1")
	m := w.machine("vm-1")
	if tg := run.Status.Targets[0]; m.UID == "uid-old" || tg.Outcome != string(runresult.Failed) || !strings.Contains(tg.Message, ReasonMachineReplaced) ||
		len(m.Status.HostKeys) != 0 || m.Status.PinnedFingerprint != nil {
		t.Fatalf("the result of the old machine's Job was applied to the new one (uid %s): %+v %+v", m.UID, tg, m.Status.HostKeys)
	}
}

// A rebuilt machine has new identifiers: a clearing run whose spec.targets names it, the
// person's act, takes its new identity; the same run naming no target does not.
func TestNamedClearingRunTakesARebuiltMachinesIdentity(t *testing.T) {
	since := t0.Add(-time.Hour)
	source := object(v1alpha1.MachineSourceKind, ns, "vms", map[string]interface{}{"status": map[string]interface{}{"lastEnumeration": map[string]interface{}{
		"id": "e1", "complete": true, "sightings": int64(1), "created": int64(0), "markedStale": int64(0),
		"startedAt": t0.Add(-40 * time.Minute).UTC().Format(time.RFC3339), "finishedAt": t0.Add(-30 * time.Minute).UTC().Format(time.RFC3339)}}})
	vm := vmObject("vm-1", map[string]interface{}{"conditions": identityQuarantine(since), "pinnedFingerprint": map[string]interface{}{"machineID": "m-1"},
		"hostKeys": []interface{}{map[string]interface{}{"type": "ssh-ed25519", "sha256": "key-a", "pinnedAt": since.Add(-time.Hour).UTC().Format(time.RFC3339)}}})
	w := factsWorld(t, nil, vm, source)
	rebuilt := &runresult.Fingerprint{MachineID: "m-2"}
	w.factsRunWith(factsRun("f1"), factsDoneAs(t, rebuilt, runresult.Succeeded, "", "key-b"))
	if m := w.machine("vm-1"); !meta.IsStatusConditionTrue(m.Status.Conditions, v1alpha1.ConditionQuarantined) || m.Status.PinnedFingerprint.MachineID != "m-1" {
		t.Fatalf("a run naming no target took the rebuilt machine's identity: %+v %+v", m.Status.Conditions, m.Status.PinnedFingerprint)
	}
	named := factsRun("f2")
	_ = unstructured.SetNestedStringSlice(named.Object, []string{ns + "/vm-1"}, "spec", "targets")
	w.factsRunWith(named, factsDoneAs(t, rebuilt, runresult.Succeeded, "", "key-b"))
	m := w.machine("vm-1")
	if meta.IsStatusConditionTrue(m.Status.Conditions, v1alpha1.ConditionQuarantined) || m.Status.PinnedFingerprint.MachineID != "m-2" || m.Status.HostKeys[0].SHA256 != "key-b" {
		t.Fatalf("the named clearing run did not take the rebuilt machine's identity: %+v %+v %+v", m.Status.Conditions, m.Status.PinnedFingerprint, m.Status.HostKeys)
	}
}

// A facts run clears an identity quarantine only when it started after the quarantine
// began and a complete enumeration that finished after the quarantine began saw the
// machine (its id is the machine's last enumeration). A quarantine for another reason is
// never cleared by a facts run.
func TestClearingNeedsARunAndAnEnumerationAfterTheQuarantine(t *testing.T) {
	since := t0.Add(-time.Hour)
	for name, c := range map[string]struct {
		finished, started time.Time
		complete          bool
		id, reason        string
		want              bool
	}{
		"enumeration and run after the quarantine": {since.Add(time.Minute), since.Add(2 * time.Minute), true, "e1", v1alpha1.ReasonIdentityMismatch, true},
		"enumeration before the quarantine":        {since.Add(-time.Minute), since.Add(2 * time.Minute), true, "e1", v1alpha1.ReasonIdentityMismatch, false},
		"run started before the quarantine":        {since.Add(time.Minute), since.Add(-time.Minute), true, "e1", v1alpha1.ReasonIdentityMismatch, false},
		"incomplete enumeration":                   {since.Add(time.Minute), since.Add(2 * time.Minute), false, "e1", v1alpha1.ReasonIdentityMismatch, false},
		"another enumeration":                      {since.Add(time.Minute), since.Add(2 * time.Minute), true, "e2", v1alpha1.ReasonIdentityMismatch, false},
		"a quarantine for another reason":          {since.Add(time.Minute), since.Add(2 * time.Minute), true, "e1", v1alpha1.ReasonDuplicateIdentity, false},
	} {
		t.Run(name, func(t *testing.T) {
			source := object(v1alpha1.MachineSourceKind, ns, "vms", map[string]interface{}{"status": map[string]interface{}{"lastEnumeration": map[string]interface{}{
				"id": c.id, "complete": c.complete, "sightings": int64(1), "created": int64(0), "markedStale": int64(0),
				"startedAt": c.finished.Add(-time.Minute).UTC().Format(time.RFC3339), "finishedAt": c.finished.UTC().Format(time.RFC3339)}}})
			conditions := identityQuarantine(since)
			conditions[0].(map[string]interface{})["reason"] = c.reason
			w := factsWorld(t, nil, vmObject("vm-1", map[string]interface{}{"conditions": conditions}), source)
			got, err := w.runs.clearing(context.Background(), w.machine("vm-1"), c.started)
			if err != nil || got != c.want {
				t.Fatalf("clearing is %v (%v), want %v", got, err, c.want)
			}
		})
	}
}

// Without the address of OpenBao the controller has no CA to sign with: a facts run is
// refused and nothing is created.
func TestFactsRunIsRefusedWithoutOpenBao(t *testing.T) {
	w := factsWorld(t, nil, vmObject("vm-1", nil), factsRun("f1"))
	w.runs.Settings.OpenBaoAddress = ""
	run := w.startFacts("f1")
	if tg := run.Status.Targets[0]; tg.Outcome != string(runresult.Refused) || !strings.Contains(tg.Message, MessageSSHNotConfigured) || len(w.jobs()) != 0 {
		t.Fatalf("the run was not refused as not configured: %+v", tg)
	}
	if n := len(w.list(CiliumNetworkPolicyKind, jobNS)); n != 0 {
		t.Fatalf("%d egress policies were created", n)
	}
}

// A machine whose address is a name, not an IP address, cannot be held to one address by
// the egress policy: its facts run is refused and nothing is created.
func TestFactsRunIsRefusedForANameAsTheAddress(t *testing.T) {
	w := factsWorld(t, nil, vmObject("vm-1", map[string]interface{}{"primaryAddress": "vm-1.example"}), factsRun("f1"))
	run := w.startFacts("f1")
	if tg := run.Status.Targets[0]; tg.Outcome != string(runresult.Refused) || !strings.Contains(tg.Message, MessageNotAnAddress) || len(w.jobs()) != 0 {
		t.Fatalf("the run was not refused as not an address: %+v", tg)
	}
	if n := len(w.list(CiliumNetworkPolicyKind, jobNS)); n != 0 {
		t.Fatalf("%d egress policies were created", n)
	}
}

// A Job that cannot be made takes its egress policy with it: no policy is left without
// the Job that owns it.
func TestFactsRunRemovesThePolicyOfAJobThatCannotBeMade(t *testing.T) {
	refuse := &interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if _, ok := obj.(*batchv1.Job); ok {
			return errors.New("the API server refused the Job")
		}
		return c.Create(ctx, obj, opts...)
	}}
	w := factsWorld(t, refuse, vmObject("vm-1", nil), factsRun("f1"))
	var err error
	for i := 0; i < 4 && err == nil; i++ {
		_, err = w.runs.Reconcile(context.Background(), key("f1"))
	}
	if err == nil || !strings.Contains(err.Error(), "the API server refused the Job") {
		t.Fatalf("the refused Job gave no error: %v", err)
	}
	if n := len(w.list(CiliumNetworkPolicyKind, jobNS)); n != 0 {
		t.Fatalf("%d egress policies remain without their Job", n)
	}
}

// A facts Job that is gone before it was collected fails the target with no result and
// leaves no egress policy behind.
func TestFactsRunWhoseJobIsGoneFailsWithNoResult(t *testing.T) {
	w := factsWorld(t, nil, vmObject("vm-1", nil), factsRun("f1"))
	run := w.startFacts("f1")
	if err := w.c.Delete(context.Background(), &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: jobNS, Name: run.Status.Targets[0].JobName}}); err != nil {
		t.Fatal(err)
	}
	run, _ = w.step("f1")
	if tg := run.Status.Targets[0]; tg.Outcome != string(runresult.Failed) || !strings.Contains(tg.Message, runresult.MessageNoResult) {
		t.Fatalf("a gone Job did not fail the target with no result: %+v", tg)
	}
	if n := len(w.list(CiliumNetworkPolicyKind, jobNS)); n != 0 {
		t.Fatalf("%d egress policies remain after the Job was gone", n)
	}
}

// The facts Job's Pod has no token of its account but the one projected for OpenBao,
// read-only, at the file the runner logs in with.
func TestSSHJobProjectsTheTokenTheRunnerReads(t *testing.T) {
	w := factsWorld(t, nil, vmObject("vm-1", nil), factsRun("f1"))
	w.startFacts("f1")
	pod := w.jobs()[0].Spec.Template.Spec
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatalf("the Pod mounts the token of its account: %v", pod.AutomountServiceAccountToken)
	}
	sa := &corev1.ServiceAccount{}
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: jobNS, Name: SSHServiceAccount(ns)}, sa); err != nil ||
		sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken {
		t.Fatalf("the service account mounts its token: %v %v", sa.AutomountServiceAccountToken, err)
	}
	i := slices.IndexFunc(pod.Volumes, func(v corev1.Volume) bool { return v.Name == "openbao-token" })
	if i < 0 || pod.Volumes[i].Projected == nil || len(pod.Volumes[i].Projected.Sources) != 1 || pod.Volumes[i].Projected.Sources[0].ServiceAccountToken == nil {
		t.Fatalf("the Pod has no projected token: %+v", pod.Volumes)
	}
	token := pod.Volumes[i].Projected.Sources[0].ServiceAccountToken
	if token.Audience != TokenAudience || token.ExpirationSeconds == nil || *token.ExpirationSeconds != TokenSeconds {
		t.Fatalf("the projected token is not OpenBao's: %+v", token)
	}
	mounts := pod.Containers[0].VolumeMounts
	j := slices.IndexFunc(mounts, func(m corev1.VolumeMount) bool { return m.Name == "openbao-token" })
	if j < 0 || !mounts[j].ReadOnly || mounts[j].MountPath+"/"+token.Path != runner.NodeEnv().TokenFile {
		t.Fatalf("the token is not mounted read-only at %s: %+v", runner.NodeEnv().TokenFile, mounts)
	}
}

// Every container of the facts Job trusts the listener CA of OpenBao: the ConfigMap the
// store writes is mounted read-only and its file is named where the shared loader reads it.
func TestSSHJobMountsTheListenerCATheRunnerTrusts(t *testing.T) {
	w := factsWorld(t, nil, vmObject("vm-1", nil), factsRun("f1"))
	w.startFacts("f1")
	pod := w.jobs()[0].Spec.Template.Spec
	i := slices.IndexFunc(pod.Volumes, func(v corev1.Volume) bool { return v.Name == "openbao-listener-ca" })
	if i < 0 || pod.Volumes[i].ConfigMap == nil || pod.Volumes[i].ConfigMap.Name != "openbao-listener-ca" {
		t.Fatalf("the Pod has no volume of the listener CA: %+v", pod.Volumes)
	}
	for _, c := range pod.Containers {
		j := slices.IndexFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "openbao-listener-ca" })
		if j < 0 || !c.VolumeMounts[j].ReadOnly || c.VolumeMounts[j].MountPath+"/ca.crt" != runner.StoreCAPath {
			t.Fatalf("container %s does not mount the listener CA read-only at %s: %+v", c.Name, runner.StoreCADir, c.VolumeMounts)
		}
		k := slices.IndexFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == "CATALYST_OPENBAO_CA_FILE" })
		if k < 0 || c.Env[k].Value != "/etc/openbao-listener-ca/ca.crt" {
			t.Fatalf("container %s does not name the listener CA file: %+v", c.Name, c.Env)
		}
	}
}

// An identity quarantine that replaces a quarantine for another reason begins when it is
// set, not when the other began; a mismatch seen again keeps that time.
func TestIdentityQuarantineReplacesAnotherWithItsOwnTime(t *testing.T) {
	st := v1alpha1.MachineStatus{Conditions: []metav1.Condition{{Type: v1alpha1.ConditionQuarantined, Status: metav1.ConditionTrue,
		Reason: v1alpha1.ReasonDuplicateIdentity, LastTransitionTime: metav1.NewTime(t0.Add(-2 * time.Hour))}}}
	doc := runresult.Document{Outcome: runresult.IdentityMismatch, Message: MessageHostKeyChanged}
	if changed, _ := ApplyIdentity(&st, &doc, Clearing{}, t0); !changed {
		t.Fatal("the identity quarantine did not replace the other")
	}
	c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionQuarantined)
	if c == nil || c.Reason != v1alpha1.ReasonIdentityMismatch || c.Message != MessageHostKeyChanged || !c.LastTransitionTime.Time.Equal(t0) {
		t.Fatalf("the identity quarantine is %+v, want it to begin at %s", c, t0)
	}
	if changed, _ := ApplyIdentity(&st, &doc, Clearing{}, t0.Add(time.Hour)); changed {
		t.Fatal("the same mismatch changed the quarantine")
	}
	if c = meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionQuarantined); !c.LastTransitionTime.Time.Equal(t0) {
		t.Fatalf("the same mismatch moved the quarantine to %s", c.LastTransitionTime)
	}
}

func TestSSHEligible(t *testing.T) {
	quarantined := machineObject("q", "22.04", true)
	plain := machineObject("p", "22.04", false)
	for _, c := range []struct {
		name      string
		mutate    func(*v1alpha1.Machine)
		u         *unstructured.Unstructured
		clearable bool
		want      bool
	}{
		{"virtual machine", nil, plain, false, true},
		{"host", func(m *v1alpha1.Machine) { m.Spec.Class = v1alpha1.ClassHost }, plain, false, true},
		{"node", func(m *v1alpha1.Machine) { m.Spec.Class = v1alpha1.ClassNode }, plain, false, false},
		{"stale", func(m *v1alpha1.Machine) { m.Status.Phase = "Stale" }, plain, false, false},
		{"no address", func(m *v1alpha1.Machine) { m.Status.PrimaryAddress = "" }, plain, false, false},
		{"the namespace of the node account", func(m *v1alpha1.Machine) { m.Namespace = "node" }, plain, false, false},
		{"quarantined", nil, quarantined, false, false},
		{"quarantined and clearable", nil, quarantined, true, true},
	} {
		m := &v1alpha1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "m"},
			Spec:   v1alpha1.MachineSpec{Class: v1alpha1.ClassVirtualMachine},
			Status: v1alpha1.MachineStatus{Phase: v1alpha1.PhaseActive, PrimaryAddress: "10.0.0.5"}}
		if c.mutate != nil {
			c.mutate(m)
		}
		if got := SSHEligible(c.u, m, c.clearable); got != c.want {
			t.Errorf("%s: eligible %v, want %v", c.name, got, c.want)
		}
	}
}

func TestApplyIdentity(t *testing.T) {
	pinnedAt := metav1.NewTime(t0.Add(-time.Hour))
	pins := []v1alpha1.HostKey{{Type: "ssh-ed25519", SHA256: "key-a", PinnedAt: pinnedAt}}
	keys := func(k ...string) []runresult.HostKey {
		out := []runresult.HostKey{}
		for _, s := range k {
			out = append(out, runresult.HostKey{Type: "ssh-ed25519", SHA256: s})
		}
		return out
	}
	quarantined := []metav1.Condition{{Type: v1alpha1.ConditionQuarantined, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonIdentityMismatch, Message: MessageHostKeyChanged}}
	conflict := []metav1.Condition{{Type: v1alpha1.ConditionQuarantined, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonAddressConflict}}
	id := func(s string) *runresult.Fingerprint { return &runresult.Fingerprint{MachineID: s} }
	rec := &v1alpha1.Fingerprint{MachineID: "m-1"}
	enrolled := v1alpha1.MachineStatus{HostKeys: pins, PinnedFingerprint: rec}
	held := v1alpha1.MachineStatus{HostKeys: pins, PinnedFingerprint: rec, Conditions: quarantined}
	ok := func(f *runresult.Fingerprint, k ...string) runresult.Document {
		return runresult.Document{Outcome: runresult.Succeeded, HostKeys: keys(k...), Fingerprint: f}
	}
	for _, c := range []struct {
		name        string
		st          v1alpha1.MachineStatus
		doc         runresult.Document
		clearing    Clearing
		changed     bool
		quarantined bool
		pin         string
		recorded    string // the machine identifier recorded after the run
		reason      string
		mismatch    bool // the result became IdentityMismatch
	}{
		{name: "the first run pins and records", doc: ok(id("m-1"), "key-a"), changed: true, pin: "key-a", recorded: "m-1"},
		{name: "the same key and identifier change nothing", st: enrolled, doc: ok(id("m-1"), "key-a"), pin: "key-a", recorded: "m-1"},
		{name: "another key quarantines", st: enrolled, doc: ok(id("m-1"), "key-b"), changed: true, quarantined: true, pin: "key-a", recorded: "m-1", mismatch: true},
		{name: "no key at all quarantines", st: enrolled, doc: ok(id("m-1")), changed: true, quarantined: true, pin: "key-a", recorded: "m-1", mismatch: true},
		{name: "the runner's mismatch quarantines", doc: runresult.Document{Outcome: runresult.IdentityMismatch, Message: MessageHostKeyChanged}, changed: true, quarantined: true, mismatch: true},
		{name: "an identifier other than the source's quarantines", st: v1alpha1.MachineStatus{Fingerprint: rec}, doc: ok(id("m-2"), "key-a"), changed: true, quarantined: true, mismatch: true},
		{name: "a clone with the pinned key and another identifier quarantines", st: enrolled, doc: ok(id("m-2"), "key-a"), changed: true, quarantined: true, pin: "key-a", recorded: "m-1", mismatch: true},
		{name: "a run that compared nothing is not a match", st: enrolled, doc: ok(nil, "key-a"), pin: "key-a", recorded: "m-1", reason: MessageIdentityNotCompared},
		{name: "a first run that read no identifier pins nothing", doc: ok(nil, "key-a"), reason: MessageNothingToRecord},
		{name: "a failed run changes nothing", doc: runresult.Document{Outcome: runresult.Failed, HostKeys: keys("key-a")}},
		{name: "the quarantine holds without clearing", st: held, doc: ok(id("m-1"), "key-a"), quarantined: true, pin: "key-a", recorded: "m-1", reason: MessageQuarantineHeld},
		{name: "a first run never pins under another quarantine", st: v1alpha1.MachineStatus{Conditions: conflict}, doc: ok(id("m-1"), "key-a"),
			clearing: Clearing{Allowed: true, Named: true}, quarantined: true, reason: MessageQuarantineHeld},
		{name: "clearing with the recorded identifier re-pins and clears", st: held, doc: ok(id("m-1"), "key-b"), clearing: Clearing{Allowed: true}, changed: true, pin: "key-b", recorded: "m-1"},
		{name: "clearing with another identifier keeps the quarantine", st: held, doc: ok(id("m-2"), "key-b"), clearing: Clearing{Allowed: true},
			changed: true, quarantined: true, pin: "key-a", recorded: "m-1", mismatch: true},
		{name: "clearing that compared nothing does not clear", st: held, doc: ok(nil, "key-b"), clearing: Clearing{Allowed: true}, quarantined: true, pin: "key-a", recorded: "m-1", reason: MessageIdentityNotCompared},
		{name: "a named clearing takes a rebuilt machine's identity", st: held, doc: ok(id("m-2"), "key-b"), clearing: Clearing{Allowed: true, Named: true}, changed: true, pin: "key-b", recorded: "m-2"},
		{name: "a named run before the enumeration does not clear", st: held, doc: ok(id("m-2"), "key-b"), clearing: Clearing{Named: true},
			changed: true, quarantined: true, pin: "key-a", recorded: "m-1", mismatch: true},
	} {
		st := c.st
		st.Conditions = slices.Clone(c.st.Conditions)
		changed, reason := ApplyIdentity(&st, &c.doc, c.clearing, t0)
		pin, recorded := "", ""
		if len(st.HostKeys) > 0 {
			pin = st.HostKeys[0].SHA256
		}
		if st.PinnedFingerprint != nil {
			recorded = st.PinnedFingerprint.MachineID
		}
		q := meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionQuarantined)
		if changed != c.changed || q != c.quarantined || pin != c.pin || recorded != c.recorded || reason != c.reason ||
			(c.doc.Outcome == runresult.IdentityMismatch) != c.mismatch {
			t.Errorf("%s: changed %v quarantined %v pin %q recorded %q reason %q outcome %s, want %v %v %q %q %q mismatch %v", c.name,
				changed, q, pin, recorded, reason, c.doc.Outcome, c.changed, c.quarantined, c.pin, c.recorded, c.reason, c.mismatch)
		}
		if c.pin != "" && c.changed && !c.quarantined && !meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionEnrolled) {
			t.Errorf("%s: pinning did not enrol the machine", c.name)
		}
	}
}

func TestEgress(t *testing.T) {
	s := Settings{JobNamespace: jobNS, OpenBaoAddress: "http://openbao.openbao.svc.cluster.local:8200", EvidenceEndpoint: "https://s3.example"}
	u, err := s.Egress("j", "10.0.0.5")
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
		`{"toCIDR":["10.0.0.5/32"],"toPorts":[{"ports":[{"port":"22","protocol":"TCP"}]}]},` +
		`{"toEndpoints":[{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"openbao"}}],"toPorts":[{"ports":[{"port":"8200","protocol":"TCP"}]}]},` +
		`{"toFQDNs":[{"matchName":"s3.example"}],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]},` +
		`{"toEndpoints":[{"matchLabels":{"k8s-app":"kube-dns","k8s:io.kubernetes.pod.namespace":"kube-system"}}],` +
		`"toPorts":[{"ports":[{"port":"53","protocol":"UDP"},{"port":"53","protocol":"TCP"}],"rules":{"dns":[{"matchPattern":"*"}]}}]}],` +
		`"endpointSelector":{"matchLabels":{"batch.kubernetes.io/job-name":"j"}}}`
	if string(data) != want {
		t.Fatalf("the policy is\n%s\nwant\n%s", data, want)
	}
	s.EvidenceEndpoint = "https://192.0.2.1:9000"
	if u, err = s.Egress("j", "fd00::5"); err != nil {
		t.Fatal(err)
	}
	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "egress")
	if cidr := rules[0].(map[string]interface{})["toCIDR"]; cidr.([]interface{})[0] != "fd00::5/128" {
		t.Errorf("the machine rule of an IPv6 address is %v", cidr)
	}
	if cidr := rules[2].(map[string]interface{})["toCIDR"]; cidr == nil || cidr.([]interface{})[0] != "192.0.2.1/32" {
		t.Errorf("the evidence rule of an IP endpoint is %v", rules[2])
	}
	if _, err := s.Egress("j", "vm-1.example"); err == nil {
		t.Error("a name as the machine's address gave a policy")
	}
	s.EvidenceEndpoint = "ftp://store.example"
	if _, err := s.Egress("j", "10.0.0.5"); err == nil {
		t.Error("an ftp endpoint gave a policy")
	}
}

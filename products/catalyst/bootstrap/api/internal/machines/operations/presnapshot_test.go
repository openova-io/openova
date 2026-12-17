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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// snapshotCase is the machine vm1 of a snapshot world: the policy's preSnapshot, whether the
// VirtualMachine vm1 owns the machine (and in which namespace, when not the machine's), and
// the cloud identifier of that VirtualMachine.
type snapshotCase struct {
	mode    string
	owned   bool
	ownerNS string
	cloudID string
	// ownerAPIVersion and ownerKind, when set, replace those of the owner reference.
	ownerAPIVersion, ownerKind string
}

// snapshotWorld is a world with the patch policy "monthly" with the case's preSnapshot, the
// machine vm1, the VirtualMachine vm1 in the namespace ns, and the patch run "p1" of vm1.
func snapshotWorld(t *testing.T, c snapshotCase, extra ...client.Object) *world {
	t.Helper()
	policy := map[string]interface{}{}
	if c.mode != "" {
		policy["preSnapshot"] = c.mode
	}
	status := map[string]interface{}{"os": map[string]interface{}{"family": "ubuntu", "version": "22.04"}}
	if c.owned {
		owner := map[string]interface{}{"apiVersion": "compose.openova.io/v1alpha1", "kind": "VirtualMachine", "name": "vm1"}
		if c.ownerNS != "" {
			owner["namespace"] = c.ownerNS
		}
		if c.ownerKind != "" {
			owner["apiVersion"], owner["kind"] = c.ownerAPIVersion, c.ownerKind
		}
		status["ownerRef"] = owner
	}
	vm := object(VirtualMachineKind, ns, "vm1", map[string]interface{}{"spec": map[string]interface{}{}})
	if c.cloudID != "" {
		vm.Object["status"] = map[string]interface{}{"cloudId": c.cloudID}
	}
	objects := append(patchObjects(policy), vmObject("vm1", status), vm,
		patchRun("p1", map[string]interface{}{"targets": []interface{}{ns + "/vm1"}}, nil))
	return factsWorld(t, nil, append(objects, extra...)...)
}

// snapshotObject is a pre-patch snapshot (labelled unless unlabelled) of the VirtualMachine
// owner, taken at takenAt (not yet when zero), kept retainDays (the default when 0).
func snapshotObject(name, owner string, takenAt time.Time, retainDays int64, unlabelled bool) *unstructured.Unstructured {
	spec := map[string]interface{}{"machineRef": map[string]interface{}{"name": owner, "cloudId": "ecs-" + owner}}
	if retainDays != 0 {
		spec["retainDays"] = retainDays
	}
	content := map[string]interface{}{"spec": spec}
	if !takenAt.IsZero() {
		content["status"] = map[string]interface{}{"takenAt": takenAt.Format(time.RFC3339), "snapshotIds": []interface{}{"img-" + name}}
	}
	u := object(VirtualMachineSnapshotKind, ns, name, content)
	if !unlabelled {
		u.SetLabels(map[string]string{LabelPrePatchSnapshot: "true"})
	}
	return u
}

func (w *world) snapshotNames() []string {
	w.t.Helper()
	out := []string{}
	for _, u := range w.list(VirtualMachineSnapshotKind, ns) {
		out = append(out, u.GetName())
	}
	slices.Sort(out)
	return out
}

// takeSnapshot gives the pre-patch snapshot of vm1 in the run p1 the status the cloud gives it.
func (w *world) takeSnapshot(ids ...interface{}) {
	w.t.Helper()
	w.takeSnapshotOf("p1", ids...)
}

// takeSnapshotOf gives the pre-patch snapshot of vm1 in a run the status the cloud gives it.
func (w *world) takeSnapshotOf(run string, ids ...interface{}) {
	w.t.Helper()
	u := newObject(VirtualMachineSnapshotKind)
	name := preSnapshotName(runIn(w.t, w, ns, run), ns+"/vm1")
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, u); err != nil {
		w.t.Fatal(err)
	}
	u.Object["status"] = map[string]interface{}{"takenAt": w.now.Format(time.RFC3339), "snapshotIds": ids}
	if err := w.c.Update(context.Background(), u); err != nil {
		w.t.Fatal(err)
	}
}

func TestPreSnapshotRequiredRefusesAMachineWithoutASnapshot(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    snapshotCase
	}{
		{"no VirtualMachine owns the machine", snapshotCase{mode: v1alpha1.PreSnapshotRequired, cloudID: "ecs-1"}},
		{"the VirtualMachine has no cloud identifier yet", snapshotCase{mode: v1alpha1.PreSnapshotRequired, owned: true}},
		{"the owning VirtualMachine is not in its namespace", snapshotCase{mode: v1alpha1.PreSnapshotRequired, owned: true, ownerNS: "elsewhere", cloudID: "ecs-1"}},
	} {
		w := snapshotWorld(t, tc.c)
		for range 3 {
			reconcileRun(t, w, ns, "p1")
		}
		run := runIn(t, w, ns, "p1")
		if len(run.Status.Targets) != 1 || run.Status.Targets[0].Outcome != string(runresult.Refused) || run.Status.Targets[0].Message != MessageSnapshotUnavailable {
			t.Errorf("%s: targets %+v; want vm1 refused with %s", tc.name, run.Status.Targets, MessageSnapshotUnavailable)
		}
		if jobs := w.jobs(); len(jobs) != 0 {
			t.Errorf("%s: %d Jobs; want none", tc.name, len(jobs))
		}
		if s := w.snapshotNames(); len(s) != 0 {
			t.Errorf("%s: snapshots %v; want none", tc.name, s)
		}
	}
}

// A policy that does not ask for a snapshot, or asks for one only if available on a machine
// that has none, patches at once and takes no snapshot.
func TestPatchWithoutASnapshot(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    snapshotCase
	}{
		{"IfAvailable, no VirtualMachine owns the machine", snapshotCase{mode: v1alpha1.PreSnapshotIfAvailable, cloudID: "ecs-1"}},
		{"IfAvailable, the VirtualMachine has no cloud identifier", snapshotCase{mode: v1alpha1.PreSnapshotIfAvailable, owned: true}},
		{"Never", snapshotCase{mode: v1alpha1.PreSnapshotNever, owned: true, cloudID: "ecs-1"}},
		{"no preSnapshot", snapshotCase{owned: true, cloudID: "ecs-1"}},
	} {
		w := snapshotWorld(t, tc.c)
		reconcileRun(t, w, ns, "p1")
		if jobs := w.jobs(); len(jobs) != 1 || jobs[0].Name != PatchJobName(ns+"/vm1") {
			t.Errorf("%s: Jobs %v; want the patch Job of vm1 at the first reconcile", tc.name, jobs)
		}
		if s := w.snapshotNames(); len(s) != 0 {
			t.Errorf("%s: snapshots %v; want none", tc.name, s)
		}
	}
}

func TestPreSnapshotIsTakenBeforeThePatch(t *testing.T) {
	for _, mode := range []string{v1alpha1.PreSnapshotRequired, v1alpha1.PreSnapshotIfAvailable} {
		w := snapshotWorld(t, snapshotCase{mode: mode, owned: true, cloudID: "ecs-1"})
		for range 2 {
			wait := reconcileRun(t, w, ns, "p1")
			if jobs := w.jobs(); len(jobs) != 0 {
				t.Fatalf("%s: %d Jobs before the snapshot is taken; want none", mode, len(jobs))
			}
			run := runIn(t, w, ns, "p1")
			if len(run.Status.Targets) != 1 || run.Status.Targets[0].Outcome != "" || !strings.HasPrefix(run.Status.Targets[0].Message, MessageSnapshotPending) {
				t.Fatalf("%s: targets %+v; want vm1 waiting with %s", mode, run.Status.Targets, MessageSnapshotPending)
			}
			if final(run.Status.Phase) || wait <= 0 || wait > PatchBusyRetry {
				t.Fatalf("%s: phase %q, retry in %s; want the run waiting, retried within %s", mode, run.Status.Phase, wait, PatchBusyRetry)
			}
		}
		snaps := w.list(VirtualMachineSnapshotKind, ns)
		run := runIn(t, w, ns, "p1")
		if len(snaps) != 1 || snaps[0].GetName() != preSnapshotName(run, ns+"/vm1") {
			t.Fatalf("%s: snapshots %v; want the one snapshot %s", mode, w.snapshotNames(), preSnapshotName(run, ns+"/vm1"))
		}
		s := snaps[0]
		ref, _, _ := unstructured.NestedStringMap(s.Object, "spec", "machineRef")
		if ref["name"] != "vm1" || ref["cloudId"] != "ecs-1" || len(ref) != 2 {
			t.Errorf("%s: machineRef %v; want vm1 with its cloud identifier ecs-1", mode, ref)
		}
		if s.GetLabels()[LabelPrePatchSnapshot] != "true" || s.GetAnnotations()[AnnotationRun] != ns+"/p1" || s.GetAnnotations()[AnnotationMachine] != ns+"/vm1" {
			t.Errorf("%s: labels %v, annotations %v; want the pre-patch label, the run and the machine", mode, s.GetLabels(), s.GetAnnotations())
		}
		if o := s.GetOwnerReferences(); len(o) != 1 || o[0].Kind != "VirtualMachine" || o[0].Name != "vm1" || o[0].UID != "uid-vm1" || o[0].APIVersion != "compose.openova.io/v1alpha1" {
			t.Errorf("%s: owner references %+v; want the VirtualMachine vm1", mode, o)
		}
		w.takeSnapshot("img-1")
		job := w.patchJob()
		if job.Annotations[AnnotationRun] != ns+"/p1" {
			t.Errorf("%s: patch Job annotations %v; want the run p1", mode, job.Annotations)
		}
		if tg := runIn(t, w, ns, "p1").Status.Targets; len(tg) != 1 || tg[0].Message != "" {
			t.Errorf("%s: targets %+v; want the pending message gone once the snapshot is taken", mode, tg)
		}
		if names := w.snapshotNames(); len(names) != 1 {
			t.Errorf("%s: snapshots %v; want the snapshot kept", mode, names)
		}
	}
}

// A snapshot the cloud took without an image: Required refuses the machine, IfAvailable
// patches it.
func TestPreSnapshotWithoutAnImage(t *testing.T) {
	for _, mode := range []string{v1alpha1.PreSnapshotRequired, v1alpha1.PreSnapshotIfAvailable} {
		w := snapshotWorld(t, snapshotCase{mode: mode, owned: true, cloudID: "ecs-1"})
		reconcileRun(t, w, ns, "p1")
		w.takeSnapshot()
		for range 2 {
			reconcileRun(t, w, ns, "p1")
		}
		tg := runIn(t, w, ns, "p1").Status.Targets
		jobs := w.jobs()
		if s := w.snapshotNames(); len(s) != 0 {
			t.Errorf("%s: snapshots %v; want the snapshot without an image deleted", mode, s)
		}
		if mode == v1alpha1.PreSnapshotRequired {
			if len(tg) != 1 || tg[0].Outcome != string(runresult.Refused) || tg[0].Message != MessageSnapshotEmpty || len(jobs) != 0 {
				t.Errorf("%s: targets %+v, %d Jobs; want vm1 refused with %s and no Job", mode, tg, len(jobs), MessageSnapshotEmpty)
			}
			continue
		}
		if len(tg) != 1 || tg[0].Message != "" || len(jobs) != 1 {
			t.Errorf("%s: targets %+v, %d Jobs; want vm1 patched without the pending message", mode, tg, len(jobs))
		}
	}
}

// The snapshot name is one per run and machine: the same run and machine give the same name,
// another machine, another run or the same run name in another namespace give another, and
// every name is a valid object name.
func TestPreSnapshotNameIsOnePerRunAndMachine(t *testing.T) {
	run := func(namespace, name string) *v1alpha1.MachineRun {
		r := &v1alpha1.MachineRun{}
		r.Namespace, r.Name = namespace, name
		return r
	}
	names := []string{
		preSnapshotName(run(ns, "p1"), ns+"/vm1"),
		preSnapshotName(run(ns, "p1"), ns+"/vm2"),
		preSnapshotName(run(ns, "p2"), ns+"/vm1"),
		preSnapshotName(run("elsewhere", "p1"), ns+"/vm1"),
	}
	if again := preSnapshotName(run(ns, "p1"), ns+"/vm1"); again != names[0] {
		t.Errorf("the same run and machine named %s, then %s; want one name", names[0], again)
	}
	seen := map[string]bool{}
	for _, n := range names {
		if seen[n] {
			t.Errorf("names %v; want a different name for each run and machine", names)
		}
		seen[n] = true
		if len(n) > 63 || !strings.HasPrefix(n, "pre-patch-") || strings.Trim(n, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			t.Errorf("name %q; want a valid object name that starts pre-patch-", n)
		}
	}
}

// The pre-patch snapshots of the machine's VirtualMachine whose retainDays have passed are
// deleted, and so is one not taken PreSnapshotLimit after its creation; the others, a
// snapshot not yet taken within that limit, one of another VirtualMachine and one the
// controller did not take are kept.
func TestPreSnapshotPrunesExpiredSnapshots(t *testing.T) {
	day := 24 * time.Hour
	abandoned := snapshotObject("abandoned", "vm1", time.Time{}, 0, false)
	abandoned.SetCreationTimestamp(metav1.NewTime(t0.Add(-PreSnapshotLimit)))
	young := snapshotObject("young", "vm1", time.Time{}, 0, false)
	young.SetCreationTimestamp(metav1.NewTime(t0.Add(-PreSnapshotLimit + time.Minute)))
	w := snapshotWorld(t, snapshotCase{mode: v1alpha1.PreSnapshotRequired, owned: true, cloudID: "ecs-1"}, abandoned, young,
		snapshotObject("expired", "vm1", t0.Add(-8*day), 7, false),
		snapshotObject("expired-now", "vm1", t0.Add(-7*day), 0, false),
		snapshotObject("short", "vm1", t0.Add(-2*day), 1, false),
		snapshotObject("recent", "vm1", t0.Add(-6*day), 0, false),
		snapshotObject("pending", "vm1", time.Time{}, 1, false),
		snapshotObject("other-vm", "vm2", t0.Add(-30*day), 1, false),
		snapshotObject("not-ours", "vm1", t0.Add(-30*day), 1, true),
	)
	reconcileRun(t, w, ns, "p1")
	want := []string{"not-ours", "other-vm", "pending", preSnapshotName(runIn(t, w, ns, "p1"), ns+"/vm1"), "recent", "young"}
	slices.Sort(want)
	if got := w.snapshotNames(); !slices.Equal(got, want) {
		t.Fatalf("snapshots %v; want %v", got, want)
	}
}

// ownSnapshot is the pre-patch snapshot of vm1 in the run p1 (uid uid-p1), as the controller
// names, labels and annotates it, taken at takenAt (not yet when zero).
func ownSnapshot(takenAt time.Time, retainDays int64) *unstructured.Unstructured {
	return runSnapshot("p1", takenAt, retainDays)
}

// runSnapshot is the pre-patch snapshot of vm1 in the run of that name (uid uid-<name>).
func runSnapshot(name string, takenAt time.Time, retainDays int64) *unstructured.Unstructured {
	run := &v1alpha1.MachineRun{}
	run.Namespace, run.Name, run.UID = ns, name, types.UID("uid-"+name)
	u := snapshotObject(preSnapshotName(run, ns+"/vm1"), "vm1", takenAt, retainDays, false)
	u.SetAnnotations(map[string]string{AnnotationRun: ns + "/" + name, AnnotationMachine: ns + "/vm1"})
	return u
}

// editObject reads an object, changes it and writes it back.
func (w *world) editObject(u *unstructured.Unstructured, change func(*unstructured.Unstructured)) {
	w.t.Helper()
	if err := w.c.Get(context.Background(), client.ObjectKeyFromObject(u), u); err != nil {
		w.t.Fatal(err)
	}
	change(u)
	if err := w.c.Update(context.Background(), u); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) editRun(change func(*unstructured.Unstructured)) {
	w.t.Helper()
	u := newObject(v1alpha1.MachineRunKind)
	u.SetNamespace(ns)
	u.SetName("p1")
	w.editObject(u, change)
}

// An owner reference that is not a compose.openova.io/v1alpha1 VirtualMachine is no
// VirtualMachine: Required refuses the machine, IfAvailable patches it.
func TestPreSnapshotOwnerOfAnotherKind(t *testing.T) {
	for _, owner := range [][2]string{{"v1", "Node"}, {"kubevirt.io/v1", "VirtualMachine"}} {
		for _, mode := range []string{v1alpha1.PreSnapshotRequired, v1alpha1.PreSnapshotIfAvailable} {
			w := snapshotWorld(t, snapshotCase{mode: mode, owned: true, cloudID: "ecs-1", ownerAPIVersion: owner[0], ownerKind: owner[1]})
			reconcileRun(t, w, ns, "p1")
			tg := runIn(t, w, ns, "p1").Status.Targets
			if s := w.snapshotNames(); len(s) != 0 {
				t.Errorf("%s %v: snapshots %v; want none", mode, owner, s)
			}
			if mode == v1alpha1.PreSnapshotRequired {
				if len(tg) != 1 || tg[0].Outcome != string(runresult.Refused) || tg[0].Message != MessageSnapshotUnavailable {
					t.Errorf("%s %v: targets %+v; want vm1 refused with %s", mode, owner, tg, MessageSnapshotUnavailable)
				}
				continue
			}
			if jobs := w.jobs(); len(jobs) != 1 {
				t.Errorf("%s %v: %d Jobs; want vm1 patched", mode, owner, len(jobs))
			}
		}
	}
}

// A target whose snapshot is pending has begun: a cancel ends it Cancelled, a window that
// closes ends it WindowClosed, and neither starts a patch Job.
func TestPreSnapshotPendingTargetEnds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(w *world)
		outcome runresult.Outcome
	}{
		{"cancel", func(w *world) {
			w.editRun(func(u *unstructured.Unstructured) {
				u.Object["spec"].(map[string]interface{})["cancelRequested"] = true
			})
		}, runresult.Cancelled},
		{"window closes", func(w *world) { w.now = at("2026-12-01 06:00") }, runresult.WindowClosed},
	} {
		w := snapshotWorld(t, snapshotCase{mode: v1alpha1.PreSnapshotRequired, owned: true, cloudID: "ecs-1"})
		reconcileRun(t, w, ns, "p1")
		if run := runIn(t, w, ns, "p1"); run.Status.StartedAt == nil {
			t.Fatalf("%s: run not started while its snapshot is pending", tc.name)
		}
		tc.change(w)
		reconcileRun(t, w, ns, "p1")
		run := runIn(t, w, ns, "p1")
		if tg := run.Status.Targets; len(tg) != 1 || tg[0].Outcome != string(tc.outcome) || !patchFinal(run.Status.Phase) {
			t.Errorf("%s: phase %q, targets %+v; want vm1 %s and the run ended", tc.name, run.Status.Phase, tg, tc.outcome)
		}
		if jobs := w.jobs(); len(jobs) != 0 {
			t.Errorf("%s: %d Jobs; want none", tc.name, len(jobs))
		}
		if s := w.snapshotNames(); len(s) != 0 {
			t.Errorf("%s: snapshots %v; want the snapshot of the ended target deleted", tc.name, s)
		}
	}
}

// A VirtualMachine that loses its cloud identifier while the snapshot is pending has no
// snapshot to take: the pending one is deleted; Required refuses the machine, IfAvailable
// patches it.
func TestPreSnapshotCloudIdentifierGoneWhilePending(t *testing.T) {
	for _, mode := range []string{v1alpha1.PreSnapshotRequired, v1alpha1.PreSnapshotIfAvailable} {
		w := snapshotWorld(t, snapshotCase{mode: mode, owned: true, cloudID: "ecs-1"})
		reconcileRun(t, w, ns, "p1")
		vm := newObject(VirtualMachineKind)
		vm.SetNamespace(ns)
		vm.SetName("vm1")
		w.editObject(vm, func(u *unstructured.Unstructured) { delete(u.Object, "status") })
		reconcileRun(t, w, ns, "p1")
		if s := w.snapshotNames(); len(s) != 0 {
			t.Errorf("%s: snapshots %v; want the pending snapshot deleted", mode, s)
		}
		tg := runIn(t, w, ns, "p1").Status.Targets
		if mode == v1alpha1.PreSnapshotRequired {
			if len(tg) != 1 || tg[0].Outcome != string(runresult.Refused) || tg[0].Message != MessageSnapshotUnavailable || len(w.jobs()) != 0 {
				t.Errorf("%s: targets %+v; want vm1 refused with %s and no Job", mode, tg, MessageSnapshotUnavailable)
			}
			continue
		}
		if len(tg) != 1 || tg[0].JobName == "" || tg[0].Message != "" {
			t.Errorf("%s: targets %+v; want vm1 patched without the pending message", mode, tg)
		}
	}
}

// A policy switched to Never while the snapshot is pending patches without the pending message.
func TestPreSnapshotSwitchedToNever(t *testing.T) {
	w := snapshotWorld(t, snapshotCase{mode: v1alpha1.PreSnapshotRequired, owned: true, cloudID: "ecs-1"})
	reconcileRun(t, w, ns, "p1")
	policy := newObject(v1alpha1.PatchPolicyKind)
	policy.SetNamespace(ns)
	policy.SetName("monthly")
	w.editObject(policy, func(u *unstructured.Unstructured) {
		u.Object["spec"].(map[string]interface{})["preSnapshot"] = v1alpha1.PreSnapshotNever
	})
	reconcileRun(t, w, ns, "p1")
	if tg := runIn(t, w, ns, "p1").Status.Targets; len(tg) != 1 || tg[0].JobName == "" || tg[0].Message != "" {
		t.Errorf("targets %+v; want vm1 patched without the pending message", tg)
	}
	if s := w.snapshotNames(); len(s) != 0 {
		t.Errorf("snapshots %v; want the snapshot the policy no longer asks for deleted", s)
	}
}

// While another run patches the machine no snapshot is taken: it would not be the machine
// before this run's patch.
func TestPreSnapshotWaitsForTheMachinesHolder(t *testing.T) {
	w := twoRunWorld(t, v1alpha1.PreSnapshotRequired, "", nil)
	reconcileRun(t, w, ns, "p2")
	reconcileRun(t, w, ns, "p1")
	w.expectWaiting("p2 patches", "p1", patchedBy("p2"))
	if s := w.snapshotNames(); len(s) != 0 {
		t.Errorf("snapshots %v; want none while p2 patches vm1", s)
	}
	// p2's Job ends; once p2 has collected it and p1 has removed it, p1 takes its snapshot.
	w.now = t0.Add(10 * time.Minute)
	w.endPatchJob(w.now)
	reconcileRun(t, w, ns, "p2")
	for range 3 {
		reconcileRun(t, w, ns, "p1")
	}
	w.expectWaiting("p2's Job ended", "p1", MessageSnapshotPending)
	if got, want := w.snapshotNames(), []string{preSnapshotName(runIn(t, w, ns, "p1"), ns+"/vm1")}; !slices.Equal(got, want) || len(w.jobs()) != 0 {
		t.Fatalf("snapshots %v, %d Jobs; want the snapshot %v of p1 and no Job", got, len(w.jobs()), want)
	}
	w.now = t0.Add(20 * time.Minute)
	w.takeSnapshot("img-1")
	if job := w.patchJob(); job.Annotations[AnnotationRun] != ns+"/p1" {
		t.Errorf("patch Job annotations %v; want the run p1", job.Annotations)
	}
}

// twoRunWorld is a snapshot world of p1 (the policy monthly asks mode) with a second run p2
// of vm1 in the policy weekly, which asks weeklyMode, with p2Status as the status of p2.
func twoRunWorld(t *testing.T, mode, weeklyMode string, p2Status map[string]interface{}, extra ...client.Object) *world {
	t.Helper()
	policy := map[string]interface{}{}
	if weeklyMode != "" {
		policy["preSnapshot"] = weeklyMode
	}
	weekly := patchObjects(policy)[1].(*unstructured.Unstructured)
	weekly.SetName("weekly")
	weekly.SetUID("uid-weekly")
	p2 := patchRun("p2", map[string]interface{}{"targets": []interface{}{ns + "/vm1"}}, p2Status)
	if err := unstructured.SetNestedField(p2.Object, "weekly", "spec", "policyRef", "name"); err != nil {
		t.Fatal(err)
	}
	return snapshotWorld(t, snapshotCase{mode: mode, owned: true, cloudID: "ecs-1"}, append([]client.Object{weekly, p2}, extra...)...)
}

// expectWaiting fails the test unless the one target of the run waits, with neither an
// outcome nor a patch Job, with a message that begins with message.
func (w *world) expectWaiting(step, run, message string) {
	w.t.Helper()
	tg := runIn(w.t, w, ns, run).Status.Targets
	if len(tg) != 1 || tg[0].Outcome != "" || tg[0].JobName != "" || !strings.HasPrefix(tg[0].Message, message) {
		w.t.Errorf("%s: targets of %s %+v; want vm1 waiting with %q", step, run, tg, message)
	}
}

// patchedBy and snapshottedBy are the messages of a target that waits for the run (in ns)
// whose patch Job is on the machine, or whose pre-patch snapshot of it is pending.
func patchedBy(run string) string {
	return MessageMachineBusy + ": patched by the run " + ns + "/" + run
}

func snapshottedBy(run string) string {
	return MessageMachineBusy + ": the run " + ns + "/" + run + " takes a pre-patch snapshot of the machine"
}

// endPatchJob ends the patch Job of vm1 at the time end, as Kubernetes does: its Complete
// condition becomes True then.
func (w *world) endPatchJob(end time.Time) {
	w.t.Helper()
	job := &batchv1.Job{}
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: jobNS, Name: PatchJobName(ns + "/vm1")}, job); err != nil {
		w.t.Fatal(err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(end)}}
	if err := w.c.Status().Update(context.Background(), job); err != nil {
		w.t.Fatal(err)
	}
}

// While one run's pre-patch snapshot of the machine is pending, another run that arrives at
// the machine, with or without a snapshot of its own to take, starts no patch Job and takes
// no snapshot: it waits as machine-busy, naming that run, then for that run's patch Job.
func TestPreSnapshotPendingHoldsTheMachine(t *testing.T) {
	for _, weeklyMode := range []string{"", v1alpha1.PreSnapshotIfAvailable, v1alpha1.PreSnapshotRequired} {
		w := twoRunWorld(t, v1alpha1.PreSnapshotRequired, weeklyMode, nil)
		reconcileRun(t, w, ns, "p1")
		w.expectWaiting(weeklyMode+" p1 asks", "p1", MessageSnapshotPending)
		own := []string{preSnapshotName(runIn(t, w, ns, "p1"), ns+"/vm1")}
		for range 2 {
			reconcileRun(t, w, ns, "p2")
		}
		w.expectWaiting(weeklyMode+" p2 arrives", "p2", snapshottedBy("p1"))
		if got := w.snapshotNames(); !slices.Equal(got, own) || len(w.jobs()) != 0 {
			t.Errorf("%s: snapshots %v, %d Jobs; want only the snapshot %v of p1 and no Job", weeklyMode, got, len(w.jobs()), own)
		}
		w.takeSnapshot("img-1")
		if job := w.patchJob(); job.Annotations[AnnotationRun] != ns+"/p1" {
			t.Errorf("%s: patch Job annotations %v; want the run p1", weeklyMode, job.Annotations)
		}
		reconcileRun(t, w, ns, "p2")
		w.expectWaiting(weeklyMode+" p1 patches", "p2", patchedBy("p1"))
		if got := w.snapshotNames(); !slices.Equal(got, own) {
			t.Errorf("%s: snapshots %v; want none of p2 while p1 patches", weeklyMode, got)
		}
	}
}

// A snapshot of the run taken while, or before, another run's patch Job was on the machine
// is not the machine before this run's patch: it is deleted, and taken again once the machine
// is free. Only one the cloud took after that Job ended is kept and patched on.
func TestPreSnapshotTakenAroundAnotherPatchIsDiscarded(t *testing.T) {
	end := t0.Add(10 * time.Minute)
	for _, tc := range []struct {
		name    string
		ended   bool
		takenAt time.Time
		kept    bool
	}{
		{"pending while the Job runs", false, time.Time{}, false},
		{"taken while the Job runs", false, t0, false},
		{"pending after the Job ended", true, time.Time{}, false},
		{"taken before the Job ended", true, end.Add(-time.Minute), false},
		{"taken as the Job ended", true, end, false},
		{"taken after the Job ended", true, end.Add(time.Second), true},
	} {
		w := twoRunWorld(t, v1alpha1.PreSnapshotRequired, "", nil, ownSnapshot(tc.takenAt, 0))
		reconcileRun(t, w, ns, "p2")
		w.now = end.Add(2 * time.Minute)
		if tc.ended {
			w.endPatchJob(end)
		}
		reconcileRun(t, w, ns, "p1")
		w.expectWaiting(tc.name, "p1", patchedBy("p2"))
		if got := w.snapshotNames(); (len(got) == 1) != tc.kept {
			t.Errorf("%s: snapshots %v; want the snapshot kept %v", tc.name, got, tc.kept)
		}
		if !tc.ended {
			continue
		}
		reconcileRun(t, w, ns, "p2")
		if tc.kept {
			if job := w.patchJob(); job.Annotations[AnnotationRun] != ns+"/p1" {
				t.Errorf("%s: patch Job annotations %v; want the run p1", tc.name, job.Annotations)
			}
			if s := w.list(VirtualMachineSnapshotKind, ns); len(s) != 1 || snapshotTakenAt(&s[0]) != tc.takenAt.Format(time.RFC3339) {
				t.Errorf("%s: snapshots %v; want the one taken at %s patched on", tc.name, w.snapshotNames(), tc.takenAt)
			}
			continue
		}
		for range 3 {
			reconcileRun(t, w, ns, "p1")
		}
		w.expectWaiting(tc.name+", taken again", "p1", MessageSnapshotPending)
		if s := w.list(VirtualMachineSnapshotKind, ns); len(s) != 1 || snapshotTakenAt(&s[0]) != "" || len(w.jobs()) != 0 {
			t.Errorf("%s: snapshots %v, %d Jobs; want a new snapshot not yet taken and no Job", tc.name, w.snapshotNames(), len(w.jobs()))
		}
	}
}

// A run that waits as machine-busy, holding the snapshot it took after the other run's Job
// ended, and that ends there without a patch Job (its policy deleted before it started, or a
// cancel) deletes that snapshot: it is not left labelled pre-patch.
func TestPreSnapshotKeptWhileBusyIsDeletedWhenTheRunEnds(t *testing.T) {
	end := t0.Add(10 * time.Minute)
	for _, tc := range []struct {
		name    string
		change  func(w *world)
		outcome runresult.Outcome
		phase   string
	}{
		{"policy deleted", func(w *world) {
			policy := newObject(v1alpha1.PatchPolicyKind)
			policy.SetNamespace(ns)
			policy.SetName("monthly")
			if err := w.c.Delete(context.Background(), policy); err != nil {
				w.t.Fatal(err)
			}
		}, runresult.Refused, v1alpha1.RunFailed},
		{"cancel", func(w *world) {
			w.editRun(func(u *unstructured.Unstructured) {
				u.Object["spec"].(map[string]interface{})["cancelRequested"] = true
			})
		}, runresult.Cancelled, v1alpha1.RunCancelled},
	} {
		w := twoRunWorld(t, v1alpha1.PreSnapshotRequired, "", nil, ownSnapshot(end.Add(time.Second), 0))
		reconcileRun(t, w, ns, "p2")
		w.now = end.Add(2 * time.Minute)
		w.endPatchJob(end)
		reconcileRun(t, w, ns, "p1")
		w.expectWaiting(tc.name, "p1", patchedBy("p2"))
		if run := runIn(t, w, ns, "p1"); run.Status.StartedAt != nil || len(w.snapshotNames()) != 1 {
			t.Fatalf("%s: started %v, snapshots %v; want p1 not started and its snapshot kept", tc.name, run.Status.StartedAt, w.snapshotNames())
		}
		tc.change(w)
		reconcileRun(t, w, ns, "p1")
		run := runIn(t, w, ns, "p1")
		if tg := run.Status.Targets; len(tg) != 1 || tg[0].Outcome != string(tc.outcome) || tg[0].JobName != "" || run.Status.Phase != tc.phase {
			t.Errorf("%s: phase %q, targets %+v; want vm1 %s without a Job and the run %s", tc.name, run.Status.Phase, tg, tc.outcome, tc.phase)
		}
		if s := w.snapshotNames(); len(s) != 0 {
			t.Errorf("%s: snapshots %v; want the snapshot of the ended run deleted", tc.name, s)
		}
		if job := w.patchJob(); job.Annotations[AnnotationRun] != ns+"/p2" {
			t.Errorf("%s: patch Job annotations %v; want only the Job of p2", tc.name, job.Annotations)
		}
	}
}

// A Job has ended when its Complete or Failed condition is True with a time; a running Job,
// a False condition, or a True one without a time gives no end.
func TestJobEndedAt(t *testing.T) {
	end := t0.Add(10 * time.Minute)
	for _, tc := range []struct {
		name       string
		conditions []batchv1.JobCondition
		ok         bool
	}{
		{"running", nil, false},
		{"complete", []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(end)}}, true},
		{"failed", []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(end)}}, true},
		{"complete without a time", []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}, false},
		{"complete false", []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(end)}}, false},
		{"suspended", []batchv1.JobCondition{{Type: batchv1.JobSuspended, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(end)}}, false},
	} {
		job := &batchv1.Job{Status: batchv1.JobStatus{Conditions: tc.conditions}}
		got, ok := jobEndedAt(job)
		if ok != tc.ok || (ok && !got.Equal(end)) {
			t.Errorf("%s: jobEndedAt = %v, %v; want %v at %v", tc.name, got, ok, tc.ok, end)
		}
	}
}

// Only a pending snapshot of the machine, labelled pre-patch and named for a run that has
// neither a patch Job nor an outcome on the machine, holds the machine: any other snapshot
// leaves the run to take its own.
func TestPreSnapshotHolder(t *testing.T) {
	targets := func(target map[string]interface{}) map[string]interface{} {
		target["machine"] = ns + "/vm1"
		return map[string]interface{}{"targets": []interface{}{target}}
	}
	pending := targets(map[string]interface{}{"message": MessageSnapshotPending})
	for _, tc := range []struct {
		name   string
		status map[string]interface{}
		edit   func(*unstructured.Unstructured)
		delete bool
		holds  bool
	}{
		{"pending", pending, nil, false, true},
		{"waiting for the machine", targets(map[string]interface{}{"message": MessageMachineBusy}), nil, false, true},
		{"of another machine", pending, func(u *unstructured.Unstructured) {
			u.SetAnnotations(map[string]string{AnnotationRun: ns + "/p2", AnnotationMachine: ns + "/vm2"})
		}, false, false},
		{"without a run", pending, func(u *unstructured.Unstructured) {
			u.SetAnnotations(map[string]string{AnnotationMachine: ns + "/vm1"})
		}, false, false},
		{"not labelled", pending, func(u *unstructured.Unstructured) { u.SetLabels(nil) }, false, false},
		{"being deleted", pending, func(u *unstructured.Unstructured) { u.SetFinalizers([]string{"example.com/hold"}) }, true, false},
		{"of a run that is gone", pending, func(u *unstructured.Unstructured) {
			u.SetAnnotations(map[string]string{AnnotationRun: ns + "/gone", AnnotationMachine: ns + "/vm1"})
		}, false, false},
		{"of an earlier run of that name", pending, func(u *unstructured.Unstructured) { u.SetName("pre-patch-earlier") }, false, false},
		{"its run has no target on the machine yet", nil, nil, false, false},
		{"its run patches the machine", targets(map[string]interface{}{"jobName": "patch"}), nil, false, false},
		{"its run is done with the machine", targets(map[string]interface{}{"outcome": string(runresult.Succeeded)}), nil, false, false},
	} {
		snap := runSnapshot("p2", time.Time{}, 0)
		if tc.edit != nil {
			tc.edit(snap)
		}
		w := twoRunWorld(t, v1alpha1.PreSnapshotRequired, v1alpha1.PreSnapshotRequired, tc.status, snap)
		if tc.delete {
			if err := w.c.Delete(context.Background(), snap); err != nil {
				t.Fatal(err)
			}
		}
		reconcileRun(t, w, ns, "p1")
		own := slices.Contains(w.snapshotNames(), preSnapshotName(runIn(t, w, ns, "p1"), ns+"/vm1"))
		if tc.holds {
			w.expectWaiting(tc.name, "p1", snapshottedBy("p2"))
			if own {
				t.Errorf("%s: p1 took a snapshot while p2 holds the machine", tc.name)
			}
			continue
		}
		w.expectWaiting(tc.name, "p1", MessageSnapshotPending)
		if !own {
			t.Errorf("%s: snapshots %v; want p1's own taken", tc.name, w.snapshotNames())
		}
	}
}

// Two runs whose snapshots of the machine were asked for at once: the first to see the
// other's deletes its own and waits, so the other takes its snapshot and patches.
func TestPreSnapshotTwoRequestsOneWaits(t *testing.T) {
	w := twoRunWorld(t, v1alpha1.PreSnapshotRequired, v1alpha1.PreSnapshotRequired, nil)
	reconcileRun(t, w, ns, "p2")
	if err := w.c.Create(context.Background(), ownSnapshot(time.Time{}, 0)); err != nil {
		t.Fatal(err)
	}
	reconcileRun(t, w, ns, "p1")
	w.expectWaiting("p1 sees p2's snapshot", "p1", snapshottedBy("p2"))
	if got, want := w.snapshotNames(), []string{preSnapshotName(runIn(t, w, ns, "p2"), ns+"/vm1")}; !slices.Equal(got, want) {
		t.Fatalf("snapshots %v; want only %v of p2", got, want)
	}
	w.takeSnapshotOf("p2", "img-2")
	reconcileRun(t, w, ns, "p2")
	if jobs := w.jobs(); len(jobs) != 1 || jobs[0].Annotations[AnnotationRun] != ns+"/p2" {
		t.Errorf("Jobs %v; want the patch Job of p2", jobs)
	}
}

// A snapshot the cloud has not taken PreSnapshotLimit after its creation failed, with the
// reason its conditions give: Required refuses the machine, IfAvailable patches it.
func TestPreSnapshotNeverTaken(t *testing.T) {
	for _, mode := range []string{v1alpha1.PreSnapshotRequired, v1alpha1.PreSnapshotIfAvailable} {
		snap := ownSnapshot(time.Time{}, 0)
		snap.SetCreationTimestamp(metav1.NewTime(t0))
		snap.Object["status"] = map[string]interface{}{"conditions": []interface{}{
			map[string]interface{}{"type": "Synced", "status": "False", "message": "image quota exceeded"},
			map[string]interface{}{"type": "Ready", "status": "True", "message": "ignored"},
		}}
		w := snapshotWorld(t, snapshotCase{mode: mode, owned: true, cloudID: "ecs-1"}, snap)
		w.now = t0.Add(PreSnapshotLimit - time.Minute)
		reconcileRun(t, w, ns, "p1")
		if tg := runIn(t, w, ns, "p1").Status.Targets; len(tg) != 1 || !strings.HasPrefix(tg[0].Message, MessageSnapshotPending) {
			t.Fatalf("%s: targets %+v; want vm1 waiting with %s before the limit", mode, tg, MessageSnapshotPending)
		}
		w.now = t0.Add(PreSnapshotLimit)
		reconcileRun(t, w, ns, "p1")
		tg := runIn(t, w, ns, "p1").Status.Targets
		jobs := w.jobs()
		if s := w.snapshotNames(); len(s) != 0 {
			t.Errorf("%s: snapshots %v; want the snapshot given up on deleted", mode, s)
		}
		if mode == v1alpha1.PreSnapshotRequired {
			if want := MessageSnapshotFailed + ": image quota exceeded"; len(tg) != 1 || tg[0].Outcome != string(runresult.Refused) || tg[0].Message != want || len(jobs) != 0 {
				t.Errorf("%s: targets %+v, %d Jobs; want vm1 refused with %q and no Job", mode, tg, len(jobs), want)
			}
			continue
		}
		if len(tg) != 1 || tg[0].Message != "" || len(jobs) != 1 {
			t.Errorf("%s: targets %+v, %d Jobs; want vm1 patched without the pending message", mode, tg, len(jobs))
		}
	}
}

// A snapshot being deleted is not one to restore the machine from: the target waits.
func TestPreSnapshotBeingDeletedIsNotUsed(t *testing.T) {
	snap := ownSnapshot(t0, 0)
	snap.SetFinalizers([]string{"example.com/hold"})
	w := snapshotWorld(t, snapshotCase{mode: v1alpha1.PreSnapshotRequired, owned: true, cloudID: "ecs-1"}, snap)
	if err := w.c.Delete(context.Background(), snap); err != nil {
		t.Fatal(err)
	}
	reconcileRun(t, w, ns, "p1")
	if tg := runIn(t, w, ns, "p1").Status.Targets; len(tg) != 1 || tg[0].Outcome != "" || !strings.HasPrefix(tg[0].Message, MessageSnapshotPending) {
		t.Errorf("targets %+v; want vm1 waiting with %s", tg, MessageSnapshotPending)
	}
	if jobs := w.jobs(); len(jobs) != 0 {
		t.Errorf("%d Jobs; want none", len(jobs))
	}
}

// Prune keeps the run's own snapshot, even past its retainDays, and the snapshots of another
// namespace.
func TestPreSnapshotPruneKeepsTheRunsOwnAndOtherNamespaces(t *testing.T) {
	day := 24 * time.Hour
	elsewhere := snapshotObject("elsewhere", "vm1", t0.Add(-30*day), 1, false)
	elsewhere.SetNamespace("elsewhere")
	w := snapshotWorld(t, snapshotCase{mode: v1alpha1.PreSnapshotRequired, owned: true, cloudID: "ecs-1"}, ownSnapshot(t0.Add(-2*day), 1), elsewhere)
	reconcileRun(t, w, ns, "p1")
	if got, want := w.snapshotNames(), []string{preSnapshotName(runIn(t, w, ns, "p1"), ns+"/vm1")}; !slices.Equal(got, want) {
		t.Errorf("snapshots %v; want the run's own %v kept", got, want)
	}
	if got := w.list(VirtualMachineSnapshotKind, "elsewhere"); len(got) != 1 {
		t.Errorf("%d snapshots in the namespace elsewhere; want the one kept", len(got))
	}
	if jobs := w.jobs(); len(jobs) != 1 {
		t.Errorf("%d Jobs; want vm1 patched after its own snapshot", len(jobs))
	}
}

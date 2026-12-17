package operations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
)

// The composites a pre-patch snapshot reads and writes: the VirtualMachine that owns a
// machine, and the VirtualMachineSnapshot whose Composition takes the snapshot in the cloud.
var (
	VirtualMachineKind         = schema.GroupVersionKind{Group: "compose.openova.io", Version: "v1alpha1", Kind: "VirtualMachine"}
	VirtualMachineSnapshotKind = schema.GroupVersionKind{Group: "compose.openova.io", Version: "v1alpha1", Kind: "VirtualMachineSnapshot"}
)

// The messages of a target whose policy asks for a snapshot before the patch, the label of
// the snapshots the controller takes, and the days a snapshot is kept when it says none.
const (
	MessageSnapshotUnavailable = "snapshot-unavailable: the machine is not a VirtualMachine with a cloud identifier, so no snapshot can be taken; the policy requires one before the patch"
	MessageSnapshotPending     = "snapshot-pending"
	MessageSnapshotEmpty       = "snapshot-empty: the cloud gave no snapshot of the machine; the policy requires one before the patch"
	MessageSnapshotFailed      = "snapshot-failed: the cloud did not take the snapshot of the machine in time"

	LabelPrePatchSnapshot = "machines.openova.io/pre-patch"
	DefaultRetainDays     = 7

	// PreSnapshotLimit is how long the cloud may take a snapshot from its creation; past it the
	// snapshot is failed: IfAvailable patches without it, Required refuses the machine.
	PreSnapshotLimit = time.Hour
)

// preSnapshot takes, before the patch Job of a target, the VirtualMachineSnapshot the
// policy's preSnapshot asks for. It reports whether the patch Job may start now. It does
// not when it refused the target, or when the target waits under MessageSnapshotPending
// while the cloud takes the snapshot. Never (also when empty) takes none; IfAvailable
// patches a machine whose snapshot cannot be taken, Required refuses it. Each step that
// goes on without the run's snapshot deletes it: one the cloud completes later is not the
// machine before a patch, so it is never left labelled pre-patch.
func (r *PatchRunReconciler) preSnapshot(ctx context.Context, run *v1alpha1.MachineRun, p *v1alpha1.PatchPolicy, m *v1alpha1.Machine, t *v1alpha1.RunTarget, refuse func(string)) (bool, error) {
	mode := p.Spec.PreSnapshot
	without := func(why string) bool {
		if strings.HasPrefix(t.Message, MessageSnapshotPending) {
			t.Message = ""
		}
		if mode == "" || mode == v1alpha1.PreSnapshotNever || mode == v1alpha1.PreSnapshotIfAvailable {
			return true
		}
		refuse(why)
		return false
	}
	if mode == "" || mode == v1alpha1.PreSnapshotNever {
		// A policy switched to Never while the snapshot was pending leaves no pending message
		// and no snapshot.
		return without(""), r.dropSnapshot(ctx, run, m, t.Machine)
	}
	vm, cloudID, err := r.ownerVM(ctx, m)
	if err != nil {
		return false, err
	}
	if cloudID == "" {
		return without(MessageSnapshotUnavailable), r.dropSnapshot(ctx, run, m, t.Machine)
	}
	name := preSnapshotName(run, t.Machine)
	if err := r.pruneSnapshots(ctx, vm, name); err != nil {
		return false, err
	}
	snap, err := r.snapshotOf(ctx, run, t, vm, cloudID)
	if err != nil {
		return false, err
	}
	if snap == nil || snapshotTakenAt(snap) == "" {
		if snap != nil {
			if c := snap.GetCreationTimestamp(); !c.IsZero() && !r.now().Before(c.Add(PreSnapshotLimit)) {
				// The controller gives up on the snapshot, and deletes it in the same step.
				uid := snap.GetUID()
				return without(MessageSnapshotFailed + snapshotFailure(snap)), r.remove(ctx, snap, client.Preconditions{UID: &uid})
			}
		}
		t.Message = MessageSnapshotPending + ": the VirtualMachineSnapshot " + vm.GetNamespace() + "/" + name + " is being taken"
		return false, nil
	}
	if ids, _, _ := unstructured.NestedStringSlice(snap.Object, "status", "snapshotIds"); len(ids) == 0 {
		uid := snap.GetUID()
		return without(MessageSnapshotEmpty), r.remove(ctx, snap, client.Preconditions{UID: &uid})
	}
	if strings.HasPrefix(t.Message, MessageSnapshotPending) {
		t.Message = ""
	}
	return true, nil
}

// holdsSnapshot says a target's message is one under which its run may hold a pre-patch
// snapshot of the machine: waiting for the cloud to take it, or waiting for the machine.
func holdsSnapshot(message string) bool {
	return strings.HasPrefix(message, MessageSnapshotPending) || strings.HasPrefix(message, MessageMachineBusy)
}

// snapshotHolder is the run ("<namespace>/<name>") whose pre-patch snapshot of the machine is
// pending, or "": a snapshot of the machine labelled pre-patch and not being deleted, named
// for that run, whose run has neither a patch Job nor an outcome on the machine yet. That
// run holds the machine: no other run starts a patch Job on it, so the image is the machine
// before that run's patch. It reads through the uncached Reader, as patchHolder does.
func (r *PatchRunReconciler) snapshotHolder(ctx context.Context, run *v1alpha1.MachineRun, m *v1alpha1.Machine, machine string) (string, error) {
	namespace := ownerVMNamespace(m)
	if namespace == "" {
		return "", nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(VirtualMachineSnapshotKind.GroupVersion().WithKind(VirtualMachineSnapshotKind.Kind + "List"))
	if err := r.Reader.List(ctx, list, client.InNamespace(namespace), client.MatchingLabels{LabelPrePatchSnapshot: "true"}); err != nil {
		if meta.IsNoMatchError(err) {
			return "", nil
		}
		return "", err
	}
	self := run.Namespace + "/" + run.Name
	for i := range list.Items {
		s := &list.Items[i]
		key := s.GetAnnotations()[AnnotationRun]
		if s.GetAnnotations()[AnnotationMachine] != machine || key == "" || key == self || s.GetDeletionTimestamp() != nil {
			continue
		}
		runNamespace, runName, _ := strings.Cut(key, "/")
		u := newObject(v1alpha1.MachineRunKind)
		if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: runNamespace, Name: runName}, u); err != nil {
			if apierrors.IsNotFound(err) {
				continue // its run is gone: prune removes the snapshot
			}
			return "", err
		}
		holder, err := v1alpha1.MachineRunFromUnstructured(u)
		if err != nil {
			return "", err
		}
		if s.GetName() != preSnapshotName(holder, machine) {
			continue // a run of the same name before this one took it
		}
		for _, t := range holder.Status.Targets {
			if t.Machine == machine && t.Outcome == "" && t.JobName == "" {
				return key, nil
			}
		}
	}
	return "", nil
}

// dropSnapshot deletes the pre-patch snapshot of one machine in the run, when there is one.
func (r *PatchRunReconciler) dropSnapshot(ctx context.Context, run *v1alpha1.MachineRun, m *v1alpha1.Machine, machine string) error {
	namespace := ownerVMNamespace(m)
	if namespace == "" {
		return nil
	}
	snap := newObject(VirtualMachineSnapshotKind)
	snap.SetNamespace(namespace)
	snap.SetName(preSnapshotName(run, machine))
	if err := r.remove(ctx, snap); err != nil && !meta.IsNoMatchError(err) {
		return err
	}
	return nil
}

// dropMovedOn deletes the pre-patch snapshot of each target in held (the machines whose
// target held a snapshot when the reconcile began) that the reconcile ended without a patch
// Job: cancelled, refused, its window closed. A snapshot the cloud completes after its run
// moved on is not the machine before a patch, so it is never left labelled pre-patch.
func (r *PatchRunReconciler) dropMovedOn(ctx context.Context, run *v1alpha1.MachineRun, held map[string]bool) error {
	for _, t := range run.Status.Targets {
		if !held[t.Machine] || t.Outcome == "" || t.JobName != "" {
			continue
		}
		m, _, err := r.machine(ctx, t.Machine)
		if err != nil {
			return err
		}
		if err := r.dropSnapshot(ctx, run, m, t.Machine); err != nil {
			return err
		}
	}
	return nil
}

// discardStale deletes the run's pre-patch snapshot of a machine another run's patch Job
// (holder) is on, unless the cloud took it after that Job ended: an image taken before, or
// while, another run patched the machine is not the machine before this run's patch. The
// snapshot is taken again once the machine is free.
func (r *PatchRunReconciler) discardStale(ctx context.Context, run *v1alpha1.MachineRun, m *v1alpha1.Machine, machine string, holder *batchv1.Job) error {
	namespace := ownerVMNamespace(m)
	if namespace == "" {
		return nil
	}
	snap := newObject(VirtualMachineSnapshotKind)
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: preSnapshotName(run, machine)}, snap); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	if ended, ok := jobEndedAt(holder); ok {
		if taken, err := time.Parse(time.RFC3339, snapshotTakenAt(snap)); err == nil && taken.After(ended) {
			return nil
		}
	}
	uid := snap.GetUID()
	return r.remove(ctx, snap, client.Preconditions{UID: &uid})
}

// jobEndedAt is when a Job ended: the time its Complete or Failed condition became True.
// A Job that runs, or whose condition carries no time, gives false.
func jobEndedAt(job *batchv1.Job) (time.Time, bool) {
	for _, c := range job.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue && !c.LastTransitionTime.IsZero() {
			return c.LastTransitionTime.Time, true
		}
	}
	return time.Time{}, false
}

// ownerVMNamespace is the namespace of the VirtualMachine that owns a machine, or "" when
// no VirtualMachine owns it.
func ownerVMNamespace(m *v1alpha1.Machine) string {
	if m == nil {
		return ""
	}
	o := m.Status.OwnerRef
	if o == nil || o.Kind != VirtualMachineKind.Kind || o.APIVersion != VirtualMachineKind.GroupVersion().String() || o.Name == "" {
		return ""
	}
	if o.Namespace != "" {
		return o.Namespace
	}
	return m.Namespace
}

// ownerVM reads the VirtualMachine that owns a machine and its cloud identifier. A machine
// no VirtualMachine owns, or whose VirtualMachine is gone or has no cloud identifier yet,
// gives an empty identifier.
func (r *PatchRunReconciler) ownerVM(ctx context.Context, m *v1alpha1.Machine) (*unstructured.Unstructured, string, error) {
	namespace := ownerVMNamespace(m)
	if namespace == "" {
		return nil, "", nil
	}
	vm := newObject(VirtualMachineKind)
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: m.Status.OwnerRef.Name}, vm); err != nil {
		return nil, "", client.IgnoreNotFound(err)
	}
	cloudID, _, _ := unstructured.NestedString(vm.Object, "status", "cloudId")
	return vm, cloudID, nil
}

// snapshotOf reads the pre-patch snapshot of one target of the run, and creates it when it
// is not there. A snapshot just created gives nil: the cloud has still to take it. So does a
// snapshot being deleted: it is not one to restore the machine from, and the next one is
// created when it is gone.
func (r *PatchRunReconciler) snapshotOf(ctx context.Context, run *v1alpha1.MachineRun, t *v1alpha1.RunTarget, vm *unstructured.Unstructured, cloudID string) (*unstructured.Unstructured, error) {
	name := preSnapshotName(run, t.Machine)
	snap := newObject(VirtualMachineSnapshotKind)
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: vm.GetNamespace(), Name: name}, snap)
	if err == nil && snap.GetDeletionTimestamp() != nil {
		return nil, nil
	}
	if err == nil || !apierrors.IsNotFound(err) {
		return snap, err
	}
	snap = newObject(VirtualMachineSnapshotKind)
	snap.SetNamespace(vm.GetNamespace())
	snap.SetName(name)
	snap.SetLabels(map[string]string{LabelPrePatchSnapshot: "true"})
	snap.SetAnnotations(map[string]string{AnnotationRun: run.Namespace + "/" + run.Name, AnnotationMachine: t.Machine})
	// The VirtualMachine owns its snapshots: they go when it goes.
	snap.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: vm.GetAPIVersion(), Kind: vm.GetKind(), Name: vm.GetName(), UID: vm.GetUID()}})
	snap.Object["spec"] = map[string]interface{}{"machineRef": map[string]interface{}{"name": vm.GetName(), "cloudId": cloudID}}
	if err := r.Client.Create(ctx, snap); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, err
	}
	return nil, nil
}

// pruneSnapshots deletes the pre-patch snapshots of a VirtualMachine whose retainDays have
// passed since the cloud took them; the Composition removes the cloud's snapshot with them.
// It deletes as well a snapshot the cloud has not taken within PreSnapshotLimit of its
// creation: the controller gives up on it at that limit, so it is one its run left behind
// (the run deleted while it waited). A younger one is kept, and so is keep, the snapshot of
// the run being reconciled.
func (r *PatchRunReconciler) pruneSnapshots(ctx context.Context, vm *unstructured.Unstructured, keep string) error {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(VirtualMachineSnapshotKind.GroupVersion().WithKind(VirtualMachineSnapshotKind.Kind + "List"))
	if err := r.Client.List(ctx, list, client.InNamespace(vm.GetNamespace()), client.MatchingLabels{LabelPrePatchSnapshot: "true"}); err != nil {
		return err
	}
	now := r.now()
	for i := range list.Items {
		s := &list.Items[i]
		if owner, _, _ := unstructured.NestedString(s.Object, "spec", "machineRef", "name"); owner != vm.GetName() || s.GetName() == keep {
			continue
		}
		if taken, err := time.Parse(time.RFC3339, snapshotTakenAt(s)); err != nil {
			if c := s.GetCreationTimestamp(); c.IsZero() || now.Before(c.Add(PreSnapshotLimit)) {
				continue
			}
		} else {
			days, found, _ := unstructured.NestedInt64(s.Object, "spec", "retainDays")
			if !found || days < 1 {
				days = DefaultRetainDays
			}
			if now.Before(taken.Add(time.Duration(days) * 24 * time.Hour)) {
				continue
			}
		}
		uid := s.GetUID()
		if err := r.remove(ctx, s, client.Preconditions{UID: &uid}); err != nil {
			return err
		}
	}
	return nil
}

// preSnapshotName is the name of the pre-patch snapshot of one machine (<namespace>/<name>)
// in one run: the same at every reconcile, and another for the machine's next run, also a
// run created again under the same name (its uid differs).
func preSnapshotName(run *v1alpha1.MachineRun, machine string) string {
	sum := sha256.Sum256([]byte(run.Namespace + "/" + run.Name + "/" + string(run.UID) + "|" + machine))
	return "pre-patch-" + hex.EncodeToString(sum[:])[:20]
}

func snapshotTakenAt(s *unstructured.Unstructured) string {
	at, _, _ := unstructured.NestedString(s.Object, "status", "takenAt")
	return at
}

// snapshotFailure is what the snapshot's conditions say of why it is not taken: the messages
// of its conditions that are not True, after ": ", or nothing.
func snapshotFailure(s *unstructured.Unstructured) string {
	conditions, _, _ := unstructured.NestedSlice(s.Object, "status", "conditions")
	var why []string
	for _, c := range conditions {
		m, _ := c.(map[string]interface{})
		if status, _ := m["status"].(string); status == "True" {
			continue
		}
		if msg, _ := m["message"].(string); msg != "" {
			why = append(why, msg)
		}
	}
	if len(why) == 0 {
		return ""
	}
	return ": " + strings.Join(why, "; ")
}

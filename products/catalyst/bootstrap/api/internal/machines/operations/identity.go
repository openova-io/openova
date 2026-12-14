package operations

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The messages of the identity conditions.
const (
	MessageHostKeyChanged     = "the machine offered an SSH host key that is not pinned"
	MessageFingerprintChanged = "the machine reported identifiers other than the recorded ones"
	MessageHostKeysPinned     = "the SSH host keys of the first run were pinned"
)

// The reasons a facts result is not applied to its Machine. A target that ends with one
// of them is Failed, and its message begins with the reason.
const (
	// ReasonIdentityNotCompared: the run compared no identifier with the pinned ones, or
	// read none to record. It is not a match: the run neither pins nor clears.
	ReasonIdentityNotCompared = "IdentityNotCompared"
	// ReasonQuarantineHeld: the Machine is quarantined and the run is not the one that
	// clears an identity quarantine, so it pins nothing.
	ReasonQuarantineHeld = "QuarantineHeld"
	// ReasonMachineReplaced: the Machine of the target is not the one the Job was made
	// for (another uid under the same name), so the result is dropped.
	ReasonMachineReplaced = "MachineReplaced"

	MessageIdentityNotCompared = ReasonIdentityNotCompared + ": the run compared no identifier with the pinned ones, so it neither pins nor clears"
	MessageNothingToRecord     = ReasonIdentityNotCompared + ": the run read no identifier or host key of the machine to record, so it pins nothing"
	MessageQuarantineHeld      = ReasonQuarantineHeld + ": the machine is quarantined and this run does not clear it, so it pins nothing"
	MessageMachineReplaced     = ReasonMachineReplaced + ": the Machine was made again after its Job was made, so the result was dropped"
)

// Clearing says whether a facts run may clear the machine's identity quarantine.
type Clearing struct {
	// Allowed: the run started after the quarantine began, and the machine's source
	// completed an enumeration that finished after the quarantine and saw the machine
	// (see clearing).
	Allowed bool
	// Named: the run's spec.targets names the machine (see Named).
	Named bool
}

// ApplyIdentity records the result of a facts run on st. It reports whether st changed,
// and the message of the reason when the result was not applied.
//
// The first run trusts what the machine offers, unless a quarantine of any reason holds:
// its host keys are pinned, the identifiers it read are recorded in PinnedFingerprint
// and the machine is Enrolled. A run that read no identifier to record pins nothing.
//
// Every later run is compared against that record and the pinned keys. Identifiers
// other than the recorded ones, or than the source's, or a key that is not pinned,
// quarantine the machine for a changed identity, and the run's result becomes
// IdentityMismatch with the message of the quarantine. A run that compared no
// identifier with the record is not a match: IdentityNotCompared, and nothing changes.
//
// The identity quarantine holds until a clearing run: Allowed (see Clearing), and then
// either at least one recorded identifier was compared and every compared one is equal,
// which proves the machine is the one enrolled with other host keys; or the run is
// Named, which proves only that a person asked for a run on this machine after the
// source saw it again: the act that takes a rebuilt machine's new identity. The clearing
// run is the only one that pins again: the keys it saw and the identifiers it read, in
// place of the old ones.
func ApplyIdentity(st *v1alpha1.MachineStatus, doc *runresult.Document, c Clearing, now time.Time) (bool, string) {
	if doc.Outcome == runresult.IdentityMismatch {
		return quarantine(st, doc.Message, now), ""
	}
	if doc.Outcome != runresult.Succeeded {
		return false, ""
	}
	seen := runresult.Fingerprint{}
	if doc.Fingerprint != nil {
		seen = *doc.Fingerprint
	}
	clearing := c.Allowed && quarantinedForIdentity(st)
	named := clearing && c.Named
	enrolled := len(st.HostKeys) > 0 || st.PinnedFingerprint != nil
	compared, mismatch := runner.CompareFingerprint(recorded(st.PinnedFingerprint), seen)
	switch {
	case runner.FingerprintMismatch(recorded(st.Fingerprint), seen), mismatch && !named:
		doc.Outcome, doc.Message = runresult.IdentityMismatch, MessageFingerprintChanged
		return quarantine(st, doc.Message, now), ""
	case enrolled && !clearing && !pinned(st.HostKeys, doc.HostKeys):
		doc.Outcome, doc.Message = runresult.IdentityMismatch, MessageHostKeyChanged
		return quarantine(st, doc.Message, now), ""
	case quarantined(st) && !clearing:
		return false, MessageQuarantineHeld
	case enrolled && !compared && !named:
		return false, MessageIdentityNotCompared
	case seen == (runresult.Fingerprint{}) || len(doc.HostKeys) == 0:
		return false, MessageNothingToRecord
	case enrolled && !clearing:
		return false, ""
	}
	if clearing {
		meta.RemoveStatusCondition(&st.Conditions, v1alpha1.ConditionQuarantined)
	}
	keys := make([]v1alpha1.HostKey, 0, len(doc.HostKeys))
	for _, k := range doc.HostKeys {
		keys = append(keys, v1alpha1.HostKey{Type: k.Type, SHA256: k.SHA256, PinnedAt: metav1.NewTime(now)})
	}
	st.HostKeys = keys
	st.PinnedFingerprint = &v1alpha1.Fingerprint{FirmwareUUID: seen.FirmwareUUID, InstanceUUID: seen.InstanceUUID, Serial: seen.Serial, MachineID: seen.MachineID}
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type: v1alpha1.ConditionEnrolled, Status: metav1.ConditionTrue,
		Reason: v1alpha1.ReasonHostKeysPinned, Message: MessageHostKeysPinned, LastTransitionTime: metav1.NewTime(now),
	})
	return true, ""
}

// Named reports whether the run's spec.targets names the machine: a person asked for
// this run on this machine. The scheduler's runs name no target.
func Named(run *v1alpha1.MachineRun, m *v1alpha1.Machine) bool {
	for _, n := range run.Spec.Targets {
		if n == m.Namespace+"/"+m.Name {
			return true
		}
	}
	return false
}

// quarantine sets the identity quarantine. It replaces a quarantine for another reason,
// whose transition time then is now: the identity quarantine begins now, and clearable
// compares the source's enumeration with that time. A quarantine already held for the
// identity keeps its time.
func quarantine(st *v1alpha1.MachineStatus, message string, now time.Time) bool {
	replaced := false
	if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionQuarantined); c != nil && c.Reason != v1alpha1.ReasonIdentityMismatch {
		replaced = meta.RemoveStatusCondition(&st.Conditions, v1alpha1.ConditionQuarantined)
	}
	set := meta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type: v1alpha1.ConditionQuarantined, Status: metav1.ConditionTrue,
		Reason: v1alpha1.ReasonIdentityMismatch, Message: message, LastTransitionTime: metav1.NewTime(now),
	})
	return replaced || set
}

// quarantined reports whether the machine is quarantined for any reason.
func quarantined(st *v1alpha1.MachineStatus) bool {
	return meta.IsStatusConditionTrue(st.Conditions, v1alpha1.ConditionQuarantined)
}

// quarantinedForIdentity reports whether the machine is quarantined for a changed identity.
func quarantinedForIdentity(st *v1alpha1.MachineStatus) bool {
	c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionQuarantined)
	return c != nil && c.Status == metav1.ConditionTrue && c.Reason == v1alpha1.ReasonIdentityMismatch
}

// pinned reports whether every key the run saw is pinned, with the fingerprint pinned
// for its type. A run that saw no key proves nothing and is not pinned.
func pinned(keys []v1alpha1.HostKey, seen []runresult.HostKey) bool {
	for _, s := range seen {
		found := false
		for _, k := range keys {
			found = found || (k.Type == s.Type && k.SHA256 == s.SHA256)
		}
		if !found {
			return false
		}
	}
	return len(seen) > 0
}

func recorded(f *v1alpha1.Fingerprint) *runresult.Fingerprint {
	if f == nil {
		return nil
	}
	return &runresult.Fingerprint{FirmwareUUID: f.FirmwareUUID, InstanceUUID: f.InstanceUUID, Serial: f.Serial, MachineID: f.MachineID}
}

// clearable reports whether the machine's source completed an enumeration after the
// machine's identity quarantine began, and that enumeration saw the machine. A
// machine with no such quarantine is not clearable: there is nothing to clear.
func (r *RunReconciler) clearable(ctx context.Context, m *v1alpha1.Machine) (bool, error) {
	c := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionQuarantined)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonIdentityMismatch || m.Spec.SourceRef.Name == "" {
		return false, nil
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(v1alpha1.MachineSourceKind)
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: m.Spec.SourceRef.Name}, u); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	src, err := v1alpha1.MachineSourceFromUnstructured(u)
	if err != nil {
		return false, err
	}
	e := src.Status.LastEnumeration
	return e != nil && e.Complete && e.ID != "" && e.ID == m.Status.LastEnumerationID &&
		e.FinishedAt.After(c.LastTransitionTime.Time), nil
}

// RecordOS records on st the operating system a facts run read, under the rules of the
// identity: only from a run ApplyIdentity accepted (it succeeded and gave no reason: the
// run that pinned, or a later run that matched the pinned identity), and only when the
// run read both a family and a version. It reports whether st changed.
func RecordOS(st *v1alpha1.MachineStatus, doc *runresult.Document, reason string) bool {
	if reason != "" || doc.Outcome != runresult.Succeeded || doc.OS == nil || doc.OS.Family == "" || doc.OS.Version == "" {
		return false
	}
	seen := v1alpha1.OS{Family: doc.OS.Family, Version: doc.OS.Version, Arch: doc.OS.Arch, Kernel: doc.OS.Kernel}
	if st.OS != nil && *st.OS == seen {
		return false
	}
	st.OS = &seen
	return true
}

// sourceReportsOS reports whether the machine's source reports an operating system
// itself (see v1alpha1.SourceReportsOS). Such a source's inventory writes the machine's
// OS, so a facts run does not. A machine whose source is gone has no such writer.
func (r *RunReconciler) sourceReportsOS(ctx context.Context, m *v1alpha1.Machine) (bool, error) {
	if m.Spec.SourceRef.Name == "" {
		return false, nil
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(v1alpha1.MachineSourceKind)
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: m.Spec.SourceRef.Name}, u); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	src, err := v1alpha1.MachineSourceFromUnstructured(u)
	if err != nil {
		return false, err
	}
	return v1alpha1.SourceReportsOS(src.Spec.Type), nil
}

// clearing reports whether a facts run started at startedAt may clear the machine's
// identity quarantine: the run started after the quarantine began and the machine is
// clearable. ApplyIdentity decides whether it does.
func (r *RunReconciler) clearing(ctx context.Context, m *v1alpha1.Machine, startedAt time.Time) (bool, error) {
	c := meta.FindStatusCondition(m.Status.Conditions, v1alpha1.ConditionQuarantined)
	if c == nil || !c.LastTransitionTime.Time.Before(startedAt) {
		return false, nil
	}
	return r.clearable(ctx, m)
}

// writeIdentity applies a facts result to the Machine's status and returns the message
// of the reason when it was not applied. The patch carries the resourceVersion read, so
// a write that raced another fails and the run is collected again.
func (r *RunReconciler) writeIdentity(ctx context.Context, run *v1alpha1.MachineRun, m *v1alpha1.Machine, doc *runresult.Document, startedAt time.Time) (string, error) {
	if m == nil {
		return "", nil
	}
	allowed, err := r.clearing(ctx, m, startedAt)
	if err != nil {
		return "", err
	}
	st := m.Status
	st.Conditions = append([]metav1.Condition(nil), m.Status.Conditions...)
	changed, reason := ApplyIdentity(&st, doc, Clearing{Allowed: allowed, Named: Named(run, m)}, r.now())
	if reason == "" && doc.Outcome == runresult.Succeeded {
		reports, err := r.sourceReportsOS(ctx, m)
		if err != nil {
			return "", err
		}
		if !reports && RecordOS(&st, doc, reason) {
			changed = true
		}
	}
	if !changed {
		return reason, nil
	}
	status := map[string]interface{}{"hostKeys": st.HostKeys, "pinnedFingerprint": st.PinnedFingerprint, "conditions": st.Conditions}
	if st.OS != nil {
		status["os"] = st.OS
	}
	patch, err := json.Marshal(map[string]interface{}{
		"metadata": map[string]interface{}{"resourceVersion": m.ResourceVersion},
		"status":   status,
	})
	if err != nil {
		return "", err
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(v1alpha1.MachineKind)
	u.SetNamespace(m.Namespace)
	u.SetName(m.Name)
	if err := r.Client.Status().Patch(ctx, u, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return "", fmt.Errorf("record the identity of %s/%s: %w", m.Namespace, m.Name, err)
	}
	return reason, nil
}

// Package inventory is the inventory controller of the machine plane. It reads each
// MachineSource, enumerates it and keeps one Machine object per machine it saw.
//
// This file holds the inventory rules as pure functions, so that every rule is a
// table test in rules_test.go: rule 1 (identity), rule 2 (a declared machine is
// not listed twice), rule 3 (complete or nothing), rule 4 (stale by the source's
// own listing), rule 5 (hold), rule 6 (revive), rule 7 (the identity of a
// machine), rules 8, 10 and 11 (quarantine of a shared identity or address),
// rule 12 (no address, no run), rule 13 (ownership), rule 15 (labels), rule 16
// (refresh on request) and the retire and purge times of spec.stale.
package inventory

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/source"
)

// MachineName is rule 1. A Machine of class node is named after its Node. Any other
// Machine is "<source name>-<first 10 hex digits of sha256(externalId)>". Together
// with its namespace and spec.sourceRef.name, the name stands for one externalId.
func MachineName(sourceName, class, externalID string) string {
	if class == v1alpha1.ClassNode {
		return externalID
	}
	sum := sha256.Sum256([]byte(externalID))
	return sourceName + "-" + hex.EncodeToString(sum[:])[:10]
}

// MayMarkStale is rule 3. Only an enumeration that ended without an error, says it
// is complete and read every scope may mark a machine stale.
func MayMarkStale(e source.Enumeration, err error) bool {
	if err != nil || !e.Complete || len(e.Scopes) == 0 {
		return false
	}
	for _, s := range e.Scopes {
		if !s.Readable {
			return false
		}
	}
	return true
}

// StaleCandidates is rule 4: the Active machines of the source that the enumeration
// did not list, by externalId, sorted. Time since a machine was last seen plays no part.
func StaleCandidates(active []string, listed map[string]bool) []string {
	var out []string
	for _, id := range active {
		if !listed[id] {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// Settings are the stale rules of one MachineSource, with the defaults applied.
type Settings struct {
	HoldPercent    int
	HoldMinimum    int
	RetireAfter    time.Duration
	PurgeAfter     time.Duration
	ReleaseHoldFor string
}

// SettingsOf reads spec.stale. An absent field takes its default: holdPercent 20,
// holdMinimum 10, retireAfter 720h, purgeAfter 2160h, releaseHoldFor "".
func SettingsOf(stale *v1alpha1.StaleSpec) (Settings, error) {
	s := Settings{HoldPercent: v1alpha1.DefaultHoldPercent, HoldMinimum: v1alpha1.DefaultHoldMinimum}
	retire, purge := v1alpha1.DefaultRetireAfter, v1alpha1.DefaultPurgeAfter
	if stale != nil {
		if stale.HoldPercent != nil {
			s.HoldPercent = int(*stale.HoldPercent)
		}
		if stale.HoldMinimum != nil {
			s.HoldMinimum = int(*stale.HoldMinimum)
		}
		if stale.RetireAfter != "" {
			retire = stale.RetireAfter
		}
		if stale.PurgeAfter != "" {
			purge = stale.PurgeAfter
		}
		s.ReleaseHoldFor = stale.ReleaseHoldFor
	}
	if s.HoldPercent < 1 || s.HoldPercent > 100 {
		return Settings{}, fmt.Errorf("spec.stale.holdPercent %d is not between 1 and 100", s.HoldPercent)
	}
	if s.HoldMinimum < 0 {
		return Settings{}, fmt.Errorf("spec.stale.holdMinimum %d is below 0", s.HoldMinimum)
	}
	var err error
	if s.RetireAfter, err = time.ParseDuration(retire); err != nil || s.RetireAfter <= 0 {
		return Settings{}, fmt.Errorf("spec.stale.retireAfter %q is not a positive duration", retire)
	}
	if s.PurgeAfter, err = time.ParseDuration(purge); err != nil || s.PurgeAfter <= 0 {
		return Settings{}, fmt.Errorf("spec.stale.purgeAfter %q is not a positive duration", purge)
	}
	return s, nil
}

// Trips is the threshold of rule 5: marking wouldMark of the active machines is
// more than HoldPercent of them and at least HoldMinimum machines.
func (s Settings) Trips(active, wouldMark int) bool {
	return wouldMark >= s.HoldMinimum && wouldMark*100 > s.HoldPercent*active
}

// Sweep is what one enumeration does to the machines it did not list.
type Sweep struct {
	Mark []string       // externalIds that become Stale
	Held *v1alpha1.Held // the hold to record, or nil when no sweep is held
}

// DecideSweep applies rules 3, 4 and 5 to one enumeration. active holds the
// externalIds of the source's Active machines and held the hold recorded so far.
//
//   - An enumeration that may not mark (rule 3) marks nothing and keeps the hold as it is.
//   - A sweep under the threshold marks every candidate and ends the hold.
//   - A sweep over the threshold marks nothing and is held. A hold that exists keeps its
//     enumerationId and its since; wouldMarkStale and live take the new numbers.
//   - When spec.stale.releaseHoldFor equals the enumerationId of the recorded hold, a
//     sweep over the threshold marks every candidate and ends the hold.
func DecideSweep(s Settings, e source.Enumeration, err error, active []string, held *v1alpha1.Held, now time.Time) Sweep {
	if !MayMarkStale(e, err) {
		return Sweep{Held: held}
	}
	listed := make(map[string]bool, len(e.Sightings))
	for _, sight := range e.Sightings {
		listed[sight.ExternalID] = true
	}
	candidates := StaleCandidates(active, listed)
	if !s.Trips(len(active), len(candidates)) {
		return Sweep{Mark: candidates}
	}
	if held != nil && s.ReleaseHoldFor != "" && s.ReleaseHoldFor == held.EnumerationID {
		return Sweep{Mark: candidates}
	}
	next := &v1alpha1.Held{EnumerationID: e.ID, Since: metav1.NewTime(now)}
	if held != nil {
		next.EnumerationID, next.Since = held.EnumerationID, held.Since
	}
	next.WouldMarkStale, next.Live = int32(len(candidates)), int32(len(active)) // #nosec G115 -- counts of objects in one namespace
	return Sweep{Held: next}
}

// Revive is rule 6. A Stale or Retired machine that a sighting lists again becomes
// Active; firstSeen is kept. It reports whether the phase changed.
func Revive(st *v1alpha1.MachineStatus) bool {
	if st.Phase != v1alpha1.PhaseStale && st.Phase != v1alpha1.PhaseRetired {
		return false
	}
	st.Phase, st.StaleSince = v1alpha1.PhaseActive, nil
	return true
}

// Targetable is rules 11 and 12: a quarantined machine is never the target of a
// run, and neither is a machine with no primary address. Class node is exempt
// from rule 12, because node mode uses no address.
func Targetable(m *v1alpha1.Machine) bool {
	if meta.IsStatusConditionTrue(m.Status.Conditions, v1alpha1.ConditionQuarantined) {
		return false
	}
	return m.Spec.Class == v1alpha1.ClassNode || m.Status.PrimaryAddress != ""
}

// VirtualMachineOwner is the apiVersion and kind of the object that owns a
// Machine of the source declared.
var VirtualMachineOwner = v1alpha1.OwnerRef{APIVersion: "compose.openova.io/v1alpha1", Kind: "VirtualMachine"}

// DeclaredProviderIDs collects, for rule 2, the provider ids of the Active
// Machines that a VirtualMachine owns.
func DeclaredProviderIDs(machines []*v1alpha1.Machine) map[string]bool {
	out := map[string]bool{}
	for _, m := range machines {
		if m.Status.Phase == v1alpha1.PhaseActive && m.Status.ProviderID != "" && declaredMachine(m) {
			out[m.Status.ProviderID] = true
		}
	}
	return out
}

// declaredMachine reports whether a VirtualMachine owns m.
func declaredMachine(m *v1alpha1.Machine) bool {
	o := m.Status.OwnerRef
	return o != nil && o.APIVersion == VirtualMachineOwner.APIVersion && o.Kind == VirtualMachineOwner.Kind
}

// ShadowedByDeclared is rule 2: a sighting of a source other than declared whose
// provider id is the provider id of a declared machine is that machine, and gets
// no Machine of its own. The source nodes is exempt: a Node's provider id has
// another form, and its Machine is the target of node mode.
func ShadowedByDeclared(sourceType, providerID string, declared map[string]bool) bool {
	if sourceType == v1alpha1.SourceTypeDeclared || sourceType == v1alpha1.SourceTypeNodes || providerID == "" {
		return false
	}
	return declared[providerID]
}

// IdentityOf is rule 7: the identity of a machine is its provider id when it has
// one, otherwise its source (namespace and name) and external id; with neither,
// nothing (""). The fingerprint is no identity: machines made from one image can
// share a firmware uuid.
func IdentityOf(m *v1alpha1.Machine) string {
	if p := strings.TrimSpace(m.Status.ProviderID); p != "" {
		return "provider:" + p
	}
	if id := strings.TrimSpace(m.Spec.ExternalID); id != "" {
		return "source:" + m.Namespace + "/" + m.Spec.SourceRef.Name + "/" + id
	}
	return ""
}

// Finding is why a machine is quarantined.
type Finding struct {
	Reason  string
	Message string
}

// Quarantine is rules 8 and 10 over the Machines of every source and namespace.
// Active Machines that share an identity (rule 7) are all quarantined with
// DuplicateIdentity (rule 8). Active Machines, other than class node, that share
// a primary address are all quarantined with AddressConflict (rule 10);
// DuplicateIdentity wins when both hold. The result maps a Machine's namespace
// and name to its finding; a Machine not in it is not quarantined. A message
// names the sharing Machines of the Machine's own namespace and only counts
// those of another namespace. A Machine that rule 2 shadows is no second
// identity: its source deletes it.
func Quarantine(machines []*v1alpha1.Machine) map[types.NamespacedName]Finding {
	byIdentity, byAddress := map[string][]types.NamespacedName{}, map[string][]types.NamespacedName{}
	declared := DeclaredProviderIDs(machines)
	for _, m := range machines {
		shadowed := m.Spec.Class != v1alpha1.ClassNode && !declaredMachine(m) && declared[m.Status.ProviderID]
		if m.Status.Phase != v1alpha1.PhaseActive || shadowed {
			continue
		}
		k := types.NamespacedName{Namespace: m.Namespace, Name: m.Name}
		if id := IdentityOf(m); id != "" {
			byIdentity[id] = append(byIdentity[id], k)
		}
		if m.Spec.Class != v1alpha1.ClassNode && m.Status.PrimaryAddress != "" {
			byAddress[m.Status.PrimaryAddress] = append(byAddress[m.Status.PrimaryAddress], k)
		}
	}
	out := map[types.NamespacedName]Finding{}
	mark := func(groups map[string][]types.NamespacedName, reason, what string) {
		for value, keys := range groups {
			if len(keys) < 2 {
				continue
			}
			for _, k := range keys {
				if _, done := out[k]; !done {
					out[k] = Finding{Reason: reason, Message: fmt.Sprintf("%s %s is shared by the Machines %s", what, value, sharers(k.Namespace, keys))}
				}
			}
		}
	}
	mark(byIdentity, v1alpha1.ReasonDuplicateIdentity, "the identity")
	mark(byAddress, v1alpha1.ReasonAddressConflict, "the primary address")
	return out
}

// sharers names the Machines of keys in namespace, sorted, and counts the others.
func sharers(namespace string, keys []types.NamespacedName) string {
	var names []string
	for _, k := range keys {
		if k.Namespace == namespace {
			names = append(names, k.Name)
		}
	}
	sort.Strings(names)
	s := strings.Join(names, ", ")
	if n := len(keys) - len(names); n > 0 {
		s += fmt.Sprintf(" and %d of another namespace", n)
	}
	return s
}

// SetQuarantine records a finding as the condition Quarantined of st, or removes
// the condition when f is nil. No event is published. It reports whether st changed.
// A quarantine for a changed identity is the operations controller's: a host key or
// fingerprint read over SSH differed from the recorded one. Enumeration neither
// clears nor replaces it; only a facts run after a complete enumeration of the
// machine's source does.
func SetQuarantine(st *v1alpha1.MachineStatus, f *Finding, now time.Time) bool {
	if c := meta.FindStatusCondition(st.Conditions, v1alpha1.ConditionQuarantined); c != nil &&
		c.Status == metav1.ConditionTrue && c.Reason == v1alpha1.ReasonIdentityMismatch {
		return false
	}
	if f == nil {
		return meta.RemoveStatusCondition(&st.Conditions, v1alpha1.ConditionQuarantined)
	}
	return meta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type: v1alpha1.ConditionQuarantined, Status: metav1.ConditionTrue,
		Reason: f.Reason, Message: f.Message, LastTransitionTime: metav1.NewTime(now),
	})
}

// OwnershipOf is rule 13. A machine of the source nodes is declared and owned by
// its Node; a machine of the source declared is declared and owned by its
// VirtualMachine; a machine of the source cloud-account is adopted when a person
// set the annotation machines.openova.io/adopted "true" on its Machine, else
// unmanaged. Only declared machines have an owner.
func OwnershipOf(sourceType string, sight source.Sighting, annotations map[string]string, namespace string) (string, *v1alpha1.OwnerRef) {
	switch sourceType {
	case v1alpha1.SourceTypeNodes:
		return v1alpha1.OwnershipDeclared, &v1alpha1.OwnerRef{APIVersion: "v1", Kind: "Node", Name: sight.ExternalID}
	case v1alpha1.SourceTypeDeclared:
		o := VirtualMachineOwner
		o.Namespace, o.Name = namespace, sight.DisplayName
		return v1alpha1.OwnershipDeclared, &o
	}
	if annotations[v1alpha1.AnnotationAdopted] == "true" {
		return v1alpha1.OwnershipAdopted, nil
	}
	return v1alpha1.OwnershipUnmanaged, nil
}

// Matches reports whether a label rule selects a machine: each non-empty field
// of the match equals the machine's. The family of a machine with none known
// is "unknown", as on its label.
func Matches(r v1alpha1.LabelRule, m *v1alpha1.Machine) bool {
	return (r.Match.Class == "" || r.Match.Class == m.Spec.Class) &&
		(r.Match.OSFamily == "" || r.Match.OSFamily == osFamilyOf(m)) &&
		(r.Match.DisplayNamePrefix == "" || strings.HasPrefix(m.Status.DisplayName, r.Match.DisplayNamePrefix))
}

// LabelsOf is rule 15: the labels of a Machine. The tags the source discovered
// come first, then the labels of every label rule that matches, in order, a
// later rule winning; the five labels of the inventory come last and always
// win. A tag of the group machines.openova.io/ is dropped, a label rule may set
// only the ring and the exposure of that group, and a key or value Kubernetes
// does not accept is dropped.
func LabelsOf(m *v1alpha1.Machine, rules []v1alpha1.LabelRule, tags map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range tags {
		if !strings.HasPrefix(k, v1alpha1.Group+"/") && validLabel(k, v) {
			out[k] = v
		}
	}
	for _, r := range rules {
		if !Matches(r, m) {
			continue
		}
		for k, v := range r.Labels {
			if strings.HasPrefix(k, v1alpha1.Group+"/") && k != v1alpha1.LabelRing && k != v1alpha1.LabelExposure {
				continue
			}
			if validLabel(k, v) {
				out[k] = v
			}
		}
	}
	for k, v := range labelsOf(m) {
		out[k] = v
	}
	return out
}

// labelsOf are the five labels of the inventory on a Machine.
func labelsOf(m *v1alpha1.Machine) map[string]string {
	return map[string]string{
		v1alpha1.LabelClass:     m.Spec.Class,
		v1alpha1.LabelOwnership: m.Status.Ownership,
		v1alpha1.LabelOSFamily:  osFamilyOf(m),
		v1alpha1.LabelPhase:     strings.ToLower(m.Status.Phase),
		v1alpha1.LabelSource:    m.Spec.SourceRef.Name,
	}
}

// osFamilyOf is the operating-system family of a Machine, "unknown" when none is known.
func osFamilyOf(m *v1alpha1.Machine) string {
	if m.Status.OS != nil && m.Status.OS.Family != "" {
		return m.Status.OS.Family
	}
	return "unknown"
}

func validLabel(k, v string) bool {
	return len(validation.IsQualifiedName(k)) == 0 && len(validation.IsValidLabelValue(v)) == 0
}

// RefreshRequested is rule 16: a person asks for an enumeration now by setting
// the annotation machines.openova.io/refresh-requested-at of a MachineSource to
// a new RFC 3339 time. A value that is unchanged or not such a time asks nothing.
func RefreshRequested(previous, current string) bool {
	if current == previous {
		return false
	}
	_, err := time.Parse(time.RFC3339, current)
	return err == nil
}

// DefaultCloudAccountInterval is how often a cloud-account or hypervisor
// source is read when spec.interval is empty.
const DefaultCloudAccountInterval = 6 * time.Hour

// IntervalOf reads spec.interval: how often the source is enumerated when
// nothing else asks. Zero means never. Empty is 6h for cloud-account and
// hypervisor, whose changes no object of this cluster follows, and never for
// the other types; a value that is not a positive duration is an error.
func IntervalOf(spec v1alpha1.MachineSourceSpec) (time.Duration, error) {
	if spec.Interval == "" {
		if spec.Type == v1alpha1.SourceTypeCloudAccount || spec.Type == v1alpha1.SourceTypeHypervisor {
			return DefaultCloudAccountInterval, nil
		}
		return 0, nil
	}
	d, err := time.ParseDuration(spec.Interval)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("spec.interval %q is not a positive duration", spec.Interval)
	}
	return d, nil
}

// Step is what the stale times ask for one machine.
type Step string

// The steps.
const (
	Keep   Step = "Keep"
	Retire Step = "Retire"
	Purge  Step = "Purge"
)

// Age applies the retire and purge times. A Stale machine is retired once it has been
// stale for RetireAfter; a Retired machine is deleted once RetireAfter plus PurgeAfter
// have passed since staleSince. The time returned is when the next step falls due;
// it is zero when no step will fall due (an Active machine, or no staleSince).
func Age(s Settings, st v1alpha1.MachineStatus, now time.Time) (Step, time.Time) {
	if st.StaleSince == nil {
		return Keep, time.Time{}
	}
	retireAt := st.StaleSince.Add(s.RetireAfter)
	purgeAt := retireAt.Add(s.PurgeAfter)
	switch st.Phase {
	case v1alpha1.PhaseStale:
		if !now.Before(retireAt) {
			if !now.Before(purgeAt) {
				return Purge, time.Time{}
			}
			return Retire, purgeAt
		}
		return Keep, retireAt
	case v1alpha1.PhaseRetired:
		if !now.Before(purgeAt) {
			return Purge, time.Time{}
		}
		return Keep, purgeAt
	}
	return Keep, time.Time{}
}

// MigrationFenced reports whether a Machine of a source of type sourceType is
// fenced by a migration: a hypervisor machine that carries the annotation
// openova.io/migration-fenced is never retired or purged, listed or not.
func MigrationFenced(sourceType string, annotations map[string]string) bool {
	if sourceType != v1alpha1.SourceTypeHypervisor {
		return false
	}
	_, fenced := annotations[v1alpha1.AnnotationMigrationFenced]
	return fenced
}

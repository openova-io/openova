package crossregion

import (
	"errors"
	"reflect"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ApplyCopy decides how the parent's cross-region Secret copy treats a
// destination Secret that already exists, and prepares it for the Update.
//
// matches says whether existing already carries desired's content
// (ContentMatches: Type and effective Data). It returns
// write=false when nothing is to be written, and otherwise overwrites
// Data, StringData, Type, Labels and Annotations of existing with desired's
// and clears its ownerReferences; changed says whether the bytes change, so
// a caller restarts consumers (#4878) only on a real change.
//
// The copy is always orphaned (#7922). A destination Secret that an object
// of the destination cluster minted stays owned by that object when only
// its bytes are overwritten, and is garbage-collected with it: that took the
// copies of `<instance>-ca` and `<instance>-replication` away with the
// ordinary Cluster `<instance>` a follower region once held before the
// database-pair flip. So an owned destination is written even when its bytes
// match; that write changes no byte and reports changed=false. Whether an
// owned destination may be written at all is ApplyGuardedCopy's decision.
func ApplyCopy(existing, desired *corev1.Secret, matches bool) (write, changed bool) {
	if matches && len(existing.OwnerReferences) == 0 {
		return false, false
	}
	existing.Data = desired.Data
	existing.StringData = desired.StringData
	existing.Type = desired.Type
	existing.Labels = desired.Labels
	existing.Annotations = desired.Annotations
	existing.OwnerReferences = nil
	return true, !matches
}

// The copy's answers for a destination it left alone (ApplyGuardedCopy);
// nothing was written.
var (
	ErrOwnedByExternalSecret  = errors.New("the destination Secret is owned by an ExternalSecret and left to it")
	ErrOwnedByDatabaseCluster = errors.New("the destination Secret is owned by a database Cluster of this region and holds other content: its running instances trust it, so it is not replaced; the copy follows once that Cluster is gone")
)

// ApplyGuardedCopy is ApplyCopy behind the guards a caller passes (CLD-168):
// when one reports true for existing, nothing is prepared and left is
// ErrOwnedByExternalSecret. The caller judges the very object its Update
// would carry (its resourceVersion), so a writer that takes the Secret over
// between the read and the write makes the Update fail with a Conflict, never
// overwrites it.
//
// One guard needs no caller (SOV-649): other content is never written over a
// Secret a database Cluster owns; left is then ErrOwnedByDatabaseCluster. The
// operator issued the running instances' certificates from that authority;
// with another one under its name it trusts them no longer. The caller refuses
// the replica flip, the desired state removes the Cluster (bp-postgres
// preFlipSecondary renders none), the garbage collector takes its Secrets, and
// the next pass of the level-triggered copy finds the name free. With equal
// content nothing is replaced, and the write only orphans (#7922).
func ApplyGuardedCopy(existing, desired *corev1.Secret, leave ...func(*corev1.Secret) bool) (write, changed bool, left error) {
	for _, l := range leave {
		if l(existing) {
			return false, false, ErrOwnedByExternalSecret
		}
	}
	matches := ContentMatches(existing, desired)
	if !matches && ownedBy(existing, "Cluster", "postgresql.cnpg.io/") {
		return false, false, ErrOwnedByDatabaseCluster
	}
	write, changed = ApplyCopy(existing, desired, matches)
	return write, changed, nil
}

// CopyOf is what the copy writes for src into namespace: its name, Labels,
// Annotations, Type and data, and no server-side or owner metadata
// (resourceVersion, UID, ownerReferences, managedFields, creationTimestamp),
// so the object is admissible on the destination.
func CopyOf(src *corev1.Secret, namespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: src.Name, Namespace: namespace, Labels: src.Labels, Annotations: src.Annotations},
		Type:       src.Type,
		Data:       src.Data,
		StringData: src.StringData,
	}
}

// ContentMatches reports whether the destination Secret already carries the
// desired content, so the copy skips a redundant Update on a steady-state
// heal pass (#3583). It compares Type and the EFFECTIVE data — Data overlaid
// with StringData — because the apiserver folds StringData into Data on
// write, so a destination created from desired reports the merged bytes
// under .Data with .StringData cleared. Labels and Annotations are not part
// of the match: the heal contract is about the credential material.
func ContentMatches(existing, desired *corev1.Secret) bool {
	if existing == nil || desired == nil || existing.Type != desired.Type {
		return false
	}
	return reflect.DeepEqual(EffectiveData(existing), EffectiveData(desired))
}

// EffectiveData returns Data overlaid with StringData (StringData wins, as on
// the apiserver), as a fresh map so callers never mutate the Secret. A nil
// and an empty Data compare equal.
func EffectiveData(s *corev1.Secret) map[string][]byte {
	out := make(map[string][]byte, len(s.Data)+len(s.StringData))
	for k, v := range s.Data {
		out[k] = v
	}
	for k, v := range s.StringData {
		out[k] = []byte(v)
	}
	return out
}

// OwnedByExternalSecret reports whether s carries an ownerReference to an
// ExternalSecret: the External Secrets operator writes it.
//
// CLD-168 — ONE WRITER PER SHARED-PG HUB SECRET. SEC-231 makes the shared-pg
// hub Secrets and their vc-mgmt copies ExternalSecrets (sharedAcrossRegions):
// the External Secrets operator writes each region's Secret from that
// region's store and carries the value to the peers itself (pushToPeers).
// The hub copy then reads at run time who writes each Secret in each region
// and stays the writer of a PLAIN Secret only: a primary Secret owned by an
// ExternalSecret is copied nowhere; a replica Secret owned by one is never
// created over, updated or orphaned (ApplyGuardedCopy with this guard); a
// plain or absent replica copy is written as before. So a replica's Secret
// has one writer before SEC-231 (the copy), one after it (its operator), and
// at most one in a roll-out's mixed state: owned on the primary only, nobody
// writes the replica's plain Secret, which keeps the last copied bytes until
// its own ExternalSecret adopts it (the operator adopts a Secret without a
// controller reference); owned on a replica only, its operator writes it and
// the primary's chart writes the primary's. Nothing deletes a Secret.
//
// Ownership at the pinned external-secrets v0.16.2: for creationPolicy Owner
// (platform/secrets-lib's) its reconciler calls SetControllerReference — an
// ownerReference of kind ExternalSecret, apiVersion external-secrets.io/v1
// — and sets the labels reconcile.external-secrets.io/created-by and
// reconcile.external-secrets.io/managed. The ownerReference is read, not a
// label: the copy carries labels to a replica but never ownerReferences, so
// only that region's operator can put one there. The group is matched without
// its version, so an external-secrets.io/v1beta1 owner that v0.10.7 wrote
// before the roll-out still counts.
func OwnedByExternalSecret(s *corev1.Secret) bool {
	return ownedBy(s, "ExternalSecret", "external-secrets.io/")
}

// ownedBy reports whether s carries an ownerReference to an object of kind in
// the API group (with its trailing slash), of any version.
func ownedBy(s *corev1.Secret, kind, group string) bool {
	if s == nil {
		return false
	}
	for _, ref := range s.OwnerReferences {
		if ref.Kind == kind && strings.HasPrefix(ref.APIVersion, group) {
			return true
		}
	}
	return false
}

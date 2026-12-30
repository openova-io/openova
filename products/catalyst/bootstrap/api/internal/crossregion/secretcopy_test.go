package crossregion

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestContentMatches covers the StringData/Type-aware comparison every copy
// of this package and of the handler uses to skip a write, including the
// API server's StringData→Data fold.
func TestContentMatches(t *testing.T) {
	base := func() *corev1.Secret {
		return &corev1.Secret{
			Type: corev1.SecretTypeTLS,
			Data: map[string][]byte{"tls.crt": []byte("A"), "tls.key": []byte("B")},
		}
	}
	if !ContentMatches(base(), base()) {
		t.Errorf("identical Secrets must match")
	}
	// Type drift → no match.
	a, b := base(), base()
	b.Type = corev1.SecretTypeOpaque
	if ContentMatches(a, b) {
		t.Errorf("Type drift must NOT match")
	}
	// Data drift → no match.
	a, b = base(), base()
	b.Data["tls.crt"] = []byte("Z")
	if ContentMatches(a, b) {
		t.Errorf("Data drift must NOT match")
	}
	// StringData on the desired side folds into the effective data and must
	// compare equal to a destination that already carries it under .Data.
	desired := &corev1.Secret{Type: corev1.SecretTypeOpaque, StringData: map[string]string{"k": "v"}}
	existing := &corev1.Secret{Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"k": []byte("v")}}
	if !ContentMatches(existing, desired) {
		t.Errorf("StringData(desired) vs folded Data(existing) must match (API server fold semantics)")
	}
	// nil guard.
	if ContentMatches(nil, base()) || ContentMatches(base(), nil) {
		t.Errorf("nil operand must never match")
	}
}

// #7922: ApplyCopy orphans every write and writes an owned destination
// even when its bytes already match.
func TestApplyCopy_OrphansAndWritesOwnedDestination_7922(t *testing.T) {
	owner := []metav1.OwnerReference{{APIVersion: "postgresql.cnpg.io/v1", Kind: "Cluster", Name: "shared-pg", UID: "u1"}}
	desired := &corev1.Secret{Type: corev1.SecretTypeTLS, Data: map[string][]byte{"ca.crt": []byte("region-a")}}
	cases := []struct {
		name               string
		owners             []metav1.OwnerReference
		matches            bool
		write, changed     bool
		wantData, wantType string
	}{
		{"unowned and matching: nothing to write", nil, true, false, false, "old", ""},
		{"owned and matching: orphaned, no byte changes", owner, true, true, false, "region-a", string(corev1.SecretTypeTLS)},
		{"owned and drifted: orphaned and rewritten", owner, false, true, true, "region-a", string(corev1.SecretTypeTLS)},
		{"unowned and drifted: rewritten", nil, false, true, true, "region-a", string(corev1.SecretTypeTLS)},
	}
	for _, c := range cases {
		existing := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{OwnerReferences: c.owners}, Data: map[string][]byte{"ca.crt": []byte("old")}}
		write, changed := ApplyCopy(existing, desired, c.matches)
		if write != c.write || changed != c.changed {
			t.Errorf("%s: write=%v changed=%v, want write=%v changed=%v", c.name, write, changed, c.write, c.changed)
		}
		if string(existing.Data["ca.crt"]) != c.wantData || string(existing.Type) != c.wantType {
			t.Errorf("%s: data=%q type=%q, want data=%q type=%q", c.name, existing.Data["ca.crt"], existing.Type, c.wantData, c.wantType)
		}
		if write && len(existing.OwnerReferences) != 0 {
			t.Errorf("%s: a written copy keeps ownerReferences %v; the garbage collector deletes it with its owner", c.name, existing.OwnerReferences)
		}
	}
}

// esOwner is the ownerReference the External Secrets operator (v0.16.2, and
// v0.10.7 before it) puts on a target of creationPolicy Owner
// (controllerutil.SetControllerReference).
func esOwner(apiVersion, kind string) []metav1.OwnerReference {
	controller := true
	return []metav1.OwnerReference{{APIVersion: apiVersion, Kind: kind, Name: "es", UID: "u-es", Controller: &controller}}
}

// CLD-168: an ExternalSecret ownerReference, of any version of the group, is
// ownership; a copied label, another owner or another kind of the group is not.
func TestOwnedByExternalSecret_CLD168(t *testing.T) {
	cases := []struct {
		name string
		s    *corev1.Secret
		want bool
	}{
		{"an owner written by v0.10.7 before the roll-out (v1beta1)", &corev1.Secret{ObjectMeta: metav1.ObjectMeta{OwnerReferences: esOwner("external-secrets.io/v1beta1", "ExternalSecret")}}, true},
		{"a v0.16.2 external-secrets.io/v1 owner", &corev1.Secret{ObjectMeta: metav1.ObjectMeta{OwnerReferences: esOwner("external-secrets.io/v1", "ExternalSecret")}}, true},
		{"CNPG Cluster owner (the #7922 replica-auth shape)", &corev1.Secret{ObjectMeta: metav1.ObjectMeta{OwnerReferences: esOwner("postgresql.cnpg.io/v1", "Cluster")}}, false},
		{"another group's ExternalSecret kind", &corev1.Secret{ObjectMeta: metav1.ObjectMeta{OwnerReferences: esOwner("example.com/v1", "ExternalSecret")}}, false},
		{"a PushSecret of external-secrets", &corev1.Secret{ObjectMeta: metav1.ObjectMeta{OwnerReferences: esOwner("external-secrets.io/v1alpha1", "PushSecret")}}, false},
		{"the created-by label alone (a copied label, no owner)", &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"reconcile.external-secrets.io/created-by": "h"}}}, false},
		{"plain Secret", &corev1.Secret{}, false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := OwnedByExternalSecret(c.s); got != c.want {
			t.Errorf("%s: OwnedByExternalSecret = %v, want %v", c.name, got, c.want)
		}
	}
}

// CLD-168: ApplyGuardedCopy leaves an existing destination its guard reports
// owned — matching or not, nothing prepared — and is ApplyCopy otherwise:
// a plain destination is rewritten, and without a guard an owned one is
// overwritten and orphaned (#7922). CopyOf carries no owner metadata.
func TestApplyGuardedCopy_LeavesExternalSecretOwned_CLD168(t *testing.T) {
	src := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hub", UID: "u-a", ResourceVersion: "7", OwnerReferences: esOwner("external-secrets.io/v1", "ExternalSecret")},
		Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"password": []byte("region-a")}}
	desired := CopyOf(src, "shared-data")
	if desired.Namespace != "shared-data" || desired.UID != "" || desired.ResourceVersion != "" || len(desired.OwnerReferences) != 0 || string(desired.Data["password"]) != "region-a" {
		t.Fatalf("CopyOf = %+v, want src's name and data in shared-data with no server-side or owner metadata", desired.ObjectMeta)
	}
	owned := esOwner("external-secrets.io/v1", "ExternalSecret")
	cluster := esOwner("postgresql.cnpg.io/v1", "Cluster")
	cases := []struct {
		name           string
		owners         []metav1.OwnerReference
		pw             string
		leave          []func(*corev1.Secret) bool
		write, changed bool
		left           error
	}{
		{"owned and drifted, guarded: left alone", owned, "region-b", []func(*corev1.Secret) bool{OwnedByExternalSecret}, false, false, ErrOwnedByExternalSecret},
		{"owned and matching, guarded: left alone, not orphaned", owned, "region-a", []func(*corev1.Secret) bool{OwnedByExternalSecret}, false, false, ErrOwnedByExternalSecret},
		{"plain and drifted, guarded: rewritten", nil, "region-b", []func(*corev1.Secret) bool{OwnedByExternalSecret}, true, true, nil},
		{"plain and matching, guarded: nothing to write", nil, "region-a", []func(*corev1.Secret) bool{OwnedByExternalSecret}, false, false, nil},
		{"owned and drifted, no guard: overwritten and orphaned (#7922)", owned, "region-b", nil, true, true, nil},
		{"a database Cluster's own, other content: left alone (SOV-649)", cluster, "region-b", nil, false, false, ErrOwnedByDatabaseCluster},
		{"a database Cluster's own, equal content: orphaned, no byte changes (#7922)", cluster, "region-a", nil, true, false, nil},
		{"another group's Cluster: overwritten", esOwner("example.com/v1", "Cluster"), "region-b", nil, true, true, nil},
	}
	for _, c := range cases {
		existing := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hub", OwnerReferences: c.owners}, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"password": []byte(c.pw)}}
		write, changed, left := ApplyGuardedCopy(existing, desired, c.leave...)
		if write != c.write || changed != c.changed || left != c.left {
			t.Errorf("%s: write=%v changed=%v left=%v, want write=%v changed=%v left=%v", c.name, write, changed, left, c.write, c.changed, c.left)
		}
		if left != nil && (string(existing.Data["password"]) != c.pw || len(existing.OwnerReferences) != 1) {
			t.Errorf("%s: a destination left to its owner was changed: %+v", c.name, existing)
		}
	}
}

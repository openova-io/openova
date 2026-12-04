package intent

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// grant is a UserAccess that binds tier to subject cluster-wide, as the
// route /rbac/assign writes it.
func grant(name, subject, tier string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "access.openova.io/v1alpha1", "kind": "UserAccess",
		"spec": map[string]interface{}{"user": map[string]interface{}{"keycloakSubject": subject}, "sovereignRef": "example",
			"tierRoleRef": "openova:tier-" + tier},
	}}
	u.SetName(name)
	u.SetLabels(map[string]string{"catalyst.openova.io/tier": tier})
	return u
}

const alicePath = "clusters/example.invalid/intent/access/rbac-alice.yaml"

func TestCreateAccessCommitsOneGrantFileThatFluxApplies(t *testing.T) {
	f, c, d := newTest(t)
	out, err := CreateAccess(context.Background(), d, grant("rbac-alice", "alice", "viewer"), testUser, gitwrite.ViaAPI)
	if err != nil || !out.Applied || out.State != "" {
		t.Fatalf("CreateAccess = %+v, %v; want applied", out, err)
	}
	if got := commitSummaries(f); !reflect.DeepEqual(got, []string{"Grant access rbac-alice " + alicePath}) {
		t.Fatalf("commits = %q", got)
	}
	file := scheduleFileAt(t, f, alicePath)
	if file == nil || file.GetLabels()[ManagedByLabel] != ManagedByValue || file.GetLabels()["catalyst.openova.io/tier"] != "viewer" ||
		file.GetNamespace() != "" {
		t.Fatalf("file = %v", file)
	}
	live := c.Get(testCluster, "useraccess", "", "rbac-alice")
	if live == nil || live.GetAnnotations()[ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("the cluster does not show the change %s: %v", out.ChangeID, live)
	}
}

func TestCreateAccessRefusesANameThatHasAFileOrRunsWithoutOneOrIsNoObjectName(t *testing.T) {
	f, c, d := newTest(t)
	f.Put(OfferRepo, alicePath, []byte("kind: UserAccess\n"))
	if _, err := CreateAccess(context.Background(), d, grant("rbac-alice", "alice", "viewer"), testUser, gitwrite.ViaAPI); !gitwrite.IsConflict(err) {
		t.Fatalf("a file: err = %v, want a conflict", err)
	}
	c.set(grant("rbac-bob", "bob", "viewer"))
	if _, err := CreateAccess(context.Background(), d, grant("rbac-bob", "bob", "viewer"), testUser, gitwrite.ViaAPI); !errors.Is(err, ErrAccessExists) || !errors.Is(err, ErrExists) {
		t.Fatalf("a live grant without a file: err = %v, want ErrAccessExists", err)
	}
	var schema *SchemaError
	if _, err := CreateAccess(context.Background(), d, grant("../rbac-eve", "eve", "viewer"), testUser, gitwrite.ViaAPI); !errors.As(err, &schema) {
		t.Fatalf("a name that is no object name: err = %v, want a SchemaError", err)
	}
	if got := commitSummaries(f); len(got) != 0 {
		t.Fatalf("a refused create committed %q", got)
	}
}

func TestUpdateAccessEditsTheFile(t *testing.T) {
	f, c, d := newTest(t)
	if _, err := CreateAccess(context.Background(), d, grant("rbac-alice", "alice", "viewer"), testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	out, err := UpdateAccess(context.Background(), d, "rbac-alice", func(o *unstructured.Unstructured) error {
		o.SetLabels(map[string]string{"catalyst.openova.io/tier": "admin"})
		return unstructured.SetNestedField(o.Object, "openova:tier-admin", "spec", "tierRoleRef")
	}, testUser, gitwrite.ViaAPI)
	if err != nil || !out.Applied {
		t.Fatalf("UpdateAccess = %+v, %v; want applied", out, err)
	}
	live := c.Get(testCluster, "useraccess", "", "rbac-alice")
	ref, _, _ := unstructured.NestedString(live.Object, "spec", "tierRoleRef")
	if ref != "openova:tier-admin" || live.GetLabels()["catalyst.openova.io/tier"] != "admin" || live.GetAnnotations()[ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("live = %v", live)
	}
	if got := commitSummaries(f); len(got) != 2 || got[1] != "Change access rbac-alice "+alicePath {
		t.Fatalf("commits = %q", got)
	}
}

// A live grant of catalyst-api that predates the routes is adopted before it
// is changed; a grant of another component, or none, is refused unchanged.
func TestUpdateAccessAdoptsALiveGrantAndRefusesAnotherComponentsGrant(t *testing.T) {
	f, c, d := newTest(t)
	c.set(grant("rbac-alice", "alice", "viewer"))
	owned := grant("acme-ceo", "ceo@acme.example", "admin")
	owned.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "orgs.openova.io/v1", Kind: "Organization", Name: "acme", UID: "u1"}})
	c.set(owned)
	helm := grant("qa-user1", "qa", "developer")
	helm.SetLabels(map[string]string{ManagedByLabel: "Helm"})
	c.set(helm)
	tier := func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, "openova:tier-admin", "spec", "tierRoleRef")
	}
	if _, err := UpdateAccess(context.Background(), d, "rbac-alice", tier, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatalf("UpdateAccess of a live grant without a file: %v", err)
	}
	if got := commitSummaries(f); !reflect.DeepEqual(got, []string{"Adopt existing access grants " + alicePath, "Change access rbac-alice " + alicePath}) {
		t.Fatalf("commits = %q", got)
	}
	for _, name := range []string{"acme-ceo", "qa-user1"} {
		if _, err := UpdateAccess(context.Background(), d, name, tier, testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotAPIGrant) {
			t.Fatalf("UpdateAccess of %s: err = %v, want ErrNotAPIGrant", name, err)
		}
	}
	if _, err := UpdateAccess(context.Background(), d, "ghost", tier, testUser, gitwrite.ViaAPI); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("UpdateAccess of a missing grant: err = %v, want ErrNotFound", err)
	}
	if got := commitSummaries(f); len(got) != 2 {
		t.Fatalf("a refused update committed: %q", got)
	}
}

func TestDeleteAccessDeletesTheFileAndFluxPrunesTheGrant(t *testing.T) {
	f, c, d := newTest(t)
	if _, err := CreateAccess(context.Background(), d, grant("rbac-alice", "alice", "viewer"), testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	out, err := DeleteAccess(context.Background(), d, "rbac-alice", testUser, gitwrite.ViaAPI)
	if err != nil || !out.Applied || out.State != "" {
		t.Fatalf("DeleteAccess = %+v, %v; want applied", out, err)
	}
	if file := scheduleFileAt(t, f, alicePath); file != nil || c.Get(testCluster, "useraccess", "", "rbac-alice") != nil {
		t.Fatalf("after the delete: file %v, live %v", file, c.Get(testCluster, "useraccess", "", "rbac-alice"))
	}
	if got := commitSummaries(f); len(got) != 2 || got[1] != "Revoke access rbac-alice "+alicePath {
		t.Fatalf("commits = %q", got)
	}
	if _, err := DeleteAccess(context.Background(), d, "rbac-alice", testUser, gitwrite.ViaAPI); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("a second delete: err = %v, want ErrNotFound", err)
	}
}

// A revoke before Flux applies the adoption (the lazy adoption of a request,
// or the one at start) would delete a file Flux never had in its inventory,
// so the grant would stay: it is ErrNotReady and commits nothing until then.
func TestDeleteAccessWaitsUntilFluxAppliesTheAdoption(t *testing.T) {
	f, c, d := newTest(t)
	c.set(grant("rbac-alice", "alice", "viewer"))
	f.off = true
	if _, err := AdoptAccess(context.Background(), d, []*unstructured.Unstructured{c.Get(testCluster, "useraccess", "", "rbac-alice")}); err != nil {
		t.Fatal(err)
	}
	if _, err := DeleteAccess(context.Background(), d, "rbac-alice", testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotReady) || len(f.Commits()) != 1 {
		t.Fatalf("a revoke before the adoption is applied: err = %v, %d commits; want ErrNotReady and the adoption alone", err, len(f.Commits()))
	}
	f.paths[alicePath] = [3]string{"useraccess", "", "rbac-alice"} // Flux applies the adoption
	c.set(scheduleFileAt(t, f, alicePath))
	f.off = false
	if out, err := DeleteAccess(context.Background(), d, "rbac-alice", testUser, gitwrite.ViaAPI); err != nil || !out.Applied || c.Get(testCluster, "useraccess", "", "rbac-alice") != nil {
		t.Fatalf("a revoke once the adoption is applied = %+v, %v; want the grant pruned", out, err)
	}
}

// A change or revoke of a grant whose create is committed and not applied
// (no live grant yet) is ErrNotReady and commits nothing; once the live grant
// carries the create's change, the revoke commits and Flux prunes it.
func TestUpdateAndDeleteAccessWaitUntilFluxAppliesTheCreate(t *testing.T) {
	f, c, d := newTest(t)
	f.off, d.SyncWait = true, 50*time.Millisecond
	if out, err := CreateAccess(context.Background(), d, grant("rbac-alice", "alice", "viewer"), testUser, gitwrite.ViaAPI); err != nil || out.Applied {
		t.Fatalf("CreateAccess = %+v, %v; want committed, not applied", out, err)
	}
	keep := func(o *unstructured.Unstructured) error { return nil }
	if _, err := UpdateAccess(context.Background(), d, "rbac-alice", keep, testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotReady) {
		t.Fatalf("a change before the create is applied: err = %v; want ErrNotReady", err)
	}
	if _, err := DeleteAccess(context.Background(), d, "rbac-alice", testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotReady) || len(f.Commits()) != 1 {
		t.Fatalf("a revoke before the create is applied: err = %v, %d commits; want ErrNotReady and the create alone", err, len(f.Commits()))
	}
	f.paths[alicePath] = [3]string{"useraccess", "", "rbac-alice"} // Flux applies the create
	c.set(scheduleFileAt(t, f, alicePath))
	f.off, d.SyncWait = false, 5*time.Second
	if out, err := DeleteAccess(context.Background(), d, "rbac-alice", testUser, gitwrite.ViaAPI); err != nil || !out.Applied || c.Get(testCluster, "useraccess", "", "rbac-alice") != nil {
		t.Fatalf("a revoke once the create is applied = %+v, %v; want the grant pruned", out, err)
	}
}

// Adoption writes one commit with the grants of catalyst-api that have no
// file, and leaves out the organization-controller's, a chart's and one
// marked for deletion; a second adoption commits nothing.
func TestAdoptAccessCommitsTheAPIGrantsOnce(t *testing.T) {
	f, _, d := newTest(t)
	seed := grant("useraccess-owner-op-at-example-org", "op@example.org", "owner")
	seed.SetLabels(nil)
	seed.SetAnnotations(map[string]string{"catalyst.openova.io/user-email": "op@example.org"})
	seed.SetUID("uid-1")
	seed.Object["status"] = map[string]interface{}{"rolebindingsCreated": int64(1)}
	owned := grant("acme-ceo", "ceo@acme.example", "admin")
	owned.SetLabels(map[string]string{ManagedByLabel: "catalyst", "openova.io/managed-by": "organization-controller"})
	owned.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "orgs.openova.io/v1", Kind: "Organization", Name: "acme", UID: "u1"}})
	helm := grant("qa-user1", "qa", "developer")
	helm.SetLabels(map[string]string{ManagedByLabel: "Helm"})
	gone := grant("rbac-gone", "gone", "viewer")
	now := metav1.Now()
	gone.SetDeletionTimestamp(&now)
	live := []*unstructured.Unstructured{grant("rbac-alice", "alice", "viewer"), seed, owned, helm, gone}
	adopted, err := AdoptAccess(context.Background(), d, live)
	if err != nil || !reflect.DeepEqual(adopted, []string{"rbac-alice", "useraccess-owner-op-at-example-org"}) {
		t.Fatalf("AdoptAccess = %v, %v", adopted, err)
	}
	ownerPath := "clusters/example.invalid/intent/access/useraccess-owner-op-at-example-org.yaml"
	if got := commitSummaries(f); !reflect.DeepEqual(got, []string{"Adopt existing access grants " + alicePath + "," + ownerPath}) {
		t.Fatalf("commits = %q", got)
	}
	file := scheduleFileAt(t, f, ownerPath)
	if file == nil || file.Object["status"] != nil || file.GetUID() != "" || file.GetAnnotations()["catalyst.openova.io/user-email"] != "op@example.org" ||
		file.GetLabels()[ManagedByLabel] != ManagedByValue {
		t.Fatalf("the adopted file = %v", file)
	}
	if again, err := AdoptAccess(context.Background(), d, live); err != nil || len(again) != 0 || len(f.Commits()) != 1 {
		t.Fatalf("a second adoption = %v, %v, %d commits", again, err, len(f.Commits()))
	}
}

func TestAccessReadyRefusesMissingDependenciesAndAnotherSovereign(t *testing.T) {
	_, _, d := newTest(t)
	ok := func(context.Context) (Deps, error) { return d, nil }
	cases := []struct {
		name string
		deps func(context.Context) (Deps, error)
		fqdn string
		want error
	}{
		{"nil deps", nil, "example.invalid", ErrNotConfigured},
		{"failing deps", func(context.Context) (Deps, error) { return Deps{}, errors.New("no token") }, "example.invalid", ErrNotConfigured},
		{"not adopted", func(context.Context) (Deps, error) { return Deps{}, ErrAccessNotReady }, "example.invalid", ErrNotReady},
		{"no cache", func(context.Context) (Deps, error) { return Deps{Git: d.Git, FQDN: d.FQDN}, nil }, "example.invalid", ErrNotConfigured},
		{"another Sovereign", ok, "other.invalid", ErrOtherSovereign},
	}
	for _, tc := range cases {
		if _, err := AccessReady(context.Background(), tc.deps, tc.fqdn); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
	if got, err := AccessReady(context.Background(), ok, "Example.Invalid"); err != nil || got.ClusterID != testCluster {
		t.Fatalf("this Sovereign: %+v, %v", got, err)
	}
}

// The file is the only writer of a grant's spec (the useraccess-controller
// writes no spec of a grant from Git), so every write of a file adds, once,
// the scopes that the tier's ClusterRole enforces: a create, an update and an
// adoption. A tier that enforces none adds nothing.
func TestAccessFilesCarryTheScopesTheirTierEnforces(t *testing.T) {
	f, c, d := newTest(t)
	cr := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRole"}}
	cr.SetName("openova:tier-developer")
	cr.SetAnnotations(map[string]string{"catalyst.openova.io/enforced-scopes": `[{"key":"openova.io/env-type","value":"dev"}]`})
	c.set(cr)
	c.set(grant("rbac-carol", "carol", "developer"))
	ctx := context.Background()
	scopes := func(name string) []interface{} {
		s, _, _ := unstructured.NestedSlice(scheduleFileAt(t, f, AccessPath(d.FQDN, name)).Object, "spec", "scopes")
		return s
	}
	for _, g := range []*unstructured.Unstructured{grant("rbac-alice", "alice", "viewer"), grant("rbac-bob", "bob", "developer")} {
		if _, err := CreateAccess(ctx, d, g, testUser, gitwrite.ViaAPI); err != nil {
			t.Fatal(err)
		}
	}
	if got := scopes("rbac-alice"); len(got) != 0 {
		t.Fatalf("a viewer's file has the scopes %v; want none", got)
	}
	for i := 0; i < 2; i++ {
		if _, err := UpdateAccess(ctx, d, "rbac-alice", func(o *unstructured.Unstructured) error {
			o.SetLabels(map[string]string{"catalyst.openova.io/tier": "developer"})
			return nil
		}, testUser, gitwrite.ViaAPI); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := AdoptAccess(ctx, d, []*unstructured.Unstructured{c.Get(testCluster, "useraccess", "", "rbac-carol")}); err != nil {
		t.Fatal(err)
	}
	dev := []interface{}{map[string]interface{}{"key": "openova.io/env-type", "value": "dev"}}
	for _, name := range []string{"rbac-alice", "rbac-bob", "rbac-carol"} {
		if got := scopes(name); !reflect.DeepEqual(got, dev) {
			t.Errorf("the file of %s has the scopes %v; want %v", name, got, dev)
		}
	}
}

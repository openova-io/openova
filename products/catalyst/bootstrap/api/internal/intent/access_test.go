package intent

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"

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

// acmeOwnerGrant is the path of the grant of owner@acme.test of acme.
const acmeOwnerGrant = "clusters/example.invalid/intent/access/acme-owner-at-acme-test.yaml"

// ownerGrantSpec is the spec the organization-controller wrote for an owner.
func ownerGrantSpec(slug, email, role string) map[string]interface{} {
	return map[string]interface{}{
		"user": map[string]interface{}{"keycloakSubject": email}, "sovereignRef": slug,
		"applications": []interface{}{map[string]interface{}{"app": slug, "role": role, "namespaces": []interface{}{slug}}},
	}
}

// The name, the subject and the role of each owner's grant are the ones the
// organization-controller looks for (its ownerGrantName and grantNamesOwner):
// the subject is the address in lower case, as the identity server holds it.
func TestOwnerGrantsDeriveTheControllersGrants(t *testing.T) {
	org := organization("acme")
	org.Object["spec"].(map[string]interface{})["owners"] = []interface{}{
		map[string]interface{}{"email": "CEO@Acme.com", "role": "owner"},
		map[string]interface{}{"email": "ops_lead+oncall@acme.com", "role": "admin"},
		map[string]interface{}{"email": "dev@acme.com", "role": "developer"},
		map[string]interface{}{"email": "dev@acme.com", "role": "viewer"},
		map[string]interface{}{"email": "auditor@acme.com", "role": "auditor"},
	}
	got := OwnerGrants(org)
	want := []struct{ name, email, role string }{
		{"acme-ceo-at-acme-com", "ceo@acme.com", "admin"},
		{"acme-ops-lead-plus-oncall-at-acme-com-b50f3ce07c3d2e21a0ff", "ops_lead+oncall@acme.com", "admin"},
		{"acme-dev-at-acme-com", "dev@acme.com", "viewer"}, // the later entry of one e-mail wins
		{"acme-auditor-at-acme-com", "auditor@acme.com", "viewer"},
	}
	if len(got) != len(want) {
		t.Fatalf("%d grants; want %d", len(got), len(want))
	}
	for i, w := range want {
		g := got[i]
		if g.GetName() != w.name || !reflect.DeepEqual(g.Object["spec"], ownerGrantSpec("acme", w.email, w.role)) ||
			!reflect.DeepEqual(g.GetLabels(), map[string]string{OrganizationLabel: "acme", "openova.io/sovereign": "example.invalid", OwnerGrantLabel: OwnerGrantValue}) ||
			len(g.GetOwnerReferences()) != 0 || g.GetAPIVersion() != "access.openova.io/v1alpha1" || g.GetKind() != "UserAccess" {
			t.Errorf("grant %d = %v; want %s with role %s", i, g.Object, w.name, w.role)
		}
		if errs := Validate(g); len(errs) > 0 {
			t.Errorf("grant %s fails the schema: %v", g.GetName(), errs)
		}
	}
	if OwnerGrants(grant("x", "y", "viewer")) != nil {
		t.Fatal("OwnerGrants of a UserAccess; want nil")
	}
}

// The grant of an owner is not changed by the access routes, file or not: its
// owner list is the Organization's. A grant of the routes still is.
func TestAPIGrantIsFalseForAnOwnerGrant(t *testing.T) {
	fileBorn := OwnerGrants(organization("acme"))[0]
	fileBorn.SetLabels(map[string]string{OwnerGrantLabel: OwnerGrantValue, ManagedByLabel: ManagedByValue})
	if APIGrant(fileBorn) || !OwnerGrant(fileBorn) {
		t.Fatal("APIGrant of a Flux-labelled owner grant; want false")
	}
	if !APIGrant(grant("rbac-alice", "alice", "viewer")) {
		t.Fatal("APIGrant of a grant of the routes; want true")
	}
	f, _, d := newTest(t)
	if _, err := CreateOrganization(context.Background(), d, organization("acme"), testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	name := "acme-owner-at-acme-test"
	if _, err := UpdateAccess(context.Background(), d, name, func(o *unstructured.Unstructured) error { return nil }, testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotAPIGrant) {
		t.Fatalf("UpdateAccess of an owner grant with a file: err = %v, want ErrNotAPIGrant", err)
	}
	if _, err := DeleteAccess(context.Background(), d, name, testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotAPIGrant) {
		t.Fatalf("DeleteAccess of an owner grant with a file: err = %v, want ErrNotAPIGrant", err)
	}
	if n := len(f.Commits()); n != 1 {
		t.Fatalf("%d commits; want the create alone", n)
	}
}

// A grant the organization-controller wrote (an owner reference, no file) is
// adopted under its name with the derived spec; a role change of the owner
// rewrites the file with its blob as precondition; equal files commit nothing.
func TestCommitOwnerGrantsAdoptsAndFollowsTheOwnerList(t *testing.T) {
	f, c, d := newTest(t)
	f.off = true
	ctx := context.Background()
	live := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "access.openova.io/v1alpha1", "kind": "UserAccess", "spec": ownerGrantSpec("acme", "owner@acme.test", "admin")}}
	live.SetName("acme-owner-at-acme-test")
	live.SetLabels(map[string]string{OrganizationLabel: "acme", OwnerGrantLabel: OwnerGrantValue, ManagedByLabel: "catalyst"})
	live.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "orgs.openova.io/v1", Kind: "Organization", Name: "acme", UID: "u1"}})
	c.set(live)
	org := organization("acme")
	if names, err := CommitOwnerGrants(ctx, d, org); err != nil || names != nil || len(f.Commits()) != 0 {
		t.Fatalf("an Organization without a file: %v, %v, %d commits; want nothing", names, err, len(f.Commits()))
	}
	putOrgFile(t, f, org)
	names, err := CommitOwnerGrants(ctx, d, org)
	if err != nil || !reflect.DeepEqual(names, []string{"acme-owner-at-acme-test"}) {
		t.Fatalf("CommitOwnerGrants = %v, %v; want the live grant's name", names, err)
	}
	commits := f.Commits()
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{acmeOwnerGrant}) ||
		!strings.HasPrefix(commits[0].Message, "Grant the owners of Organization acme\n") || !strings.Contains(commits[0].Message, "Requested-Via: controller") {
		t.Fatalf("commits %+v; want one commit of the grant by the controller", commits)
	}
	file := scheduleFileAt(t, f, acmeOwnerGrant)
	if !reflect.DeepEqual(file.Object["spec"], ownerGrantSpec("acme", "owner@acme.test", "admin")) || file.GetLabels()[ManagedByLabel] != ManagedByValue ||
		len(file.GetOwnerReferences()) != 0 || file.GetAnnotations()[ChangeIDAnnotation] == "" {
		t.Fatalf("the adopted file: %v", file.Object)
	}
	if names, err := CommitOwnerGrants(ctx, d, org); err != nil || len(names) != 0 || len(f.Commits()) != 1 {
		t.Fatalf("an equal file: %v, %v, %d commits; want nothing committed", names, err, len(f.Commits()))
	}
	_, before, err := f.Read(ctx, orgScope, OfferRepo, acmeOwnerGrant)
	if err != nil {
		t.Fatal(err)
	}
	// The owner list is read from Git: the object of the cache is not changed.
	changed := organization("acme")
	changed.Object["spec"].(map[string]interface{})["owners"] = []interface{}{map[string]interface{}{"email": "owner@acme.test", "role": "viewer"}}
	putOrgFile(t, f, changed)
	if names, err := CommitOwnerGrants(ctx, d, org); err != nil || len(names) != 1 {
		t.Fatalf("a role change: %v, %v; want the grant rewritten", names, err)
	}
	if file := scheduleFileAt(t, f, acmeOwnerGrant); !reflect.DeepEqual(file.Object["spec"], ownerGrantSpec("acme", "owner@acme.test", "viewer")) {
		t.Fatalf("the file after the role change: %v", file.Object["spec"])
	}
	if _, after, _ := f.Read(ctx, orgScope, OfferRepo, acmeOwnerGrant); after == before || len(f.Commits()) != 2 {
		t.Fatalf("blob %s (was %s), %d commits; want the file rewritten in a second commit", after, before, len(f.Commits()))
	}
}

// The grant file an owner has under an earlier name is moved to the owner's name
// in one commit: the person keeps one grant. A file of the Organization that
// names nobody of the owner list stays, and so does another Organization's.
func TestCommitOwnerGrantsMovesAGrantToItsOwnersName(t *testing.T) {
	f, _, d := newTest(t)
	f.off = true
	ctx := context.Background()
	org := organization("acme")
	putOrgFile(t, f, org)
	put := func(name, slug, email string) string {
		g := OwnerGrants(org)[0].DeepCopy()
		g.SetName(name)
		g.SetLabels(map[string]string{OrganizationLabel: slug, OwnerGrantLabel: OwnerGrantValue, ManagedByLabel: ManagedByValue})
		g.Object["spec"] = ownerGrantSpec(slug, email, "admin")
		b, err := Serialize(g)
		if err != nil {
			t.Fatal(err)
		}
		path := AccessPath(d.FQDN, name)
		f.Put(OfferRepo, path, b)
		return path
	}
	moved := put("acme-old-name", "acme", "Owner@acme.test")
	left := put("acme-left-at-acme-test", "acme", "left@acme.test")
	beta := put("acme-of-beta", "beta", "owner@acme.test")
	names, err := CommitOwnerGrants(ctx, d, org)
	if err != nil || !reflect.DeepEqual(names, []string{"acme-owner-at-acme-test"}) {
		t.Fatalf("CommitOwnerGrants = %v, %v; want the owner's grant", names, err)
	}
	if n := len(f.Commits()); n != 1 {
		t.Fatalf("%d commits; want the new name and the removal in one", n)
	}
	for path, want := range map[string]bool{acmeOwnerGrant: true, moved: false, left: true, beta: true} {
		if _, sha, err := f.Read(ctx, orgScope, OfferRepo, path); (err == nil && sha != "") != want {
			t.Errorf("the file %s is there: %v (%v); want %v", path, !want, err, want)
		}
	}
	if names, err := CommitOwnerGrants(ctx, d, org); err != nil || len(names) != 0 || len(f.Commits()) != 1 {
		t.Fatalf("a second run: %v, %v, %d commits; want nothing committed", names, err, len(f.Commits()))
	}
}

// grantRacer is a commit library on which another writer creates the file at
// path just before each commit.
type grantRacer struct {
	*flux
	path string
}

func (r grantRacer) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	r.Put(OfferRepo, r.path, []byte("kind: UserAccess\n"))
	return r.flux.Commit(ctx, c)
}

// An Organization marked for deletion gets no grant; a conflict, on a grant
// file or on the Organization's file, commits nothing and is not an error.
func TestCommitOwnerGrantsSkipsADeletedOrganizationAndTakesAConflictAsDone(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	putOrgFile(t, f, organization("acme"))
	marked := organization("acme")
	now := metav1.Now()
	marked.SetDeletionTimestamp(&now)
	if names, err := CommitOwnerGrants(ctx, d, marked); err != nil || names != nil || len(f.Commits()) != 0 {
		t.Fatalf("an Organization marked for deletion: %v, %v, %d commits; want nothing", names, err, len(f.Commits()))
	}
	for _, raced := range []string{acmeOwnerGrant, orgDir + "/acme.yaml"} {
		d.Git = grantRacer{flux: f, path: raced}
		if names, err := CommitOwnerGrants(ctx, d, organization("acme")); err != nil || names != nil || len(f.Commits()) != 0 {
			t.Fatalf("a change of %s before the commit: %v, %v, %d commits; want nothing and no error", raced, names, err, len(f.Commits()))
		}
		putOrgFile(t, f, organization("acme"))
	}
}

// The review's case: the commit that deletes an Organization deletes the
// files of its owners' grants, and a pass that runs before Flux prunes the
// object (the cache still holds it, not marked) commits no grant again: the
// Organization's file is gone. The mirror case: a create whose object Flux
// has not applied yet holds the grant in its own commit.
func TestCommitOwnerGrantsFollowsGitNotTheCache(t *testing.T) {
	f, c, d := newTest(t)
	ctx := context.Background()
	if _, err := CreateOrganization(ctx, d, organization("acme"), testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	f.off = true
	d.SyncWait = 50 * time.Millisecond
	if _, err := DeleteOrganization(ctx, d, "acme", testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	lingering := c.Get(testCluster, "organization", "", "acme")
	if lingering == nil || lingering.GetDeletionTimestamp() != nil {
		t.Fatalf("the test needs the object in the cache, not marked: %v", lingering)
	}
	if names, err := CommitOwnerGrants(ctx, d, lingering); err != nil || names != nil {
		t.Fatalf("the pass after the delete commit: %v, %v; want nothing", names, err)
	}
	if scheduleFileAt(t, f, acmeOwnerGrant) != nil || len(f.Commits()) != 2 {
		t.Fatalf("a grant file came back after the delete commit (%d commits)", len(f.Commits()))
	}

	out, err := CreateOrganization(ctx, d, organization("beta"), testUser, gitwrite.ViaAPI)
	if err != nil || out.Applied || c.Get(testCluster, "organization", "", "beta") != nil {
		t.Fatalf("a create Flux has not applied: %+v, %v; want committed and not applied", out, err)
	}
	if g := scheduleFileAt(t, f, AccessPath(d.FQDN, "beta-owner-at-beta-test")); g == nil || !OwnerGrant(g) {
		t.Fatalf("the grant of beta's owner is not in the create commit: %v", g)
	}
}

// Every owner's grant has a name the cluster accepts, and no two owners have the
// same one; the same table stands in the organization-controller.
func TestOwnerGrantNameIsValidAndOneOwners(t *testing.T) {
	of := map[string]string{}
	for _, c := range []struct{ slug, email, want string }{
		{"acme", "CEO@Acme.com", "acme-ceo-at-acme-com"},
		{"acme", "first.last@acme.com", "acme-first-last-at-acme-com"},
		{"acme", "first-last@acme.com", "acme-first-last-at-acme-com-f74be54e484e2617dfb2"},
		{"acme", "first_last@acme.com", "acme-first-last-at-acme-com-f6c846e5ae4f57c1061f"},
		{"acme", "ops+oncall@acme.com", "acme-ops-plus-oncall-at-acme-com-4e099eb04ea021a05ac7"},
		{"acme", "\u00f6@acme.example", "acme---at-acme-example-734bab6bdaa49778e3fa"},
		{"acme", "\u00e4@acme.example", "acme---at-acme-example-d0ad1319703df5bac5a6"},
		{"acme", "owner@b\u00fccher.example", "acme-owner-at-b-cher-example-4afcc26a51ee312f3b90"},
		{"acme", "\u0645\u0627\u0644\u0643@acme.example", "acme------at-acme-example-4d972233d1d528b004a3"},
		{"acme", "a.at.b@c.example", "acme-a-at-b-at-c-example-b05d244c48035b8617f9"},
		{"acme", "a@b.at.c.example", "acme-a-at-b-at-c-example"},
		{"acme-east", "it@acme.example", "acme-east-it-at-acme-example-a6a49f8a3b251c527492"},
		{"acme", "east-it@acme.example", "acme-east-it-at-acme-example-6aa1ee6d06c44cf74fdf"},
		{"acme", strings.Repeat("a", 199) + ".b@acme.example", "acme-" + strings.Repeat("a", 174) + "-1fec2b6994597fc371c1"},
		{"acme", strings.Repeat("a", 199) + ".c@acme.example", "acme-" + strings.Repeat("a", 174) + "-cbb48a681680ca36e59b"},
	} {
		got := ownerGrantName(c.slug, c.email)
		if got != c.want {
			t.Errorf("ownerGrantName(%q, %q) = %q, want %q", c.slug, c.email, got, c.want)
		}
		if errs := validation.IsDNS1123Subdomain(got); len(errs) > 0 {
			t.Errorf("%q is no object name: %v", got, errs)
		}
		if other := of[got]; other != "" {
			t.Errorf("the owners %q and %q have one name %q", other, c.slug+" "+c.email, got)
		}
		of[got] = c.slug + " " + c.email
	}
	if a, b := ownerGrantName("acme", " CEO@acme.com"), ownerGrantName("acme", "ceo@ACME.com"); a != b {
		t.Errorf("one address in two spellings has the names %q and %q; want one", a, b)
	}
}

// watchSpy notes each start of a wait for the cluster.
type watchSpy struct {
	ObjectCache
	steps *[]string
}

func (w watchSpy) Watch(cluster, kind string) (<-chan CacheEvent, func()) {
	*w.steps = append(*w.steps, "wait")
	return w.ObjectCache.Watch(cluster, kind)
}

// Committed is called once per committed change, before the wait for the
// cluster, and not for a refused change or one that changes nothing.
func TestCommittedIsCalledAfterTheCommitAndBeforeTheWait(t *testing.T) {
	f, c, d := newTest(t)
	var steps []string
	d.Cache = watchSpy{c, &steps}
	// Each step needs the one before it applied, so the wait ends with the
	// cache's event and never with its time limit, however slow the machine is.
	f.delay, d.SyncWait = 0, time.Hour
	d.Committed = func(out Outcome) {
		if out.Commit == "" || out.Noop {
			t.Errorf("called with %+v", out)
		}
		steps = append(steps, "committed")
	}
	ctx := context.Background()
	expect := func(what string, err error, wantErr bool, want ...string) {
		t.Helper()
		if (err != nil) != wantErr || strings.Join(steps, " ") != strings.Join(want, " ") {
			t.Errorf("%s: steps %q, err %v; want %q", what, steps, err, want)
		}
		steps = nil
	}
	admin := func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, "openova:tier-admin", "spec", "tierRoleRef")
	}

	out, err := CreateAccess(ctx, d, grant("rbac-alice", "alice", "viewer"), testUser, gitwrite.ViaAPI)
	expect("create", err, false, "committed", "wait")
	if !out.Applied {
		t.Fatalf("create = %+v, want applied", out)
	}
	_, err = CreateAccess(ctx, d, grant("rbac-alice", "alice", "viewer"), testUser, gitwrite.ViaAPI)
	expect("create of a name that exists", err, true)
	out, err = UpdateAccess(ctx, d, "rbac-alice", admin, testUser, gitwrite.ViaAPI)
	expect("update", err, false, "committed", "wait")
	if !out.Applied {
		t.Fatalf("update = %+v, want applied", out)
	}
	_, err = UpdateAccess(ctx, d, "rbac-alice", admin, testUser, gitwrite.ViaAPI)
	expect("update that changes nothing", err, false)
	// Nothing applies the delete, so any time limit ends this wait the same way.
	f.off, d.SyncWait = true, time.Millisecond
	out, err = DeleteAccess(ctx, d, "rbac-alice", testUser, gitwrite.ViaAPI)
	expect("delete that the cluster has not applied", err, false, "committed", "wait")
	if out.Applied {
		t.Errorf("delete = %+v, want not applied", out)
	}
}

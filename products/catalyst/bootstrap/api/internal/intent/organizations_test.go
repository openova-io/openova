package intent

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// orgDir is the folder of the Organization files of the test Sovereign.
const orgDir = "clusters/example.invalid/intent/organizations"

var orgScope = gitwrite.FleetIntent("example.invalid")

// organization is an Organization the schema accepts.
func organization(slug string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "orgs.openova.io/v1", "kind": "Organization",
		"metadata": map[string]interface{}{"name": slug, "labels": map[string]interface{}{"openova.io/tenant-id": "t-" + slug}},
		"spec": map[string]interface{}{"slug": slug, "displayName": strings.ToUpper(slug), "kind": "customer", "tier": "org",
			"planSlug": "s", "billingMode": "real", "sovereignRef": "example.invalid",
			"owners": []interface{}{map[string]interface{}{"email": "owner@" + slug + ".test", "role": "owner"}}},
	}}
}

// orgFileOf reads and parses the committed file of Organization slug.
func orgFileOf(t *testing.T, f *flux, slug string) (*unstructured.Unstructured, string) {
	t.Helper()
	b, sha, err := f.Read(context.Background(), orgScope, OfferRepo, orgDir+"/"+slug+".yaml")
	if err != nil {
		t.Fatalf("read the file of Organization %s: %v", slug, err)
	}
	obj, ok := parseFile(b)
	if !ok {
		t.Fatalf("the file of Organization %s holds no object", slug)
	}
	return obj, sha
}

func putOrgFile(t *testing.T, f *flux, obj *unstructured.Unstructured) {
	t.Helper()
	b, err := Serialize(obj)
	if err != nil {
		t.Fatal(err)
	}
	f.Put(OfferRepo, orgDir+"/"+obj.GetName()+".yaml", b)
}

func TestOrganizationPath(t *testing.T) {
	if got := OrganizationPath("t1.omani.works", "acme"); got != "clusters/t1.omani.works/intent/organizations/acme.yaml" {
		t.Fatalf("OrganizationPath: %s", got)
	}
}

func TestCreateOrganizationCommitsItsFileToTheFleetRepository(t *testing.T) {
	f, c, d := newTest(t)
	out, err := CreateOrganization(context.Background(), d, organization("acme"), testUser, gitwrite.ViaAPI)
	if err != nil {
		t.Fatal(err)
	}
	commits := f.Commits()
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{orgDir + "/acme.yaml", acmeOwnerGrant}) || commits[0].Repo.Owner != "openova" ||
		commits[0].Repo.Name != "sovereign-regions" || commits[0].Author != testUser ||
		!strings.HasPrefix(commits[0].Message, "Create Organization acme\n") || !strings.Contains(commits[0].Message, "Requested-Via: api") ||
		!strings.Contains(commits[0].Message, "Change-Id: "+out.ChangeID) {
		t.Fatalf("commits: %+v; want one commit of the file of acme in openova/sovereign-regions", commits)
	}
	if !out.Applied || out.State != "" || out.Noop || out.Targets[0].Path != orgDir+"/acme.yaml" {
		t.Fatalf("outcome: %+v; want applied", out)
	}
	live := c.Get(testCluster, "organization", "", "acme")
	if live == nil || live.GetAnnotations()[ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("the Organization in the cache: %v; want the change %s", live, out.ChangeID)
	}
	file, sha := orgFileOf(t, f, "acme")
	if file.GetLabels()[ManagedByLabel] != ManagedByValue || file.GetLabels()["openova.io/tenant-id"] != "t-acme" || sha != out.ETag {
		t.Fatalf("the file of acme: labels %v, blob %s; want managed-by flux, the tenant id and the ETag %s", file.GetLabels(), sha, out.ETag)
	}
	if want, _, _ := unstructured.NestedMap(organization("acme").Object, "spec"); !reflect.DeepEqual(file.Object["spec"], want) {
		t.Fatalf("the spec of the file: %v; want %v", file.Object["spec"], want)
	}
	grant := scheduleFileAt(t, f, acmeOwnerGrant)
	if grant == nil || !OwnerGrant(grant) || grant.GetLabels()[ManagedByLabel] != ManagedByValue ||
		!reflect.DeepEqual(grant.Object["spec"], ownerGrantSpec("acme", "owner@acme.test", "admin")) {
		t.Fatalf("the grant file of acme's owner: %v", grant)
	}
	if live := c.Get(testCluster, "useraccess", "", "acme-owner-at-acme-test"); live == nil || live.GetAnnotations()[ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("the owner grant in the cache: %v; want the change %s", live, out.ChangeID)
	}
}

// One commit holds the Organization and one grant per owner; an owner whose
// e-mail makes no object name refuses the create, and nothing is committed.
func TestCreateOrganizationCommitsAGrantPerOwnerInTheSameCommit(t *testing.T) {
	f, _, d := newTest(t)
	org := organization("beta")
	org.Object["spec"].(map[string]interface{})["owners"] = []interface{}{
		map[string]interface{}{"email": "ceo@beta.test", "role": "owner"},
		map[string]interface{}{"email": "dev@beta.test", "role": "developer"},
	}
	if _, err := CreateOrganization(context.Background(), d, org, testUser, gitwrite.ViaEvent); err != nil {
		t.Fatal(err)
	}
	access := "clusters/example.invalid/intent/access/"
	want := []string{orgDir + "/beta.yaml", access + "beta-ceo-at-beta-test.yaml", access + "beta-dev-at-beta-test.yaml"}
	if commits := f.Commits(); len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, want) {
		t.Fatalf("commits %+v; want one commit of %v", commits, want)
	}
	if g := scheduleFileAt(t, f, access+"beta-dev-at-beta-test.yaml"); !reflect.DeepEqual(g.Object["spec"], ownerGrantSpec("beta", "dev@beta.test", "editor")) {
		t.Fatalf("the developer's grant: %v", g.Object["spec"])
	}
	// The pass over the Organizations finds the files of the create equal to
	// what it derives and commits nothing.
	if names, err := CommitOwnerGrants(context.Background(), d, org); err != nil || len(names) != 0 || len(f.Commits()) != 1 {
		t.Fatalf("the pass after the create: %v, %v, %d commits; want nothing committed", names, err, len(f.Commits()))
	}
	bad := organization("gamma")
	bad.Object["spec"].(map[string]interface{})["owners"] = []interface{}{map[string]interface{}{"email": ".", "role": "owner"}}
	var schema *SchemaError
	if _, err := CreateOrganization(context.Background(), d, bad, testUser, gitwrite.ViaEvent); !errors.As(err, &schema) {
		t.Fatalf("an owner whose e-mail makes no object name: %v; want a SchemaError", err)
	}
	if n := len(f.Commits()); n != 1 {
		t.Fatalf("%d commits; want the first create alone", n)
	}
	// An address with an apostrophe has its grant.
	bad.Object["spec"].(map[string]interface{})["owners"] = []interface{}{map[string]interface{}{"email": "o'brien@gamma.test", "role": "owner"}}
	if _, err := CreateOrganization(context.Background(), d, bad, testUser, gitwrite.ViaEvent); err != nil {
		t.Fatal(err)
	}
	want = []string{orgDir + "/gamma.yaml", access + OwnerGrants(bad)[0].GetName() + ".yaml"}
	if commits := f.Commits(); len(commits) != 2 || !reflect.DeepEqual(commits[1].Paths, want) {
		t.Fatalf("commits %+v; want a second one of %v", commits, want)
	}
}

// A file of the name is a conflict; a live Organization of the name without
// a file is ErrOrganizationExists, a 409 as AlreadyExists was. Neither commits.
func TestCreateOrganizationRefusesANameThatHasAFileOrRuns(t *testing.T) {
	f, c, d := newTest(t)
	putOrgFile(t, f, organization("acme"))
	_, err := CreateOrganization(context.Background(), d, organization("acme"), testUser, gitwrite.ViaAPI)
	var conflict *gitwrite.ConflictError
	if !errors.As(err, &conflict) || conflict.Path != orgDir+"/acme.yaml" {
		t.Fatalf("a name with a file: %v; want a conflict on its file", err)
	}
	c.set(organization("beta"))
	_, err = CreateOrganization(context.Background(), d, organization("beta"), testUser, gitwrite.ViaAPI)
	if !errors.Is(err, ErrOrganizationExists) || !errors.Is(err, ErrExists) {
		t.Fatalf("a live name without a file: %v; want ErrOrganizationExists", err)
	}
	if status, body := Refusal(err); status != http.StatusConflict || body["error"] != "application-exists" {
		t.Fatalf("Refusal: %d %v; want 409", status, body)
	}
	if n := len(f.Commits()); n != 0 {
		t.Fatalf("%d commits; want none", n)
	}
}

// The schema judges a create before the commit: the reserved slug mgmt, and the
// names of the platform's own sign-in realms.
func TestCreateOrganizationRefusesASpecItsSchemaRefuses(t *testing.T) {
	for _, slug := range []string{"mgmt", "sovereign", "master"} {
		f, _, d := newTest(t)
		_, err := CreateOrganization(context.Background(), d, organization(slug), testUser, gitwrite.ViaAPI)
		var schema *SchemaError
		if !errors.As(err, &schema) || !strings.Contains(err.Error(), "spec.slug") {
			t.Fatalf("%s: err %v; want a schema refusal of spec.slug", slug, err)
		}
		if n := len(f.Commits()); n != 0 {
			t.Fatalf("%s: %d commits; want none", slug, n)
		}
	}
}

// A name whose zone is another domain of the Sovereign is refused before the commit.
func TestCreateOrganizationRefusesTheNameOfAnotherParentDomain(t *testing.T) {
	f, _, d := newTest(t)
	d.ParentDomains = []string{"orgs.example", "west.orgs.example"}
	obj := organization("west")
	if err := unstructured.SetNestedField(obj.Object, "orgs.example", "spec", "tenantPublic", "parentDomain"); err != nil {
		t.Fatal(err)
	}
	_, err := CreateOrganization(context.Background(), d, obj, testUser, gitwrite.ViaAPI)
	var schema *SchemaError
	if !errors.As(err, &schema) || !strings.Contains(err.Error(), "west.orgs.example") {
		t.Fatalf("err %v; want a refusal that names the domain", err)
	}
	if n := len(f.Commits()); n != 0 {
		t.Fatalf("%d commits; want none", n)
	}
}

func TestUpdateOrganizationEditsTheFileAndHonoursIfMatch(t *testing.T) {
	f, c, d := newTest(t)
	if _, err := CreateOrganization(context.Background(), d, organization("acme"), testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	_, before := orgFileOf(t, f, "acme")
	rename := func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, "Acme Renamed", "spec", "displayName")
	}
	out, err := UpdateOrganization(context.Background(), d, "acme", "", rename, testUser, gitwrite.ViaEvent)
	if err != nil {
		t.Fatal(err)
	}
	file, after := orgFileOf(t, f, "acme")
	if name, _, _ := unstructured.NestedString(file.Object, "spec", "displayName"); name != "Acme Renamed" || after == before || out.ETag != after {
		t.Fatalf("the file after the update: displayName %q, blob %s (was %s), ETag %s", name, after, before, out.ETag)
	}
	if live := c.Get(testCluster, "organization", "", "acme"); !out.Applied || live.GetAnnotations()[ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("outcome %+v, live %v; want the update applied", out, live)
	}
	commits := f.Commits()
	if !strings.HasPrefix(commits[len(commits)-1].Message, "Update Organization acme\n") {
		t.Fatalf("the last commit: %q", commits[len(commits)-1].Message)
	}
	_, err = UpdateOrganization(context.Background(), d, "acme", before, rename, testUser, gitwrite.ViaEvent)
	var conflict *gitwrite.ConflictError
	if !errors.As(err, &conflict) || conflict.Current != after {
		t.Fatalf("an old If-Match: %v; want a conflict naming the blob %s", err, after)
	}
	if _, err := UpdateOrganization(context.Background(), d, "absent", "", rename, testUser, gitwrite.ViaEvent); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("an Organization without a file: %v; want ErrNotFound", err)
	}
	if n := len(f.Commits()); n != 2 {
		t.Fatalf("%d commits; want the create and one update", n)
	}
}

func TestDeleteOrganizationDeletesTheFileAndFluxPrunesIt(t *testing.T) {
	f, c, d := newTest(t)
	if _, err := CreateOrganization(context.Background(), d, organization("acme"), testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	out, err := DeleteOrganization(context.Background(), d, "acme", testUser, gitwrite.ViaAPI)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Read(context.Background(), orgScope, OfferRepo, orgDir+"/acme.yaml"); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("the file after the delete: %v; want it gone", err)
	}
	commits := f.Commits()
	if len(commits) != 2 || !strings.HasPrefix(commits[1].Message, "Delete Organization acme\n") || c.Get(testCluster, "organization", "", "acme") != nil || !out.Applied {
		t.Fatalf("commits %+v, outcome %+v; want the delete committed and the Organization pruned", commits, out)
	}
	// The owner's grant goes in the same commit: its file has no owner
	// reference, so no garbage collector would delete it. The grant of another
	// Organization whose name begins the same stays.
	if !reflect.DeepEqual(commits[1].Paths, []string{orgDir + "/acme.yaml", acmeOwnerGrant}) || scheduleFileAt(t, f, acmeOwnerGrant) != nil ||
		c.Get(testCluster, "useraccess", "", "acme-owner-at-acme-test") != nil {
		t.Fatalf("the delete changes %v; want the file of acme and of its owner's grant, the grant pruned", commits[1].Paths)
	}
}

// The delete takes only the owner grants of the Organization: not a grant of
// the access routes, nor the owner grant of an Organization whose slug begins
// with the same letters.
func TestDeleteOrganizationKeepsTheGrantsOfOthers(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	for _, slug := range []string{"acme", "acme-labs"} {
		if _, err := CreateOrganization(ctx, d, organization(slug), testUser, gitwrite.ViaAPI); err != nil {
			t.Fatal(err)
		}
	}
	// A grant of the access routes may name the Organization too: it is not an
	// owner grant and stays.
	reader := grant("acme-reader", "reader", "viewer")
	reader.SetLabels(map[string]string{"catalyst.openova.io/tier": "viewer", OrganizationLabel: "acme"})
	if _, err := CreateAccess(ctx, d, reader, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if _, err := DeleteOrganization(ctx, d, "acme", testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	commits := f.Commits()
	if last := commits[len(commits)-1]; !reflect.DeepEqual(last.Paths, []string{orgDir + "/acme.yaml", acmeOwnerGrant}) {
		t.Fatalf("the delete changes %v; want acme and its owner's grant alone", last.Paths)
	}
	for _, kept := range []string{OwnerGrants(organization("acme-labs"))[0].GetName(), "acme-reader"} {
		if scheduleFileAt(t, f, AccessPath(d.FQDN, kept)) == nil {
			t.Errorf("the file of %s is gone; want it kept", kept)
		}
	}
}

// The organization-controller's finalizers hold a deleted Organization while
// it is torn down: the delete is applied once the object is marked.
func TestDeleteOrganizationIsAppliedOnceTheObjectIsMarkedForDeletion(t *testing.T) {
	f, c, d := newTest(t)
	putOrgFile(t, f, organization("acme"))
	marked := organization("acme")
	now := metav1.Now()
	marked.SetDeletionTimestamp(&now)
	c.set(marked)
	f.off, d.SyncWait = true, 100*time.Millisecond
	out, err := DeleteOrganization(context.Background(), d, "acme", testUser, gitwrite.ViaAPI)
	if err != nil || !out.Applied || out.State != "" {
		t.Fatalf("outcome %+v, err %v; want applied while the object is marked for deletion", out, err)
	}
	unmarked := organization("beta")
	putOrgFile(t, f, unmarked)
	c.set(unmarked)
	out, err = DeleteOrganization(context.Background(), d, "beta", testUser, gitwrite.ViaAPI)
	if err != nil || out.Applied || out.State != StateCommitted {
		t.Fatalf("outcome %+v, err %v; want committed and not applied while the object is not marked", out, err)
	}
}

// A live Organization without a file (one the storefront created after the
// adoption) is adopted first, so that Flux holds it, and then deleted.
func TestDeleteOrganizationAdoptsALiveOrganizationWithoutAFileFirst(t *testing.T) {
	f, c, d := newTest(t)
	c.set(organization("acme"))
	out, err := DeleteOrganization(context.Background(), d, "acme", testUser, gitwrite.ViaAPI)
	if err != nil || !out.Applied {
		t.Fatalf("outcome %+v, err %v; want applied", out, err)
	}
	commits := f.Commits()
	if len(commits) != 2 || !strings.HasPrefix(commits[0].Message, "Adopt existing Organizations\n") ||
		!strings.HasPrefix(commits[1].Message, "Delete Organization acme\n") || !reflect.DeepEqual(commits[1].Paths, []string{orgDir + "/acme.yaml"}) {
		t.Fatalf("commits %+v; want the adoption, then the delete of the same file", commits)
	}
	// Not applied within the sync wait: the delete is not committed.
	f2, c2, d2 := newTest(t)
	c2.set(organization("beta"))
	f2.off = true
	d2.SyncWait = 50 * time.Millisecond
	if _, err := DeleteOrganization(context.Background(), d2, "beta", testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotReady) {
		t.Fatalf("an adoption not applied: %v; want ErrNotReady", err)
	}
	if commits := f2.Commits(); len(commits) != 1 || !strings.HasPrefix(commits[0].Message, "Adopt existing Organizations\n") {
		t.Fatalf("commits %+v; want the adoption only", commits)
	}
}

func TestAdoptOrganizationsCommitsTheMissingFilesOnce(t *testing.T) {
	f, _, d := newTest(t)
	acme := organization("acme")
	acme.SetFinalizers([]string{"orgs.openova.io/tenant-networking"})
	acme.SetAnnotations(map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "{}", "note": "kept"})
	acme.Object["status"] = map[string]interface{}{"phase": "Ready"}
	acme.SetUID("uid-acme")
	acme.SetResourceVersion("7")
	withFile := organization("beta")
	putOrgFile(t, f, withFile)
	platform := organization("sov")
	platform.SetLabels(map[string]string{PlatformScopeLabel: "platform"})
	leaving := organization("gone")
	now := metav1.Now()
	leaving.SetDeletionTimestamp(&now)
	live := []*unstructured.Unstructured{acme, withFile, platform, leaving, nil}
	adopted, err := AdoptOrganizations(context.Background(), d, live)
	if err != nil || !reflect.DeepEqual(adopted, []string{"acme"}) {
		t.Fatalf("adopted %v, err %v; want acme only", adopted, err)
	}
	commits := f.Commits()
	if len(commits) != 1 || !strings.HasPrefix(commits[0].Message, "Adopt existing Organizations\n") ||
		!strings.Contains(commits[0].Message, "Requested-Via: controller") || !reflect.DeepEqual(commits[0].Paths, []string{orgDir + "/acme.yaml"}) {
		t.Fatalf("commits %+v; want one adoption commit of acme", commits)
	}
	file, _ := orgFileOf(t, f, "acme")
	if _, ok := file.Object["status"]; ok || len(file.GetFinalizers()) != 0 || file.GetUID() != "" || file.GetResourceVersion() != "" {
		t.Fatalf("the adopted file holds what runs, not status, finalizers or identity: %v", file.Object)
	}
	ann := file.GetAnnotations()
	if _, ok := ann["kubectl.kubernetes.io/last-applied-configuration"]; ok || ann["note"] != "kept" || ann[ChangeIDAnnotation] == "" ||
		file.GetLabels()[ManagedByLabel] != ManagedByValue || !reflect.DeepEqual(file.Object["spec"], acme.Object["spec"]) {
		t.Fatalf("the adopted file: %v; want the live spec, its annotations and the label of Flux", file.Object)
	}
	again, err := AdoptOrganizations(context.Background(), d, live)
	if err != nil || len(again) != 0 || len(f.Commits()) != 1 {
		t.Fatalf("a second adoption: %v, %v, %d commits; want nothing", again, err, len(f.Commits()))
	}
}

func TestOrganizationsReadyAnswersTheStateOfTheRoutes(t *testing.T) {
	_, _, d := newTest(t)
	cases := []struct {
		name string
		deps func(context.Context) (Deps, error)
		code string
	}{
		{"no dependencies", nil, "intent-not-configured"},
		{"not adopted", func(context.Context) (Deps, error) { return Deps{}, ErrOrganizationsNotReady }, "intent-not-ready"},
		{"no informer cache", func(context.Context) (Deps, error) { return Deps{}, errors.New("the cache is not started") }, "intent-not-configured"},
		{"no commit library", func(context.Context) (Deps, error) { return Deps{Cache: d.Cache}, nil }, "intent-not-configured"},
	}
	for _, tc := range cases {
		_, err := OrganizationsReady(context.Background(), tc.deps)
		if status, body := Refusal(err); status != http.StatusServiceUnavailable || body["error"] != tc.code {
			t.Errorf("%s: %d %v; want 503 %s", tc.name, status, body, tc.code)
		}
	}
	got, err := OrganizationsReady(context.Background(), func(context.Context) (Deps, error) { return d, nil })
	if err != nil || got.Git != d.Git || got.FQDN != d.FQDN {
		t.Fatalf("adopted: %+v, %v; want the dependencies", got, err)
	}
}

// A slug that names the Sovereign, or a host of the platform, commits nothing;
// one whose Organization has its file already is a conflict as every other.
func TestCreateOrganizationRefusesANameOfThePlatform(t *testing.T) {
	for slug, parent := range map[string]string{"example": "other.invalid", "registry": "other.invalid", "east": "invalid"} {
		f, _, d := newTest(t)
		if slug == "east" {
			d.FQDN = "north.east.invalid"
		}
		obj := organization(slug)
		_ = unstructured.SetNestedField(obj.Object, parent, "spec", "tenantPublic", "parentDomain")
		_, err := CreateOrganization(context.Background(), d, obj, testUser, gitwrite.ViaAPI)
		var schema *SchemaError
		if !errors.As(err, &schema) || !strings.Contains(err.Error(), "spec.slug") {
			t.Fatalf("%s: err %v; want a refusal of spec.slug", slug, err)
		}
		if n := len(f.Commits()); n != 0 {
			t.Fatalf("%s: %d commits; want none", slug, n)
		}
	}
	f, _, d := newTest(t)
	putOrgFile(t, f, organization("registry"))
	_, err := CreateOrganization(context.Background(), d, organization("registry"), testUser, gitwrite.ViaAPI)
	var conflict *gitwrite.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("an Organization that has its file: err %v; want a conflict", err)
	}
}

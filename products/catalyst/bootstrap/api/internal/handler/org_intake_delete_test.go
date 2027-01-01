// org_intake_delete_test.go — CTL-207: the provisioning service removes what
// a deleted tenant owns through DELETE /api/v1/internal/organizations/{id}.
// SVC-666: two Organizations in a row under one name, the second ordered by
// another person, through both doors: the second starts empty.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// deleteOrg asks for the deletion of Organization slug of tenant; an empty tenant is not sent.
func (f *intakeFixture) deleteOrg(t *testing.T, slug, tenant, auth string) (int, map[string]any) {
	t.Helper()
	r := chi.NewRouter()
	r.Delete("/api/v1/internal/organizations/{id}", f.rt.HandleDelete)
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/internal/organizations/"+slug+tenantQuery(tenant), nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("the answer is not JSON: %q", rec.Body.String())
	}
	return rec.Code, out
}

// applicationFiles are the Application files of Organization org.
func applicationFiles(t *testing.T, sim *fluxSim, org string) []string {
	t.Helper()
	es, err := sim.List(context.Background(), gitwrite.OrgIntent(org), intent.TenantRepo(org), intent.ApplicationsDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range es {
		if strings.HasSuffix(e.Path, ".yaml") {
			out = append(out, e.Path)
		}
	}
	return out
}

// tenantQuery is the query that names the Organization's tenant; empty for none.
func tenantQuery(tenant string) string {
	if tenant == "" {
		return ""
	}
	return "?tenant=" + url.QueryEscape(tenant)
}

// TestInternalOrgDelete — without the provisioning service's token 401 and
// nothing committed; an Organization that does not exist 200 "absent" and
// nothing committed; one another record made 409 and nothing committed; an
// ordered Organization goes with its file, and while its
// controller holds it the answer is 503 "organization-removing", which the
// provisioning service repeats, then 200.
func TestInternalOrgDelete(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the order: %d %v", code, ans)
	}
	n := f.orgCommits()
	if code, ans := f.deleteOrg(t, "zeta", "tenant-zeta", ""); code != http.StatusUnauthorized || f.orgCommits() != n {
		t.Fatalf("no token: %d %v, %d commits; want 401 and none", code, ans, f.orgCommits()-n)
	}
	// SVC-666: a delete that names no tenant could remove a later Organization of the name.
	if code, ans := f.deleteOrg(t, "zeta", "", provisioningBearer); code != http.StatusUnprocessableEntity || ans["error"] != "tenant-required" || f.orgCommits() != n {
		t.Fatalf("no tenant: %d %v, %d commits; want 422 tenant-required and none", code, ans, f.orgCommits()-n)
	}
	if code, ans := f.deleteOrg(t, "nobody", "tenant-nobody", provisioningBearer); code != http.StatusOK || ans["status"] != "absent" || f.orgCommits() != n {
		t.Fatalf("an Organization that does not exist: %d %v, %d commits; want 200 absent and none", code, ans, f.orgCommits()-n)
	}
	if code, ans := f.deleteOrg(t, "zeta", "tenant-before", provisioningBearer); code != http.StatusConflict || ans["error"] != "organization-of-another-record" || f.orgCommits() != n {
		t.Fatalf("the Organization of another record: %d %v, %d commits; want 409 organization-of-another-record and none", code, ans, f.orgCommits()-n)
	}
	f.org.hold = true
	code, ans := f.deleteOrg(t, "zeta", "tenant-zeta", provisioningBearer)
	if detail, _ := ans["detail"].(string); code != http.StatusServiceUnavailable || ans["error"] != binding.OrganizationRemoving ||
		!strings.Contains(detail, "the Organization itself") || f.orgCommits() != n+1 {
		t.Fatalf("while its controller holds it: %d %v, %d commits; want 503 organization-removing and one", code, ans, f.orgCommits()-n)
	}
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-2", "m")), false); code != http.StatusConflict || ans["error"] != binding.OrganizationRemoving {
		t.Fatalf("an order of the name meanwhile: %d %v; want 409 organization-removing", code, ans)
	}
	if err := f.dyn.Resource(organizationGVR()).Delete(context.Background(), "zeta", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if code, ans := f.deleteOrg(t, "zeta", "tenant-zeta", provisioningBearer); code != http.StatusOK || f.orgCommits() != n+1 {
		t.Fatalf("the same delete again: %d %v, %d commits; want 200 and no further one", code, ans, f.orgCommits()-n)
	}
}

// TestInternalOrgDelete_TheNextOrderOfTheNameStartsEmpty — the storefront's routes, order, delete, order, with
// another person, tenant and order the second time: the removal takes the first Organization's sections and
// Application files, and the second has its own initial Applications and nothing else.
func TestInternalOrgDelete_TheNextOrderOfTheNameStartsEmpty(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	first := order("zeta", "order-1", "m")
	first["ownerEmail"] = "ada@first.example"
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, first), false); code != http.StatusCreated {
		t.Fatalf("the first order: %d %v", code, ans)
	}
	firstID := intent.OrganizationID(f.org.orgFile(t, "zeta"))
	seedOrgSection(t, f.org, "zeta") // its Application site is bound to the shared instance
	if n := orgSectionIn(t, f.org, "zeta"); n != len(orgRegions) {
		t.Fatalf("%d of %d regions hold the fixture's section", n, len(orgRegions))
	}
	if code, ans := f.deleteOrg(t, "zeta", "tenant-zeta", provisioningBearer); code != http.StatusOK || ans["status"] != "removed" {
		t.Fatalf("the delete: %d %v; want 200 removed", code, ans)
	}
	if n := orgSectionIn(t, f.org, "zeta"); n != 0 {
		t.Errorf("after the delete %d of %d regions hold a shared section of zeta", n, len(orgRegions))
	}
	if files := applicationFiles(t, f.app, "zeta"); len(files) != 0 {
		t.Errorf("after the delete the repository of zeta holds %v", files)
	}

	second := order("zeta", "order-2", "m")
	second["ownerEmail"], second["tenantID"] = "bob@second.example", "tenant-second"
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, second), false); code != http.StatusCreated {
		t.Fatalf("the second order: %d %v; want 201", code, ans)
	}
	if files := applicationFiles(t, f.app, "zeta"); len(files) != len(initialNames) {
		t.Errorf("the second Organization applies %v; want its initial Applications alone", files)
	}
	for _, n := range initialNames {
		raw, _ := json.Marshal(f.app.fileOf(t, "zeta", n).Object)
		if strings.Contains(string(raw), "ada@first.example") {
			t.Errorf("the second Organization's %s names the first one's owner", n)
		}
	}
	if n := orgSectionIn(t, f.org, "zeta"); n != 0 {
		t.Errorf("the second Organization ordered nothing shared and has a section in %d regions", n)
	}
	if id := intent.OrganizationID(f.org.orgFile(t, "zeta")); firstID == "" || id == "" || id == firstID {
		t.Errorf("the identities of the two Organizations are %q and %q; want two", firstID, id)
	}
}

// TestInternalOrgApplications_AnUninstallTakesTheSharedSection — the storefront's uninstall of one Application takes
// its section of the shared instance with it; sent again after it was held up, it goes on.
func TestInternalOrgApplications_AnUninstallTakesTheSharedSection(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the order: %d %v", code, ans)
	}
	const app = "wordpress-tenant"
	o := f.app.fileOf(t, "zeta", app)
	if err := unstructured.SetNestedMap(o.Object, sharedBindingOf("zeta", app), "spec", "parameters", "bindings", "objects"); err != nil {
		t.Fatal(err)
	}
	b, err := intent.Serialize(o)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	f.app.Put(intent.TenantRepo("zeta"), intent.ApplicationPath(app), b)
	d, err := f.h.appIntent(ctx, "zeta")
	if err != nil {
		t.Fatal(err)
	}
	f.app.Put(intent.OfferRepo, intent.OrganizationPath(d.FQDN, "zeta"), []byte("kind: Organization\nmetadata:\n  name: zeta\n"))
	f.app.Put(compliance.FleetRepo, "clusters/"+d.FQDN+"/regions/r1/orgs/zeta.yaml", []byte("kind: Organization\n"))
	section := func() string {
		raw, _, err := f.app.Read(ctx, gitwrite.RegionPlatform(d.FQDN, []string{"object-bucket"}, []string{"r1"}), compliance.FleetRepo,
			"clusters/"+d.FQDN+"/regions/r1/platform/object-bucket/"+binding.ContextsFile)
		if err != nil {
			return ""
		}
		return string(raw)
	}
	if ref := binding.Rebuild(ctx, d, nil, "zeta", false, gitwrite.Identity{}); ref != nil {
		t.Fatal(ref)
	}
	if !strings.Contains(section(), app) {
		t.Fatalf("the fixture has no section of %s: %q", app, section())
	}
	if code, ans := f.day2(t, http.MethodDelete, "zeta", "wordpress", provisioningBearer, nil); code != http.StatusAccepted {
		t.Fatalf("the uninstall: %d %v; want 202", code, ans)
	}
	if strings.Contains(section(), app) {
		t.Fatalf("the shared instance still serves the uninstalled Application: %s", section())
	}
}

// sharedBindingOf is the binding objects of Application name of Organization org, bound to the shared bp-object-bucket.
func sharedBindingOf(org, name string) map[string]interface{} {
	path := "mounted/data/" + org + "/shared/binding-objects/e1"
	return map[string]interface{}{"capability": "object-storage", "implementation": "bp-object-bucket", "path": path,
		"context": map[string]interface{}{"name": name, "capability": "object-storage", "contract": "v1", "alias": "objects",
			"binding": map[string]interface{}{"path": path}, "consumer": map[string]interface{}{"namespace": org}}}
}

// objectSection is the shared document of object-bucket in the first region; "" when there is none.
func objectSection(t *testing.T, sim *fluxSim) string {
	t.Helper()
	raw, _, err := sim.Read(context.Background(), gitwrite.RegionPlatform(sharedSimFQDN, []string{"object-bucket"}, sharedSimRegions),
		compliance.FleetRepo, fleetFile(sharedSimRegions[0], "object-bucket", binding.ContextsFile))
	if err != nil {
		return ""
	}
	return string(raw)
}

// initialPass runs the pass of the initial Applications of Organization acme, ordered by email.
func initialPass(t *testing.T, h *Handler, email string) {
	t.Helper()
	h.orgTenantDeps.GitOps = DefaultOrganizationGitOpsWriter{}
	rec := store.OrganizationProvisionRecord{OrganizationID: "t-" + email, Subdomain: "acme", ParentDomain: "omani.homes",
		DomainMode: store.OrganizationDomainFreeSubdomain, AdminEmail: email, OTECHFQDN: "t01.omani.works", PlanSlug: "s"}
	if _, err := h.InstallInitialApplications(context.Background(), rec, func(string) ([]string, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
}

// putIdentified writes the record of Organization acme with the identity id.
func putIdentified(sim *fluxSim, id string) {
	sim.Put(intent.OfferRepo, intent.OrganizationPath(sharedSimFQDN, "acme"),
		[]byte("kind: Organization\nmetadata:\n  name: acme\n  annotations:\n    "+intent.OrganizationIDAnnotation+": "+id+"\n"))
}

// TestDeleteOrganization_TheNextOrganizationOfTheNameStartsEmpty — the console's door: the removal of acme takes its
// Application on a shared bucket along; an Organization acme of another person has none of it. Its files that come
// back from the first one's days (a restored repository) are not served to it either.
func TestDeleteOrganization_TheNextOrganizationOfTheNameStartsEmpty(t *testing.T) {
	h, sim, post, _ := newSharedTestHandler(t)
	putIdentified(sim, "first")
	if rec := post(sharedObjects); rec.Code != http.StatusCreated {
		t.Fatalf("the add: %d %s", rec.Code, rec.Body.String())
	}
	old, _, err := sim.Read(context.Background(), gitwrite.OrgIntent("acme"), intent.TenantRepo("acme"), intent.ApplicationPath("wiki"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	d, err := sim.deps(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	d.Cache = orgGone{d.Cache} // the sim's cache knows no Organization
	if _, err := binding.RemoveOrganization(ctx, d, h.endpointDeps.CapabilityIndex, binding.Removal{Org: "acme",
		Author: gitwrite.Identity{Name: "Ada", Email: "ada@first.example"}, Via: gitwrite.ViaAPI}); err != nil {
		t.Fatal(err)
	}
	if files := applicationFiles(t, sim, "acme"); len(files) != 0 {
		t.Errorf("the removal keeps %v in the repository of acme", files)
	}
	if s := objectSection(t, sim); strings.Contains(s, "wiki") {
		t.Fatalf("the removal keeps the section: %s", s)
	}

	putIdentified(sim, "second")
	initialPass(t, h, "bob@second.example")
	if files := applicationFiles(t, sim, "acme"); len(files) != 0 {
		t.Errorf("the second Organization applies %v; it ordered nothing", files)
	}
	sim.Put(intent.TenantRepo("acme"), intent.ApplicationPath("wiki"), old)
	initialPass(t, h, "bob@second.example")
	if s := objectSection(t, sim); strings.Contains(s, "wiki") {
		t.Errorf("the second Organization is served a Context of the first: %s", s)
	}
}

// orgGone is a cache in which no Organization is live.
type orgGone struct{ intent.ObjectCache }

func (c orgGone) Get(id, kind, ns, name string) *unstructured.Unstructured {
	if kind == "organization" {
		return nil
	}
	return c.ObjectCache.Get(id, kind, ns, name)
}

// TestInstallInitialApplications_AnUninstalledApplicationStaysAway — the pass brings back no section of an
// Application that was uninstalled.
func TestInstallInitialApplications_AnUninstalledApplicationStaysAway(t *testing.T) {
	h, sim, post, _ := newSharedTestHandler(t)
	if rec := post(sharedObjects); rec.Code != http.StatusCreated {
		t.Fatalf("the add: %d %s", rec.Code, rec.Body.String())
	}
	if _, _, ref, err := binding.DeleteApplication(context.Background(), h.appIntent, h.endpointDeps.CapabilityIndex,
		getApp(t, h, "wiki"), "wiki", gitwrite.Identity{Name: "Ada", Email: "ada@first.example"}); ref != nil || err != nil {
		t.Fatal(ref, err)
	}
	initialPass(t, h, "ada@first.example")
	if s := objectSection(t, sim); strings.Contains(s, "wiki") {
		t.Fatalf("the pass brought back the section of an uninstalled Application: %s", s)
	}
}

// TestInstallInitialApplications_OnlyTheOrganizationsOwnContexts — files in acme's repository whose Contexts name
// another Organization, one whose name begins with acme, or a path outside acme's are not served; its own is.
func TestInstallInitialApplications_OnlyTheOrganizationsOwnContexts(t *testing.T) {
	h, sim, _, _ := newSharedTestHandler(t)
	putOrg(sim, "acme-co")
	put := func(name, ns, path string) {
		b := sharedBindingOf(ns, name)
		b["path"] = path
		b["context"].(map[string]interface{})["binding"] = map[string]interface{}{"path": path}
		raw, err := json.Marshal(map[string]interface{}{"apiVersion": "apps.openova.io/v1", "kind": "Application",
			"metadata": map[string]interface{}{"name": name, "namespace": ns},
			"spec":     map[string]interface{}{"parameters": map[string]interface{}{"bindings": map[string]interface{}{"objects": b}}}})
		if err != nil {
			t.Fatal(err)
		}
		sim.Put(intent.TenantRepo("acme"), intent.ApplicationPath(name), raw)
	}
	put("p-other", "bravo", "mounted/data/bravo/shared/binding-objects/e1")
	put("p-prefix", "acme-co", "mounted/data/acme-co/shared/binding-objects/e1")
	put("p-dots", "acme", "mounted/data/acme/../bravo/shared/binding-objects/e1")
	put("p-path", "acme", "mounted/data/bravo/shared/binding-objects/e1")
	put("p-own", "acme", "mounted/data/acme/shared/binding-objects/e7")
	initialPass(t, h, "bob@second.example")
	s := objectSection(t, sim)
	for _, bad := range []string{"p-other", "p-prefix", "p-dots", "p-path", "bravo", "acme-co"} {
		if strings.Contains(s, bad) {
			t.Errorf("the section holds %s: %s", bad, s)
		}
	}
	if !strings.Contains(s, "p-own") {
		t.Errorf("the Organization's own Context is missing: %s", s)
	}
}

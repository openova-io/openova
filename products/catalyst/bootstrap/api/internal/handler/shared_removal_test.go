package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// sectionNamesWiki reports whether some region's document of module still names Application wiki.
func sectionNamesWiki(t *testing.T, sim *fluxSim, module string) bool {
	t.Helper()
	for _, r := range sharedSimRegions {
		raw, _, err := sim.Read(context.Background(), gitwrite.RegionPlatform(sharedSimFQDN, []string{module}, sharedSimRegions),
			compliance.FleetRepo, fleetFile(r, module, binding.ContextsFile))
		if errors.Is(err, gitwrite.ErrNotFound) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "wiki") {
			return true
		}
	}
	return false
}

// TestApplicationDelete_TheSectionGoesBeforeTheRecord — the delete route removes the Application's shared section
// first: a failed fleet commit answers 503 shared-section-not-written and removes nothing (section and file stay);
// the repeated delete removes the section and then the file.
func TestApplicationDelete_TheSectionGoesBeforeTheRecord(t *testing.T) {
	h, sim, post, _ := newSharedTestHandler(t)
	if rec := post(`[{"capability":"object-storage","alias":"objects"}]`); rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	if !sectionInPlace(t, sim, "object-bucket") {
		t.Fatal("the fixture's section of wiki is not in place")
	}
	h.dynamicFactory = func(string) (dynamic.Interface, error) { return h.endpointDeps.DynamicClient() }
	path := "/api/v1/sovereigns/" + installUserAccessDeployment(t, h, "dep-shared").ID + "/applications/wiki?namespace=acme"

	h.SetApplicationIntent(func(ctx context.Context, org string) (intent.Deps, error) {
		d, err := sim.deps(ctx, org)
		d.Git = failingFleetSim{sim}
		return d, err
	})
	rec := intentRequest(h, http.MethodDelete, path, nil, nil)
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "shared-section-not-written" {
		t.Fatalf("delete with a failing fleet commit: %d %s; want 503 shared-section-not-written", rec.Code, rec.Body.String())
	}
	if !sectionInPlace(t, sim, "object-bucket") {
		t.Fatal("a failed removal changed the section")
	}
	if _, _, err := sim.Read(context.Background(), gitwrite.OrgIntent("acme"), intent.TenantRepo("acme"), intent.ApplicationPath("wiki")); err != nil {
		t.Fatalf("a failed removal removed the file of wiki: %v", err)
	}

	h.SetApplicationIntent(sim.deps)
	rec = intentRequest(h, http.MethodDelete, path, nil, nil)
	if rec.Code != http.StatusOK && rec.Code != http.StatusAccepted {
		t.Fatalf("delete: %d %s; want 200 or 202", rec.Code, rec.Body.String())
	}
	if sectionNamesWiki(t, sim, "object-bucket") {
		t.Fatal("the shared document still names wiki after its removal")
	}
	if _, _, err := sim.Read(context.Background(), gitwrite.OrgIntent("acme"), intent.TenantRepo("acme"), intent.ApplicationPath("wiki")); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("the file of wiki is still there: %v", err)
	}
}

// orgRegions are the regions of the Organization routes' Sovereign in the tests of a section's removal.
var orgRegions = []string{"r1", "r2"}

// seedOrgSection writes a folder per region of orgRegions and projects into the document of object-bucket in each
// the section of Organization org: its Application site bound to the shared instance.
func seedOrgSection(t *testing.T, sim *orgFluxSim, org string) {
	t.Helper()
	for _, r := range orgRegions {
		sim.Put(compliance.FleetRepo, "clusters/"+orgSimFQDN+"/regions/"+r+"/orgs/"+org+".yaml", []byte("kind: Organization\n"))
	}
	if err := projectOrgSection(sim.Writer, org); err != nil {
		t.Fatal(err)
	}
}

// projectOrgSection projects into the document of object-bucket in each region the section of Organization org.
func projectOrgSection(w gitwrite.Writer, org string) error {
	path := "mounted/data/" + org + "/shared/binding-objects/e1"
	c := map[string]interface{}{"name": "site", "capability": "object-storage", "contract": "v1", "alias": "objects",
		"binding": map[string]interface{}{"path": path}, "consumer": map[string]interface{}{"namespace": org}}
	app := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"metadata": map[string]interface{}{"name": "site", "namespace": org},
		"spec": map[string]interface{}{"parameters": map[string]interface{}{"bindings": map[string]interface{}{
			"objects": map[string]interface{}{"capability": "object-storage", "implementation": "bp-object-bucket", "path": path, "context": c},
		}}},
	}}
	placement := capability.Placement{Blueprint: "bp-object-bucket", Namespace: "seaweedfs", SharedInstance: "bp-object-bucket", Module: "object-bucket"}
	_, err := binding.Project(context.Background(), w, orgSimFQDN, org, []capability.Placement{placement}, nil,
		binding.Fixed([]*unstructured.Unstructured{app}), gitwrite.Identity{Name: "Ada", Email: "ada@" + org + ".omani.homes"})
	return err
}

// orgSectionIn counts the regions whose document of object-bucket holds a Context of Organization org.
func orgSectionIn(t *testing.T, sim *orgFluxSim, org string) int {
	t.Helper()
	n := 0
	for _, r := range orgRegions {
		raw, _, err := sim.Read(context.Background(), gitwrite.RegionPlatform(orgSimFQDN, []string{"object-bucket"}, orgRegions),
			compliance.FleetRepo, "clusters/"+orgSimFQDN+"/regions/"+r+"/platform/object-bucket/"+binding.ContextsFile)
		if errors.Is(err, gitwrite.ErrNotFound) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "mounted/data/"+org+"/") {
			n++
		}
	}
	return n
}

// sectionsSim is orgFluxSim whose commits of a shared module's document go to Git alone (they hold no Organization
// to apply) or, with fail, fail.
type sectionsSim struct {
	*orgFluxSim
	fail bool
}

func (f sectionsSim) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	for _, fc := range c.Files {
		if strings.Contains(fc.Path, "/platform/") {
			if f.fail {
				return gitwrite.Result{}, errors.New("gitea answered 503")
			}
			return f.Writer.Commit(ctx, c)
		}
	}
	return f.orgFluxSim.Commit(ctx, c)
}

// useSections routes the Organization routes' commits through sectionsSim; fail makes a section's commit fail.
func useSections(h *Handler, sim *orgFluxSim, fail bool) {
	h.SetOrganizationIntent(func(ctx context.Context) (intent.Deps, error) {
		d, err := sim.deps(ctx)
		d.Git = sectionsSim{sim, fail}
		return d, err
	})
}

// orgStays fails t unless Organization slug keeps its sections in every region, its file and its Organization.
func orgStays(t *testing.T, sim *orgFluxSim, dyn dynamic.Interface, slug string) {
	t.Helper()
	if n := orgSectionIn(t, sim, slug); n != len(orgRegions) {
		t.Fatalf("%d of %d regions hold the section of %s", n, len(orgRegions), slug)
	}
	if sim.orgFile(t, slug) == nil {
		t.Fatalf("the file of %s is gone", slug)
	}
	if _, err := dyn.Resource(organizationGVR()).Get(context.Background(), slug, metav1.GetOptions{}); err != nil {
		t.Fatalf("the Organization %s is gone: %v", slug, err)
	}
}

// lastRebuildFails is orgFluxSim for an Organization delete whose last rebuild fails: the commits of a shared
// module's document pass until the Organization's file is removed; at that removal an interleaved add has written
// the Organization's section again (between the section's removal and the record's); every later commit of a shared
// document fails.
type lastRebuildFails struct {
	*orgFluxSim
	org  string
	gone *bool
	err  *error
}

func (f lastRebuildFails) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	for _, fc := range c.Files {
		switch {
		case strings.Contains(fc.Path, "/platform/") && *f.gone:
			return gitwrite.Result{}, errors.New("gitea answered 503")
		case strings.Contains(fc.Path, "/platform/"):
			return f.Writer.Commit(ctx, c)
		case fc.Op == gitwrite.OpDelete && strings.HasSuffix(fc.Path, "/"+f.org+".yaml") && !*f.gone:
			*f.gone = true
			*f.err = projectOrgSection(f.Writer, f.org)
		}
	}
	return f.orgFluxSim.Commit(ctx, c)
}

// TestDeleteOrganization_TheSectionsGoBeforeTheOrganization — row R21 of the found file's table: the Organization
// delete route removes the Organization's sections from every region first, then the Organization, then rebuilds
// the sections from the repository as it then is; it ends with the end state: no region's document holds a section
// of the deleted Organization.
func TestDeleteOrganization_TheSectionsGoBeforeTheOrganization(t *testing.T) {
	testOrgSectionsGoFirst(t)
}

// TestDeleteOrganization_AnUnrecordedOrganizationsSectionsGoFirst — row R22: as R21 for an Organization known only
// by its Organization object.
func TestDeleteOrganization_AnUnrecordedOrganizationsSectionsGoFirst(t *testing.T) {
	testUnrecordedOrgSectionsGoFirst(t)
}

// TestDeleteOrganization_SharedRemoval — rows R23 and R24 of the found file's table: the last rebuild of an
// Organization delete fails, and the same delete again rebuilds. Every row ends with the end state: no region's
// document holds a section of the deleted Organization.
func TestDeleteOrganization_SharedRemoval(t *testing.T) {
	t.Run("R23_TheLastRebuildFails_TheSameDeleteAgainRebuilds", testOrgLastRebuildFails)
	t.Run("R24_AnUnrecordedOrganizationsLastRebuildFails_TheSameDeleteAgainRebuilds", func(t *testing.T) {
		testLastRebuildFails(t, false)
	})
}

// orgEnd is the end state of the Organization routes' Sovereign once Organization slug is deleted.
func orgEnd(t *testing.T, h *Handler, sim *orgFluxSim, slug string) {
	t.Helper()
	endState{git: sim, fqdn: orgSimFQDN, regions: orgRegions, idx: h.endpointDeps.CapabilityIndex}.
		holds(t, []string{slug}, map[string]bool{slug: true}, "")
}

// testOrgSectionsGoFirst — a failed removal answers 503 shared-section-not-written and removes nothing (sections,
// file, Organization and record stay); the repeated delete removes the sections and then the Organization.
func testOrgSectionsGoFirst(t *testing.T) {
	h, dyn, _, _ := newOrgDeleteCascadeHarness(t)
	rec := seedOrgRecordAndCR(t, h, dyn, "secprobe")
	sim := orgSim(t, h)
	seedOrgSection(t, sim, "secprobe")
	orgStays(t, sim, dyn, "secprobe")

	useSections(h, sim, true)
	w := deleteOrgViaHandler(t, h, rec.OrganizationID)
	if w.Code != http.StatusServiceUnavailable || errorCode(t, w) != "shared-section-not-written" {
		t.Fatalf("delete with a failing section commit: %d %s; want 503 shared-section-not-written", w.Code, w.Body.String())
	}
	orgStays(t, sim, dyn, "secprobe")
	if got, _ := h.orgTenantDeps.Store.Get(rec.OrganizationID); got.State == store.STSDeleted {
		t.Fatal("a failed removal marked the record deleted")
	}

	useSections(h, sim, false)
	w = deleteOrgViaHandler(t, h, rec.OrganizationID)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s; want 204", w.Code, w.Body.String())
	}
	if n := orgSectionIn(t, sim, "secprobe"); n != 0 || sim.orgFile(t, "secprobe") != nil {
		t.Fatalf("after the delete %d regions hold the section and the file is %v; want neither", n, sim.orgFile(t, "secprobe"))
	}
	if w = deleteOrgViaHandler(t, h, rec.OrganizationID); w.Code != http.StatusNoContent {
		t.Fatalf("the same delete again: %d %s; want 204", w.Code, w.Body.String())
	}
	orgEnd(t, h, sim, "secprobe")
}

// testUnrecordedOrgSectionsGoFirst — an Organization with no record (only its CR): the same order; a failed removal
// answers 503 shared-section-not-written and the Organization stays.
func testUnrecordedOrgSectionsGoFirst(t *testing.T) {
	h, dyn, _, _ := newOrgDeleteCascadeHarness(t)
	rec := store.OrganizationProvisionRecord{OrganizationID: "t-shopprobe", Subdomain: "shopprobe", State: store.STSDone}
	if err := ensureOrganizationCR(context.Background(), dyn, rec, orgSimFQDN); err != nil {
		t.Fatal(err)
	}
	sim := orgSim(t, h)
	seedOrgSection(t, sim, "shopprobe")
	orgStays(t, sim, dyn, "shopprobe")

	useSections(h, sim, true)
	w := deleteOrgViaHandler(t, h, rec.OrganizationID)
	if w.Code != http.StatusServiceUnavailable || errorCode(t, w) != "shared-section-not-written" {
		t.Fatalf("delete with a failing section commit: %d %s; want 503 shared-section-not-written", w.Code, w.Body.String())
	}
	orgStays(t, sim, dyn, "shopprobe")

	useSections(h, sim, false)
	if w = deleteOrgViaHandler(t, h, rec.OrganizationID); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s; want 204", w.Code, w.Body.String())
	}
	if n := orgSectionIn(t, sim, "shopprobe"); n != 0 {
		t.Fatalf("%d regions hold the section after the delete", n)
	}
	if _, err := dyn.Resource(organizationGVR()).Get(context.Background(), "shopprobe", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the Organization was not removed: %v", err)
	}
	// Nothing is left to find: no record, no Organization, no section.
	if w = deleteOrgViaHandler(t, h, rec.OrganizationID); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), `"error":"org-tenant-not-found"`) {
		t.Fatalf("the same delete again: %d %s; want 404 org-tenant-not-found", w.Code, w.Body.String())
	}
	orgEnd(t, h, sim, "shopprobe")
}

// testOrgLastRebuildFails — the delete's last rebuild fails: 503 shared-section-not-written, the record is removed
// (the file is gone, the record is at deleted) and the interleaved section is still in place; the same delete sent
// again rebuilds the sections and answers 204.
func testOrgLastRebuildFails(t *testing.T) {
	testLastRebuildFails(t, true)
}

// testLastRebuildFails is R23 for a recorded Organization and R24 for one with no record (only its CR): there the
// failed rebuild leaves a record at deleted, so the same delete again takes the recorded path and rebuilds.
func testLastRebuildFails(t *testing.T, recorded bool) {
	h, dyn, _, _ := newOrgDeleteCascadeHarness(t)
	rec := store.OrganizationProvisionRecord{OrganizationID: "t-lastprobe", Subdomain: "lastprobe", State: store.STSDone}
	if recorded {
		rec = seedOrgRecordAndCR(t, h, dyn, "lastprobe")
	} else if err := ensureOrganizationCR(context.Background(), dyn, rec, orgSimFQDN); err != nil {
		t.Fatal(err)
	}
	sim := orgSim(t, h)
	seedOrgSection(t, sim, "lastprobe")
	orgStays(t, sim, dyn, "lastprobe")

	var gone bool
	var seedErr error
	h.SetOrganizationIntent(func(ctx context.Context) (intent.Deps, error) {
		d, err := sim.deps(ctx)
		d.Git = lastRebuildFails{orgFluxSim: sim, org: "lastprobe", gone: &gone, err: &seedErr}
		return d, err
	})
	w := deleteOrgViaHandler(t, h, rec.OrganizationID)
	if seedErr != nil {
		t.Fatal(seedErr)
	}
	if w.Code != http.StatusServiceUnavailable || errorCode(t, w) != "shared-section-not-written" {
		t.Fatalf("delete whose last rebuild fails: %d %s; want 503 shared-section-not-written", w.Code, w.Body.String())
	}
	if got, _ := h.orgTenantDeps.Store.Get(rec.OrganizationID); got.State != store.STSDeleted || sim.orgFile(t, "lastprobe") != nil {
		t.Fatalf("after the failed rebuild the record is at %q and the file is %v; want deleted and no file", got.State, sim.orgFile(t, "lastprobe"))
	}
	if n := orgSectionIn(t, sim, "lastprobe"); n != len(orgRegions) {
		t.Fatalf("%d of %d regions hold the interleaved section: the interleaving did not happen", n, len(orgRegions))
	}

	useSections(h, sim, false)
	if w = deleteOrgViaHandler(t, h, rec.OrganizationID); w.Code != http.StatusNoContent {
		t.Fatalf("the same delete again: %d %s; want 204", w.Code, w.Body.String())
	}
	if n := orgSectionIn(t, sim, "lastprobe"); n != 0 {
		t.Fatalf("%d regions hold the section after the same delete again", n)
	}
	orgEnd(t, h, sim, "lastprobe")
}

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/catalog"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// sharedTestIndex is backingTestIndex with the placements of the two implementations: bp-object-bucket has one
// shared Application per region in seaweedfs (slot 63 installs it), bp-object-bucket-managed one in
// catalyst-infra whose HelmRelease the route writes into its module.
var sharedTestIndex = strings.Replace(backingTestIndex, `"providers": []}]}`, `"providers": [], "implementations": [
  {"blueprint": "bp-object-bucket", "namespace": "seaweedfs", "sharedInstance": "bp-object-bucket", "module": "object-bucket"},
  {"blueprint": "bp-object-bucket-managed", "namespace": "catalyst-infra", "sharedInstance": "bp-object-bucket-managed",
   "module": "object-bucket-managed", "instanceInModule": true}]}]}`, 1)

// The Sovereign of fluxSim and the two region folders of its fleet repository.
const sharedSimFQDN = "omantel.omani.works"

var sharedSimRegions = []string{"r-a", "r-b"}

// newSharedTestHandler is newCapabilityTestHandler with the placements of sharedTestIndex and a fleet
// repository with two region folders.
func newSharedTestHandler(t *testing.T, seed ...runtime.Object) (*Handler, *fluxSim, func(string) *httptest.ResponseRecorder, func() []string) {
	t.Helper()
	h, post, apps := newCapabilityTestHandler(t, seed...)
	idx, err := capability.LoadIndex([]byte(sharedTestIndex))
	if err != nil {
		t.Fatal(err)
	}
	deps := h.endpointDeps
	deps.CapabilityIndex = idx
	h.SetEndpointPrecheckDeps(deps)
	d, err := h.appIntent(context.Background(), "acme")
	sim, _ := d.Git.(*fluxSim)
	if err != nil || sim == nil {
		t.Fatalf("the routes have no fluxSim: %v", err)
	}
	for _, r := range sharedSimRegions {
		sim.Put(compliance.FleetRepo, "clusters/"+sharedSimFQDN+"/regions/"+r+"/orgs/acme.yaml", []byte("kind: Organization\n"))
	}
	putOrg(sim, "acme")
	return h, sim, post, apps
}

// putOrg writes the record of Organization org into the offer repository, as the Organization's create does: the
// record by which a section write knows the Organization is alive.
func putOrg(sim *fluxSim, org string) {
	sim.Put(intent.OfferRepo, intent.OrganizationPath(sharedSimFQDN, org), []byte("kind: Organization\nmetadata:\n  name: "+org+"\n"))
}

// dropOrgFile deletes the record of Organization org from the offer repository, the step of the Organization's delete
// after which a section write finds it not alive.
func dropOrgFile(sim *fluxSim, org string) error {
	_, err := sim.Commit(context.Background(), gitwrite.Change{Scope: gitwrite.FleetIntent(sharedSimFQDN), Repo: intent.OfferRepo,
		Files:   []gitwrite.FileChange{{Path: intent.OrganizationPath(sharedSimFQDN, org), Op: gitwrite.OpDelete}},
		Summary: "delete Organization " + org, Author: gitwrite.Identity{Name: "Ada", Email: "ada@acme.omani.homes"},
		ChangeID: gitwrite.NewChangeID(), Via: "console"})
	return err
}

// fleetFile is the path of module's file in region's folder of the fleet repository.
func fleetFile(region, module, file string) string {
	return "clusters/" + sharedSimFQDN + "/regions/" + region + "/platform/" + module + "/" + file
}

// sectionInPlace reports whether the one shared binding of Application wiki has its Context in module's
// section of every region.
func sectionInPlace(t *testing.T, sim *fluxSim, module string) bool {
	t.Helper()
	bs := binding.SharedBindings([]*unstructured.Unstructured{sim.fileOf(t, "acme", "wiki")})
	if len(bs) != 1 {
		t.Fatalf("the file of wiki holds the shared bindings %+v; want one", bs)
	}
	ok, err := binding.InPlace(context.Background(), sim, sharedSimFQDN, "acme", module, bs[0])
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// fleetCommits are the commits of the fleet repository.
func fleetCommits(sim *fluxSim) []fake.Commit {
	var out []fake.Commit
	for _, c := range sim.Commits() {
		if c.Repo == compliance.FleetRepo {
			out = append(out, c)
		}
	}
	return out
}

// failingFleetSim is fluxSim whose commits to the fleet repository fail: the route's second commit.
type failingFleetSim struct{ *fluxSim }

func (f failingFleetSim) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if c.Repo == compliance.FleetRepo {
		return gitwrite.Result{}, errors.New("gitea answered 503")
	}
	return f.fluxSim.Commit(ctx, c)
}

// TestCreateInstance_SharedImplementationIsAContextInTheOrganizationsRepository — a binding of an implementation
// with one shared Application per region creates no Application: the consumer's binding holds its Context,
// the Organization's commit carries the epoch mark, the consumer has no dependsOn, and one commit of the fleet
// repository writes the Organization's section into every region's folder (no HelmRelease: slot 63 installs
// the self-hosted instance).
func TestCreateInstance_SharedImplementationIsAContextInTheOrganizationsRepository(t *testing.T) {
	_, sim, post, apps := newSharedTestHandler(t)
	if rec := post(`[{"capability":"object-storage","alias":"objects","context":{"retentionDays":30}}]`); rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if got := apps(); !reflect.DeepEqual(got, []string{"wiki"}) {
		t.Fatalf("Applications = %v, want only the consumer wiki", got)
	}
	file := sim.fileOf(t, "acme", "wiki")
	if deps, _, _ := unstructured.NestedSlice(file.Object, "spec", "dependsOn"); len(deps) != 0 {
		t.Fatalf("the consumer depends on %v; a consumer of a shared instance waits on its mount", deps)
	}
	b, _, _ := unstructured.NestedMap(file.Object, "spec", "parameters", "bindings", "objects")
	ctxEntry, _ := b["context"].(map[string]interface{})
	path := "mounted/data/acme/shared/binding-objects/e1"
	if b["implementation"] != "bp-object-bucket" || b["path"] != path || ctxEntry["retentionDays"] != int64(30) ||
		!reflect.DeepEqual(ctxEntry["binding"], map[string]interface{}{"path": path}) {
		t.Fatalf("binding objects = %#v; want the bp-object-bucket Context at %s", b, path)
	}
	marked := false
	for _, c := range sim.Commits() {
		marked = marked || (c.Repo.Owner == "acme" && slices.Contains(c.Paths, intent.ApplicationPath("wiki")) &&
			slices.Contains(c.Paths, intent.EpochsPath))
	}
	if !marked {
		t.Fatalf("no commit of acme's repository writes wiki with the mark %s: %+v", intent.EpochsPath, sim.Commits())
	}
	fc := fleetCommits(sim)
	if len(fc) != 1 {
		t.Fatalf("%d commits of the fleet repository; want one", len(fc))
	}
	for _, r := range sharedSimRegions {
		if !slices.Contains(fc[0].Paths, fleetFile(r, "object-bucket", binding.ContextsFile)) {
			t.Fatalf("the fleet commit writes %v; want the section of region %s", fc[0].Paths, r)
		}
	}
	for _, p := range fc[0].Paths {
		if strings.HasSuffix(p, binding.InstanceFile) {
			t.Fatalf("the fleet commit writes %s; slot 63 installs the self-hosted instance", p)
		}
	}
	if !sectionInPlace(t, sim, "object-bucket") {
		t.Fatal("the section is not in place after the route answered 201")
	}
}

// TestCreateInstance_SharedSectionAFailedSecondCommitHealsOnTheNextCall — the fleet repository refuses the
// second commit (row R10): the route answers 503 shared-section-not-written, the consumer's file is committed and its
// section is not in place; the next call of the route rebuilds the section from the Organization's repository
// and writes it, answering 201 with the body the first call answers (the same request again).
func TestCreateInstance_SharedSectionAFailedSecondCommitHealsOnTheNextCall(t *testing.T) {
	h, sim, post, apps := newSharedTestHandler(t)
	h.SetApplicationIntent(func(ctx context.Context, org string) (intent.Deps, error) {
		d, err := sim.deps(ctx, org)
		d.Git = failingFleetSim{sim}
		return d, err
	})
	backing := `[{"capability":"object-storage","alias":"objects"}]`
	rec := post(backing)
	if rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "shared-section-not-written" ||
		!strings.Contains(rec.Body.String(), "the next call of this route writes it") {
		t.Fatalf("got %d (body=%s); want 503 shared-section-not-written", rec.Code, rec.Body.String())
	}
	if got := apps(); !reflect.DeepEqual(got, []string{"wiki"}) {
		t.Fatalf("Applications = %v; want the committed consumer wiki", got)
	}
	if len(fleetCommits(sim)) != 0 || sectionInPlace(t, sim, "object-bucket") {
		t.Fatal("a failed fleet commit left a section")
	}
	h.SetApplicationIntent(sim.deps)
	rec = post(backing)
	if rec.Code != http.StatusCreated || !firstCallBody(rec, "wiki") {
		t.Fatalf("got %d (body=%s); want 201 with the first call's body for the same request again", rec.Code, rec.Body.String())
	}
	if !sectionInPlace(t, sim, "object-bucket") {
		t.Fatal("the next call did not write the section")
	}
	if rec = post(backing); rec.Code != http.StatusCreated || len(fleetCommits(sim)) != 1 {
		t.Fatalf("a third call: %d, %d fleet commits; want 201 and no commit for an unchanged section", rec.Code, len(fleetCommits(sim)))
	}
}

// TestCreateInstance_SharedSectionHealsOnARepeatedCallBeforeFluxApplies — the same failed second commit, with Flux
// not yet applying the consumer's file: the repeated call passes the admission gate (no live Application of the
// name), meets the committed file, rebuilds the section and answers 202, as the first call before Flux.
func TestCreateInstance_SharedSectionHealsOnARepeatedCallBeforeFluxApplies(t *testing.T) {
	h, sim, post, _ := newSharedTestHandler(t)
	sim.off = true
	sim.wait = time.Millisecond
	h.SetApplicationIntent(func(ctx context.Context, org string) (intent.Deps, error) {
		d, err := sim.deps(ctx, org)
		d.Git = failingFleetSim{sim}
		return d, err
	})
	backing := `[{"capability":"object-storage","alias":"objects"}]`
	if rec := post(backing); rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "shared-section-not-written" {
		t.Fatalf("got %d (body=%s); want 503 shared-section-not-written", rec.Code, rec.Body.String())
	}
	if sim.Get("", "application", "acme", "wiki") != nil || sectionInPlace(t, sim, "object-bucket") {
		t.Fatal("the fixture applied the consumer or wrote its section")
	}
	h.SetApplicationIntent(sim.deps)
	if rec := post(backing); rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"state":"committed"`) {
		t.Fatalf("got %d (body=%s); want 202 committed, as the first call answers before Flux applies", rec.Code, rec.Body.String())
	}
	if !sectionInPlace(t, sim, "object-bucket") {
		t.Fatal("the repeated call did not write the section")
	}
}

// TestCreateInstance_SharedImplementationIsNotRefusedAsBootstrapOwned — reuse of the declared shared instance,
// which the bootstrap-kit slot owns, binds the consumer through its Context and leaves the instance untouched.
func TestCreateInstance_SharedImplementationIsNotRefusedAsBootstrapOwned(t *testing.T) {
	slot := seedApp("uid-ob", "bp-object-bucket", "seaweedfs", "object-bucket")
	_ = unstructured.SetNestedField(slot.Object, true, "spec", "bootstrap")
	_ = unstructured.SetNestedMap(slot.Object, map[string]interface{}{"replicas": int64(1)}, "spec", "parameters")
	h, sim, post, apps := newSharedTestHandler(t, slot)
	rec := post(`[{"capability":"object-storage","alias":"objects","mode":"reuse","instance":"bp-object-bucket"}]`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	if got := apps(); !reflect.DeepEqual(got, []string{"bp-object-bucket", "wiki"}) {
		t.Fatalf("Applications = %v, want [bp-object-bucket wiki]", got)
	}
	client, err := h.dynamicClientOrFallback()
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.Resource(ApplicationGVR()).Namespace("seaweedfs").Get(context.Background(), "bp-object-bucket", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if params, _, _ := unstructured.NestedMap(got.Object, "spec", "parameters"); !reflect.DeepEqual(params, map[string]interface{}{"replicas": int64(1)}) {
		t.Fatalf("the shared instance's parameters = %#v; the route does not write it", params)
	}
	if !sectionInPlace(t, sim, "object-bucket") {
		t.Fatal("the section is not in place")
	}
}

// TestCreateInstance_SharedImplementationRefusesAnotherInstance — the implementation has one shared Application
// per region; a reuse that names another instance answers 409 backing-shared-instance and writes nothing.
func TestCreateInstance_SharedImplementationRefusesAnotherInstance(t *testing.T) {
	_, sim, post, apps := newSharedTestHandler(t, seedApp("uid-ob", "shared-objects", "acme", "object-bucket"))
	rec := post(`[{"capability":"object-storage","alias":"objects","mode":"reuse","instance":"shared-objects"}]`)
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "backing-shared-instance" {
		t.Fatalf("got %d (body=%s); want 409 backing-shared-instance", rec.Code, rec.Body.String())
	}
	if got := apps(); !reflect.DeepEqual(got, []string{"shared-objects"}) || len(sim.Commits()) != 0 {
		t.Fatalf("Applications = %v, %d commits; a refused request writes nothing", got, len(sim.Commits()))
	}
}

// TestCreateInstance_SharedContextTheChartRefusesIsNotCommitted — a Context the implementation's chart refuses
// (a retention above 255 days) answers 422 context-refused-by-chart with the chart's message before any
// commit, so it never reaches the section that holds the other Contexts.
func TestCreateInstance_SharedContextTheChartRefusesIsNotCommitted(t *testing.T) {
	_, sim, post, apps := newSharedTestHandler(t)
	rec := post(`[{"capability":"object-storage","alias":"objects","context":{"retentionDays":256}}]`)
	if rec.Code != http.StatusUnprocessableEntity || errorCode(t, rec) != "context-refused-by-chart" ||
		!strings.Contains(rec.Body.String(), "retentionDays 256 is more than 255") {
		t.Fatalf("got %d (body=%s); want 422 context-refused-by-chart with the chart's message", rec.Code, rec.Body.String())
	}
	if got := apps(); len(got) != 0 || len(sim.Commits()) != 0 {
		t.Fatalf("Applications = %v, %d commits; a refused request writes nothing", got, len(sim.Commits()))
	}
}

// TestInstallInitialApplications_AnOrganizationCreatedAgainHasItsSharedSections — the delete of an Organization
// removes its sections and keeps its repository, so its Applications come back with it from their files, each
// waiting for the binding of its section. The pass of the initial Applications writes the section again without
// an add by anyone; a fleet repository that refuses the commit is an error (the record is held, the next pass
// repeats it), and a pass over a section in place commits nothing.
func TestInstallInitialApplications_AnOrganizationCreatedAgainHasItsSharedSections(t *testing.T) {
	h, sim, post, _ := newSharedTestHandler(t)
	h.orgTenantDeps.GitOps = DefaultOrganizationGitOpsWriter{}
	if rec := post(sharedObjects); rec.Code != http.StatusCreated || !sectionInPlace(t, sim, "object-bucket") {
		t.Fatalf("the add of wiki: %d (body=%s)", rec.Code, rec.Body.String())
	}
	ctx := context.Background()
	d, err := sim.deps(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if ref := binding.RemoveSections(ctx, d, h.endpointDeps.CapabilityIndex, "acme", nil, gitwrite.Identity{Name: "Ada", Email: "ada@acme.omani.homes"}); ref != nil {
		t.Fatal(ref)
	}
	if err := dropOrgFile(sim, "acme"); err != nil {
		t.Fatal(err)
	}
	if n := regionsHolding(t, sim, "mounted/data/acme/"); n != 0 {
		t.Fatalf("%d regions still hold the section of the deleted Organization", n)
	}

	putOrg(sim, "acme") // created again under the same name
	rec := store.OrganizationProvisionRecord{OrganizationID: "t-acme", Subdomain: "acme", ParentDomain: "omani.homes",
		DomainMode: store.OrganizationDomainFreeSubdomain, AdminEmail: "a@acme.test", OTECHFQDN: "t01.omani.works", PlanSlug: "s"}
	pass := func() error {
		_, err := h.InstallInitialApplications(ctx, rec, func(string) ([]string, error) { return nil, nil })
		return err
	}
	h.SetApplicationIntent(func(ctx context.Context, org string) (intent.Deps, error) {
		d, err := sim.deps(ctx, org)
		d.Git = failingFleetSim{sim}
		return d, err
	})
	if err := pass(); err == nil || !strings.Contains(err.Error(), "shared-section-not-written") {
		t.Fatalf("a pass whose section commit failed answered %v; want shared-section-not-written", err)
	}
	h.SetApplicationIntent(sim.deps)
	if err := pass(); err != nil {
		t.Fatal(err)
	}
	if !sectionInPlace(t, sim, "object-bucket") {
		t.Fatal("wiki waits for a binding that no region is told to write")
	}
	n := len(fleetCommits(sim))
	if err := pass(); err != nil || len(fleetCommits(sim)) != n {
		t.Fatalf("a pass over a section in place: %v, %d new fleet commits; want none", err, len(fleetCommits(sim))-n)
	}
}

// limitOne makes the shared release of bp-object-bucket hold one Context at most and returns its placement.
func limitOne(t *testing.T, h *Handler) capability.Placement {
	t.Helper()
	full, err := capability.LoadIndex([]byte(strings.Replace(sharedTestIndex,
		`{"blueprint": "bp-object-bucket", "namespace": "seaweedfs", "sharedInstance": "bp-object-bucket", "module": "object-bucket"}`,
		`{"blueprint": "bp-object-bucket", "namespace": "seaweedfs", "sharedInstance": "bp-object-bucket", "module": "object-bucket",
   "contexts": {"epoch": "e[1-9][0-9]*", "list": "buckets", "namespaceValue": "seaweedfs.namespace", "maxContexts": 1, "maxReason": "the most this test's release holds"}}`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	deps := h.endpointDeps
	deps.CapabilityIndex = full
	h.SetEndpointPrecheckDeps(deps)
	p, ok := full.Placement("object-storage", "bp-object-bucket")
	if !ok || p.Contexts == nil || p.Contexts.MaxContexts != 1 {
		t.Fatalf("the test's placement %+v holds no maximum of one", p)
	}
	return p
}

// takePlace gives the Organization bravo a Context in the shared release, as an install does: the record of its
// Application site first, its section second. With limitOne, it is the release's one place.
func takePlace(t *testing.T, sim *fluxSim, p capability.Placement) {
	t.Helper()
	for _, r := range sharedSimRegions {
		sim.Put(compliance.FleetRepo, "clusters/"+sharedSimFQDN+"/regions/"+r+"/orgs/bravo.yaml", []byte("kind: Organization\n"))
	}
	putOrg(sim, "bravo")
	site := bravoSite()
	raw, err := yaml.Marshal(site.Object)
	if err != nil {
		t.Fatal(err)
	}
	sim.Put(intent.TenantRepo("bravo"), intent.ApplicationPath("site"), raw)
	if _, err := binding.Project(context.Background(), sim, sharedSimFQDN, "bravo", []capability.Placement{p}, nil,
		binding.Fixed([]*unstructured.Unstructured{site}), gitwrite.Identity{Name: "Ada", Email: "ada@bravo.omani.homes"}); err != nil {
		t.Fatal(err)
	}
}

// bravoSite is the Application of Organization bravo that takePlace installs.
func bravoSite() *unstructured.Unstructured {
	path := "mounted/data/bravo/shared/binding-objects/e1"
	c := map[string]interface{}{"name": "site", "capability": "object-storage", "contract": "v1", "alias": "objects",
		"binding": map[string]interface{}{"path": path}, "consumer": map[string]interface{}{"namespace": "bravo"}}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"metadata": map[string]interface{}{"name": "site", "namespace": "bravo"},
		"spec": map[string]interface{}{"parameters": map[string]interface{}{"bindings": map[string]interface{}{
			"objects": map[string]interface{}{"capability": "object-storage", "implementation": "bp-object-bucket", "path": path, "context": c},
		}}},
	}}
}

// dropPlace removes what takePlace installed, as a removal does: bravo's section first, the record of site second.
func dropPlace(sim *fluxSim, p capability.Placement) error {
	ctx, ada := context.Background(), gitwrite.Identity{Name: "Ada", Email: "ada@bravo.omani.homes"}
	if _, err := binding.Project(ctx, sim, sharedSimFQDN, "bravo", []capability.Placement{p}, nil, binding.Fixed(nil), ada); err != nil {
		return err
	}
	_, err := sim.Commit(ctx, gitwrite.Change{Scope: gitwrite.OrgIntent("bravo"), Repo: intent.TenantRepo("bravo"),
		Files:   []gitwrite.FileChange{{Path: intent.ApplicationPath("site"), Op: gitwrite.OpDelete}},
		Summary: "remove site", Author: ada, ChangeID: gitwrite.NewChangeID(), Via: "console"})
	return err
}

// The backing of the table's add, and the same name with different content (row R14).
const (
	sharedObjects      = `[{"capability":"object-storage","alias":"objects","context":{"retentionDays":30}}]`
	sharedObjectsOther = `[{"capability":"object-storage","alias":"objects","context":{"retentionDays":7}}]`
)

// hookSim is fluxSim with one-shot hooks that force an interleaving without a sleep: "read <path>" runs after a
// read of path, "commit org" before a commit of an Organization's repository, "commit fleet" before one of the
// fleet repository; a hook's error fails that commit. A key ending in "*" runs at every such step.
type hookSim struct {
	*fluxSim
	hook map[string]func() error
}

func (s *hookSim) fire(key string) error {
	f, ok := s.hook[key+"*"]
	if !ok {
		if f, ok = s.hook[key]; !ok {
			return nil
		}
		delete(s.hook, key)
	}
	return f()
}

func (s *hookSim) Read(ctx context.Context, sc gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	b, sha, err := s.fluxSim.Read(ctx, sc, r, path)
	if herr := s.fire("read " + path); herr != nil {
		return nil, "", herr
	}
	return b, sha, err
}

func (s *hookSim) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	key := "commit org"
	if c.Repo == compliance.FleetRepo {
		key = "commit fleet"
	}
	if err := s.fire(key); err != nil {
		return gitwrite.Result{}, err
	}
	return s.fluxSim.Commit(ctx, c)
}

// postAs posts the add of org's Application name with backing to h's route.
func postAs(h *Handler, org, name, backing string) *httptest.ResponseRecorder {
	body := `{"blueprint":"bp-wordpress","org":"` + org + `","name":"` + name + `","topology":"singleton","backing":` + backing + `}`
	req := httptest.NewRequest("POST", "/catalyst/v1/apps/instances", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	newTestRouter(h).ServeHTTP(rec, req)
	return rec
}

// firstCallBody is whether rec holds the body of the add of name once Flux applied it: the Application (id, name,
// blueprint, org) with the change (changeId, commit, noop), the body the first call and the same request again answer.
func firstCallBody(rec *httptest.ResponseRecorder, name string) bool {
	var b map[string]any
	if json.Unmarshal(rec.Body.Bytes(), &b) != nil || b["name"] != name {
		return false
	}
	for _, k := range []string{"id", "blueprint", "org", "changeId", "commit", "noop"} {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

// TestCreateInstance_SharedInterleavings — the found file's table of the add of a shared Context: one subtest per
// row, its interleaving forced by a hook at its point (the read of the mark, the dry run's read of the shared
// instance's section, the Organization's commit, the fleet commit). Each row states what the caller gets, the Applications the read route shows after the call, the
// status of the add the hook makes, and what the same request answers next.
func TestCreateInstance_SharedInterleavings(t *testing.T) {
	type hooks = map[string]func() error
	// acts are what a hook does: an add of acme's Application other (the next call adds other2, then other3; an
	// add reached from inside a hook's own add makes no further add), Organization bravo taking the one place,
	// acme's add and removal of old, bravo's removal of its Context, the same request as the call's own, the first
	// step of acme's deletion (its sections removed from every region, then its record deleted), the last step of
	// acme's deletion (its sections rebuilt as those of an Organization that is gone), the deletion whole.
	type acts struct{ other, bravo, old, dropOld, dropBravo, same, dropOrg, endOrg, wholeOrg func() error }
	mark := "read " + intent.EpochsPath
	// dryRun runs once the dry run has read the shared instance's section: past the dry run, before the commit
	// starts, so a commit that read the mark again would find the change and take it.
	dryRun := "read " + fleetFile("r-a", "object-bucket", binding.ContextsFile)
	unavailable := func() error { return fmt.Errorf("%w: gitea answered 503", gitwrite.ErrUnavailable) }
	rows := []struct {
		name  string
		max1  bool
		first string             // an add of the same name, other content, before the call
		hooks func(a acts) hooks // "now" runs before the call, with no hook set
		code  int
		errc  string
		inner int      // the status of the last add of acme's other the hook makes
		apps  []string // the Applications after the call
		held  string   // what every region's shared document holds after the call
		gone  string   // what no region's shared document holds after the call
		next  int      // the same request again (none: the Organization is deleted)
		// after runs once the call has returned: the steps of an interleaved call that finish after it.
		after   func(a acts) error
		deleted bool // the row deletes Organization acme
	}{
		{name: "R01_ASingleAdd", code: 201, apps: []string{"wiki"}, next: 201},
		{name: "R02_BeyondTheMaximum", max1: true, hooks: func(a acts) hooks { return hooks{"now": a.bravo} },
			code: 409, errc: binding.SharedInstanceFull, next: 409},
		{name: "R03_SameOrgBetweenReadAndDryRun", hooks: func(a acts) hooks { return hooks{mark: a.other} },
			code: 201, inner: 201, apps: []string{"other", "wiki"}, next: 201},
		{name: "R04_SameOrgBetweenDryRunAndFirstCommit_TheReviewersRace", max1: true,
			hooks: func(a acts) hooks { return hooks{dryRun: a.other} },
			code:  409, errc: binding.SharedInstanceFull, inner: 201, apps: []string{"other"}, next: 409},
		{name: "R05_SameOrgBetweenFirstAndSecondCommit", max1: true,
			hooks: func(a acts) hooks { return hooks{"commit fleet": a.other} },
			code:  201, inner: 409, apps: []string{"wiki"}, next: 201},
		{name: "R06_OtherOrgBetweenReadAndDryRun", max1: true, hooks: func(a acts) hooks { return hooks{mark: a.bravo} },
			code: 409, errc: binding.SharedInstanceFull, next: 409},
		{name: "R07_OtherOrgBetweenDryRunAndFirstCommit", max1: true,
			hooks: func(a acts) hooks { return hooks{"commit org": a.bravo} },
			code:  409, errc: binding.SharedInstanceFull, apps: []string{"wiki"}, next: 409},
		{name: "R08_OtherOrgBetweenFirstAndSecondCommit", max1: true,
			hooks: func(a acts) hooks { return hooks{"commit fleet": a.bravo} },
			code:  409, errc: binding.SharedInstanceFull, apps: []string{"wiki"}, next: 409},
		{name: "R09_TheFirstCommitFails", hooks: func(acts) hooks { return hooks{"commit org": unavailable} },
			code: 503, errc: binding.ApplicationNotWritten, next: 201},
		{name: "R10_TheSecondCommitFails", hooks: func(acts) hooks { return hooks{"commit fleet": unavailable} },
			code: 503, errc: "shared-section-not-written", apps: []string{"wiki"}, next: 201},
		{name: "R11_ThreePassesLoseTheCondition", hooks: func(a acts) hooks { return hooks{"commit org*": a.other} },
			code: 503, errc: "applications-changed", inner: 201, apps: []string{"other", "other2", "other3"}, next: 201},
		{name: "R12_SameOrgRemovesBetweenDryRunAndFirstCommit",
			hooks: func(a acts) hooks { return hooks{"now": a.old, "commit org": a.dropOld} },
			code:  201, apps: []string{"wiki"}, next: 201},
		{name: "R13_OtherOrgRemovesBetweenReadAndDryRun", max1: true,
			hooks: func(a acts) hooks { return hooks{"now": a.bravo, mark: a.dropBravo} },
			code:  201, apps: []string{"wiki"}, next: 201},
		{name: "R14_TheNameWithDifferentContent", first: sharedObjectsOther,
			code: 409, errc: "name-collision", apps: []string{"wiki"}, next: 409},
		{name: "R15_TheSameRequestAtTheFirstCommit_TheRecordPathIsTaken", hooks: func(a acts) hooks { return hooks{"commit org": a.same} },
			code: 201, inner: 201, apps: []string{"wiki"}, held: "mounted/data/acme/", next: 201},
		{name: "R18_TheOrganizationsDeletionBetweenFirstAndSecondCommit", hooks: func(a acts) hooks { return hooks{"commit fleet": a.dropOrg} },
			after: func(a acts) error { return a.endOrg() }, deleted: true,
			code: 422, errc: "organization-not-found", apps: []string{"wiki"}, gone: "mounted/data/acme/"},
		{name: "R28_TheOrganizationsDeletionWholeAtTheSectionCommit", hooks: func(a acts) hooks { return hooks{"commit fleet": a.wholeOrg} },
			deleted: true, code: 422, errc: "organization-not-found", apps: []string{"wiki"}, gone: "mounted/data/acme/"},
		{name: "R29_TheOrganizationsDeletionWholeAtTheReadOfTheMark", hooks: func(a acts) hooks { return hooks{mark: a.wholeOrg} },
			deleted: true, code: 422, errc: "organization-not-found", gone: "mounted/data/acme/"},
		{name: "R19_OtherOrgRemovesBetweenFirstAndSecondCommit",
			hooks: func(a acts) hooks { return hooks{"now": a.bravo, "commit fleet": a.dropBravo} },
			code:  201, apps: []string{"wiki"}, held: "mounted/data/acme/", gone: "mounted/data/bravo/", next: 201},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			h, sim, _, apps := newSharedTestHandler(t)
			p, _ := h.endpointDeps.CapabilityIndex.Placement("object-storage", "bp-object-bucket")
			if r.max1 {
				p = limitOne(t, h)
			}
			ctx, ada := context.Background(), gitwrite.Identity{Name: "Ada", Email: "ada@acme.omani.homes"}
			inner, adds, busy := 0, 0, false
			a := acts{
				other: func() error {
					if busy {
						return nil
					}
					busy, adds = true, adds+1
					name := "other"
					if adds > 1 {
						name = fmt.Sprintf("other%d", adds)
					}
					inner, busy = postAs(h, "acme", name, sharedObjects).Code, false
					return nil
				},
				bravo: func() error { takePlace(t, sim, p); return nil },
				old: func() error {
					if c := postAs(h, "acme", "old", sharedObjects).Code; c != http.StatusCreated {
						return fmt.Errorf("the add of old answered %d", c)
					}
					return nil
				},
				dropOld: func() error {
					d, err := sim.deps(ctx, "acme")
					if err == nil {
						_, err = intent.DeleteApplication(ctx, d, "acme", "old", ada, "console")
					}
					if err != nil {
						t.Errorf("the removal of old: %v", err)
					}
					return nil
				},
				dropBravo: func() error {
					if err := dropPlace(sim, p); err != nil {
						t.Errorf("the removal of bravo's Context: %v", err)
					}
					return nil
				},
				endOrg: func() error {
					d, err := sim.deps(ctx, "acme")
					if err != nil {
						return err
					}
					if ref := binding.Rebuild(ctx, d, h.endpointDeps.CapabilityIndex, "acme", true, ada); ref != nil {
						return ref
					}
					return nil
				},
				same: func() error { inner = postAs(h, "acme", "wiki", sharedObjects).Code; return nil },
				dropOrg: func() error {
					d, err := sim.deps(ctx, "acme")
					if err != nil {
						return err
					}
					if ref := binding.RemoveSections(ctx, d, h.endpointDeps.CapabilityIndex, "acme", nil, ada); ref != nil {
						t.Errorf("the removal of acme's sections: %v", ref)
					}
					if err := dropOrgFile(sim, "acme"); err != nil {
						t.Errorf("the delete of acme's record: %v", err)
					}
					return nil
				},
			}
			a.wholeOrg = func() error {
				if err := a.dropOrg(); err != nil {
					return err
				}
				return a.endOrg()
			}
			hs := &hookSim{fluxSim: sim, hook: hooks{}}
			h.SetApplicationIntent(func(ctx context.Context, org string) (intent.Deps, error) {
				d, err := sim.deps(ctx, org)
				d.Git = hs
				return d, err
			})
			if r.hooks != nil {
				set := r.hooks(a)
				if now := set["now"]; now != nil {
					if err := now(); err != nil {
						t.Fatal(err)
					}
					delete(set, "now")
				}
				hs.hook = set
			}
			if r.first != "" && postAs(h, "acme", "wiki", r.first).Code != http.StatusCreated {
				t.Fatal("the first add of wiki failed")
			}
			rec := postAs(h, "acme", "wiki", sharedObjects)
			if rec.Code != r.code || (r.errc != "" && errorCode(t, rec) != r.errc) {
				t.Fatalf("got %d (body=%s); want %d %s", rec.Code, rec.Body.String(), r.code, r.errc)
			}
			if r.code == 201 && !firstCallBody(rec, "wiki") {
				t.Fatalf("the add answered %s; want the Application's body", rec.Body.String())
			}
			for k := range hs.hook {
				if !strings.HasSuffix(k, "*") {
					t.Fatalf("the hook %q never fired: the row's interleaving did not happen", k)
				}
			}
			if got := apps(); inner != r.inner || !slices.Equal(got, r.apps) {
				t.Fatalf("the hook's add answered %d, Applications = %v; want %d, %v", inner, got, r.inner, r.apps)
			}
			hs.hook = hooks{}
			if r.after != nil {
				if err := r.after(a); err != nil {
					t.Fatalf("the steps after the call: %v", err)
				}
			}
			if n := regionsHolding(t, sim, r.held); r.held != "" && n != len(sharedSimRegions) {
				t.Fatalf("%d of %d regions hold %s", n, len(sharedSimRegions), r.held)
			}
			if n := regionsHolding(t, sim, r.gone); r.gone != "" && n != 0 {
				t.Fatalf("%d regions still hold %s", n, r.gone)
			}
			end := endState{git: sim, fqdn: sharedSimFQDN, regions: sharedSimRegions, idx: h.endpointDeps.CapabilityIndex}
			orgs, gone := []string{"acme", "bravo"}, map[string]bool{"acme": r.deleted}
			half := ""
			if r.errc == "shared-section-not-written" {
				half = "acme"
			}
			end.holds(t, orgs, gone, half)
			if r.deleted {
				return
			}
			head := len(sim.Commits())
			if rec = postAs(h, "acme", "wiki", sharedObjects); rec.Code != r.next || (r.next == 201 && !firstCallBody(rec, "wiki")) {
				t.Fatalf("the same request again: %d (body=%s); want %d with the first call's body", rec.Code, rec.Body.String(), r.next)
			}
			if r.code == 201 && len(sim.Commits()) != head {
				t.Fatalf("the same request again after a success made %d commits; want none", len(sim.Commits())-head)
			}
			end.holds(t, orgs, gone, "")
		})
	}
}

// regionsHolding counts the regions whose document of object-bucket holds sub; sub empty counts none.
func regionsHolding(t *testing.T, sim *fluxSim, sub string) int {
	t.Helper()
	n := 0
	for _, r := range sharedSimRegions {
		if sub == "" {
			break
		}
		raw, _, err := sim.Read(context.Background(), gitwrite.RegionPlatform(sharedSimFQDN, []string{"object-bucket"}, sharedSimRegions),
			compliance.FleetRepo, fleetFile(r, "object-bucket", binding.ContextsFile))
		if errors.Is(err, gitwrite.ErrNotFound) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), sub) {
			n++
		}
	}
	return n
}

// endState is the end state every row of the table asserts as its last line, once every call of the row has
// returned: in every region, the sections of every shared document equal exactly the projection of what the
// Organizations' repositories hold then. No entry outlives its record (an orphan) and no record lacks its entry,
// except for the Organization half: the row's last answer for it was the visible half state (503
// shared-section-not-written), after which its sections may differ from the projection in either direction (an
// entry kept, an entry missing) until its next mutating call; "" asks for the invariant of every Organization.
type endState struct {
	git     gitwrite.Writer
	fqdn    string
	regions []string
	idx     capability.Index
}

func (e endState) holds(t *testing.T, orgs []string, deleted map[string]bool, half string) {
	t.Helper()
	if err := e.check(orgs, deleted, half); err != nil {
		t.Fatalf("the end state: %v", err)
	}
}

// check compares every region's section of each Organization of orgs, or of a document, with the projection of the
// Organization's Applications; an Organization of deleted has none; Organization half is not compared.
func (e endState) check(orgs []string, deleted map[string]bool, half string) error {
	ctx := context.Background()
	idx := e.idx
	if idx == nil { // the routes' own default: the index this binary embeds
		var err error
		if idx, err = capability.LoadIndex(catalog.CapabilitiesJSON()); err != nil {
			return err
		}
	}
	var placements []capability.Placement
	seen := map[string]bool{}
	for _, c := range idx.Capabilities() {
		for _, p := range idx.Placements(c) {
			if p.Shared() && p.Module != "" && p.SharedInstance != "" && !seen[p.Module] {
				seen[p.Module] = true
				p.InstanceInModule = false
				placements = append(placements, p)
			}
		}
	}
	names := map[string]bool{}
	for _, o := range orgs {
		names[o] = true
	}
	got := map[string]map[string]map[string]interface{}{} // region → module → Organization → section
	for _, r := range e.regions {
		got[r] = map[string]map[string]interface{}{}
		for _, p := range placements {
			raw, _, err := e.git.Read(ctx, gitwrite.RegionPlatform(e.fqdn, []string{p.Module}, e.regions), compliance.FleetRepo,
				"clusters/"+e.fqdn+"/regions/"+r+"/platform/"+p.Module+"/"+binding.ContextsFile)
			if errors.Is(err, gitwrite.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			s, err := sectionsOf(raw)
			if err != nil {
				return fmt.Errorf("the document of %s in region %s: %w", p.Module, r, err)
			}
			got[r][p.Module] = s
			for o := range s {
				names[o] = true
			}
		}
	}
	for o := range names {
		if o == half {
			continue // the half state: either direction, this Organization only; its repeat asserts it strictly
		}
		want := map[string]interface{}{} // module → section
		if !deleted[o] {
			apps, err := intent.Applications(ctx, intent.Deps{Git: e.git, FQDN: e.fqdn}, o)
			if err != nil {
				return err
			}
			dry, _, _, err := binding.DryProject(ctx, e.git, e.fqdn, o, placements, apps)
			if err != nil {
				return err
			}
			for m, s := range dry {
				want[m] = s[o]
			}
		}
		for _, r := range e.regions {
			for _, p := range placements {
				if err := sameSection(normal(got[r][p.Module][o]), normal(want[p.Module])); err != nil {
					return fmt.Errorf("Organization %s in the document of %s in region %s: %w", o, p.Module, r, err)
				}
			}
		}
	}
	return nil
}

// sameSection answers whether got, a section by consumer namespace, is want.
func sameSection(got, want map[string]interface{}) error {
	if !reflect.DeepEqual(got, want) {
		return fmt.Errorf("holds %v; the repository projects %v (an entry without its record is an orphan)", got, want)
	}
	return nil
}

// sectionsOf reads the sections of a shared document: Organization → its section.
func sectionsOf(raw []byte) (map[string]interface{}, error) {
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(raw, &cm); err != nil {
		return nil, err
	}
	var doc map[string]interface{}
	if err := yaml.Unmarshal([]byte(cm.Data[compliance.ValuesKey]), &doc); err != nil {
		return nil, err
	}
	s, _ := doc[binding.ContextsKey].(map[string]interface{})
	return s, nil
}

// normal makes a section comparable: a JSON round trip, without an empty namespace; an empty section is nil.
func normal(x interface{}) map[string]interface{} {
	b, err := json.Marshal(x)
	if err != nil {
		return nil
	}
	var m map[string]interface{}
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	for ns, cs := range m {
		if l, ok := cs.([]interface{}); cs == nil || (ok && len(l) == 0) {
			delete(m, ns)
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// TestEndState_AnOrphanFails — the end state's own test: a document whose entry outlives its record fails it, in
// the half state of another Organization too, in the second region alone too, and for an Organization the call
// does not name (one only a document holds); a record without its entry fails it unless the half state of that
// Organization is asked for; an entry of an Organization that is deleted fails it.
func TestEndState_AnOrphanFails(t *testing.T) {
	h, sim, _, _ := newSharedTestHandler(t)
	p, _ := h.endpointDeps.CapabilityIndex.Placement("object-storage", "bp-object-bucket")
	end := endState{git: sim, fqdn: sharedSimFQDN, regions: sharedSimRegions, idx: h.endpointDeps.CapabilityIndex}
	orgs, ctx, ada := []string{"acme", "bravo"}, context.Background(), gitwrite.Identity{Name: "Ada", Email: "ada@acme.omani.homes"}
	if rec := postAs(h, "acme", "wiki", sharedObjects); rec.Code != http.StatusCreated {
		t.Fatalf("the add: %d %s", rec.Code, rec.Body.String())
	}
	end.holds(t, orgs, nil, "")
	rbPath := fleetFile("r-b", "object-bucket", binding.ContextsFile)
	clean, _, err := sim.Read(ctx, gitwrite.FleetIntent(sharedSimFQDN), compliance.FleetRepo, rbPath)
	if err != nil {
		t.Fatal(err)
	}
	// An orphan: bravo's section without its record.
	if _, err := binding.Project(ctx, sim, sharedSimFQDN, "bravo", []capability.Placement{p}, nil, binding.Fixed([]*unstructured.Unstructured{bravoSite()}), ada); err != nil {
		t.Fatal(err)
	}
	for _, half := range []string{"", "acme"} {
		if err := end.check(orgs, nil, half); err == nil || !strings.Contains(err.Error(), "bravo") {
			t.Fatalf("a document with bravo's orphan (half %q): %v; want a failure naming bravo", half, err)
		}
	}
	orphan, _, err := sim.Read(ctx, gitwrite.FleetIntent(sharedSimFQDN), compliance.FleetRepo, rbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := binding.Project(ctx, sim, sharedSimFQDN, "bravo", []capability.Placement{p}, nil, binding.Fixed(nil), ada); err != nil {
		t.Fatal(err)
	}
	end.holds(t, orgs, nil, "")
	// The orphan in the second region only.
	sim.Put(compliance.FleetRepo, rbPath, orphan)
	if err := end.check(orgs, nil, ""); err == nil || !strings.Contains(err.Error(), "region r-b") {
		t.Fatalf("bravo's orphan in region r-b only: %v; want a failure naming region r-b", err)
	}
	sim.Put(compliance.FleetRepo, rbPath, clean)
	end.holds(t, orgs, nil, "")
	// An orphan of an Organization the call does not name: only a document holds carol.
	raw, err := json.Marshal(bravoSite().Object)
	if err != nil {
		t.Fatal(err)
	}
	carol := &unstructured.Unstructured{}
	if err := carol.UnmarshalJSON([]byte(strings.ReplaceAll(string(raw), "bravo", "carol"))); err != nil {
		t.Fatal(err)
	}
	if _, err := binding.Project(ctx, sim, sharedSimFQDN, "carol", []capability.Placement{p}, nil, binding.Fixed([]*unstructured.Unstructured{carol}), ada); err != nil {
		t.Fatal(err)
	}
	if err := end.check(orgs, nil, ""); err == nil || !strings.Contains(err.Error(), "carol") {
		t.Fatalf("a document with carol's orphan: %v; want a failure naming carol", err)
	}
	if _, err := binding.Project(ctx, sim, sharedSimFQDN, "carol", []capability.Placement{p}, nil, binding.Fixed(nil), ada); err != nil {
		t.Fatal(err)
	}
	end.holds(t, orgs, nil, "")
	// A record without its entry: acme's section gone, wiki's record kept.
	if _, err := binding.Project(ctx, sim, sharedSimFQDN, "acme", []capability.Placement{p}, nil, binding.Fixed(nil), ada); err != nil {
		t.Fatal(err)
	}
	if err := end.check(orgs, nil, ""); err == nil {
		t.Fatal("a record without its entry passes outside the half state")
	}
	if err := end.check(orgs, nil, "bravo"); err == nil {
		t.Fatal("acme's record without its entry passes in bravo's half state")
	}
	end.holds(t, orgs, nil, "acme")
	// An Organization that is deleted, whose section is still there.
	if _, err := binding.Project(ctx, sim, sharedSimFQDN, "acme", []capability.Placement{p}, nil, binding.Fixed([]*unstructured.Unstructured{sim.fileOf(t, "acme", "wiki")}), ada); err != nil {
		t.Fatal(err)
	}
	if err := end.check(orgs, map[string]bool{"acme": true}, ""); err == nil {
		t.Fatal("the section of a deleted Organization passes")
	}
}

// TestCreateInstance_TheSameNameWithOtherSettingsIs409 — the same request is the same record, whole: the same
// settings again answer the first call's answer; the name with one setting changed alone (the values, the isolation
// level, the Blueprint's version, one binding) answers 409 name-collision, writes nothing and names the update route.
func TestCreateInstance_TheSameNameWithOtherSettingsIs409(t *testing.T) {
	post := func(h *Handler, backing, extra string) *httptest.ResponseRecorder {
		body := `{"blueprint":"bp-wordpress","org":"acme","name":"wiki","topology":"singleton","backing":` + backing + extra + `}`
		req := httptest.NewRequest("POST", "/catalyst/v1/apps/instances", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		newTestRouter(h).ServeHTTP(rec, req)
		return rec
	}
	for _, c := range []struct {
		name, first, second, backing string
		bump                         bool
	}{
		{name: "Values", first: `,"values":{"replicas":2}`, second: `,"values":{"replicas":3}`, backing: sharedObjects},
		{name: "IsolationLevel", first: `,"isolationLevel":"namespace"`, second: `,"isolationLevel":"vcluster"`, backing: sharedObjects},
		{name: "BlueprintVersion", backing: sharedObjects, bump: true},
		{name: "OneBinding", backing: sharedObjectsOther},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, sim, _, apps := newSharedTestHandler(t)
			if rec := post(h, sharedObjects, c.first); rec.Code != http.StatusCreated {
				t.Fatalf("the first add: %d %s", rec.Code, rec.Body.String())
			}
			head := len(sim.Commits())
			if rec := post(h, sharedObjects, c.first); rec.Code != http.StatusCreated || !firstCallBody(rec, "wiki") || len(sim.Commits()) != head {
				t.Fatalf("the same record again: %d %s, %d commits; want 201 with the first call's body and none", rec.Code, rec.Body.String(), len(sim.Commits())-head)
			}
			if c.bump {
				// A catalogue of its own, so the fixture the other rows read is never changed.
				cat, _ := h.CatalogClient().(*fakeCatalogClient)
				if cat == nil {
					t.Fatal("the handler's catalogue is not the fake")
				}
				own := newFakeCatalog()
				for k, bp := range cat.byKey {
					c := *bp
					if strings.HasPrefix(k, "bp-wordpress@") {
						raw, err := json.Marshal(bp.Raw)
						if err == nil {
							c.Raw = nil
							err = json.Unmarshal(raw, &c.Raw)
						}
						if err != nil {
							t.Fatal(err)
						}
						c.Version = "1.0.1"
						if s, ok := c.Raw["spec"].(map[string]interface{}); ok {
							s["version"] = "1.0.1"
						}
					}
					own.byKey[c.Name+"@"+c.Version] = &c
				}
				h.SetCatalogClient(own)
				// The version the route writes is the Blueprint CR's own spec.version (validateInstallRefs); the
				// catalogue's is its fallback only. This handler's CR is its own: the other rows never read it.
				dyn, err := h.endpointDeps.DynamicClient()
				if err != nil {
					t.Fatal(err)
				}
				cr, err := dyn.Resource(blueprintCRGVR()).Get(context.Background(), "bp-wordpress", metav1.GetOptions{})
				if err == nil {
					_ = unstructured.SetNestedField(cr.Object, "1.0.1", "spec", "version")
					_, err = dyn.Resource(blueprintCRGVR()).Update(context.Background(), cr, metav1.UpdateOptions{})
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			rec := post(h, c.backing, c.second)
			if rec.Code != http.StatusConflict || errorCode(t, rec) != "name-collision" {
				t.Fatalf("the name with another %s: %d %s; want 409 name-collision", c.name, rec.Code, rec.Body.String())
			}
			if b := rec.Body.String(); !strings.Contains(b, "other settings") || !strings.Contains(b, "update route") {
				t.Fatalf("the answer %s names neither the other settings nor the update route", b)
			}
			if len(sim.Commits()) != head || !slices.Equal(apps(), []string{"wiki"}) {
				t.Fatalf("the refused add made %d commits, Applications = %v; want none, [wiki]", len(sim.Commits())-head, apps())
			}
		})
	}
}

// TestDeleteApplication_SharedRemovalInterleavings — rows R16, R17, R20 and R25 of the found file's table: the removal of
// a shared consumer interleaved with another call, forced by a hook at its point. No removal leaves an entry whose
// record is gone in any region's document; when the last rebuild fails, the same delete sent again leaves none.
func TestDeleteApplication_SharedRemovalInterleavings(t *testing.T) {
	setup := func(t *testing.T, names ...string) (*Handler, *fluxSim, *hookSim, func(string) int, func(string) *httptest.ResponseRecorder) {
		h, sim, _, _ := newSharedTestHandler(t)
		for _, n := range names {
			if rec := postAs(h, "acme", n, sharedObjects); rec.Code != http.StatusCreated {
				t.Fatalf("the add of %s: %d %s", n, rec.Code, rec.Body.String())
			}
		}
		h.dynamicFactory = func(string) (dynamic.Interface, error) { return h.endpointDeps.DynamicClient() }
		dep := installUserAccessDeployment(t, h, "dep-shared").ID
		hs := &hookSim{fluxSim: sim, hook: map[string]func() error{}}
		h.SetApplicationIntent(func(ctx context.Context, org string) (intent.Deps, error) {
			d, err := sim.deps(ctx, org)
			d.Git = hs
			return d, err
		})
		delW := func(name string) *httptest.ResponseRecorder {
			return intentRequest(h, http.MethodDelete, "/api/v1/sovereigns/"+dep+"/applications/"+name+"?namespace=acme", nil, nil)
		}
		return h, sim, hs, func(name string) int { return delW(name).Code }, delW
	}
	removed := func(code int) bool { return code == http.StatusOK || code == http.StatusAccepted }
	t.Run("R16_SameOrgRemovalBetweenTheSectionAndTheRecord", func(t *testing.T) {
		h, sim, hs, del, _ := setup(t, "wiki", "blog")
		inner := 0
		hs.hook["commit org"] = func() error { inner = del("wiki"); return nil }
		if outer := del("blog"); !removed(outer) || !removed(inner) || len(hs.hook) != 0 {
			t.Fatalf("the removals answered %d and %d (hooks left %d); want 200 or 202 each", outer, inner, len(hs.hook))
		}
		for _, n := range []string{"wiki", "blog"} {
			if _, _, err := sim.Read(context.Background(), gitwrite.OrgIntent("acme"), intent.TenantRepo("acme"), intent.ApplicationPath(n)); !errors.Is(err, gitwrite.ErrNotFound) {
				t.Fatalf("the file of %s is still there: %v", n, err)
			}
			if k := regionsHolding(t, sim, n); k != 0 {
				t.Fatalf("%d regions still hold %s, whose record is gone", k, n)
			}
		}
		if code := del("wiki"); code != http.StatusOK {
			t.Fatalf("the same delete again answered %d; want 200", code)
		}
		endOf(h, sim).holds(t, []string{"acme", "bravo"}, nil, "")
	})
	t.Run("R17_OtherOrgRemovalBetweenTheReadAndTheSection", func(t *testing.T) {
		h, sim, hs, del, _ := setup(t, "wiki")
		p, _ := h.endpointDeps.CapabilityIndex.Placement("object-storage", "bp-object-bucket")
		takePlace(t, sim, p)
		hs.hook["commit fleet"] = func() error { return dropPlace(sim, p) }
		if outer := del("wiki"); !removed(outer) || len(hs.hook) != 0 {
			t.Fatalf("the removal answered %d (hooks left %d); want 200 or 202", outer, len(hs.hook))
		}
		if a, b := regionsHolding(t, sim, "wiki"), regionsHolding(t, sim, "mounted/data/bravo/"); a+b != 0 {
			t.Fatalf("%d regions hold wiki and %d bravo's Context after both removals; want none", a, b)
		}
		if code := del("wiki"); code != http.StatusOK {
			t.Fatalf("the same delete again answered %d; want 200", code)
		}
		endOf(h, sim).holds(t, []string{"acme", "bravo"}, nil, "")
	})
	t.Run("R20_TheLastRebuildFails_TheSameDeleteAgainRebuilds", func(t *testing.T) {
		h, sim, hs, del, delW := setup(t, "wiki")
		p, _ := h.endpointDeps.CapabilityIndex.Placement("object-storage", "bp-object-bucket")
		wiki := sim.fileOf(t, "acme", "wiki")
		// An interleaved call writes wiki's section again once it is removed; then the fleet repository stops answering.
		hs.hook["commit org"] = func() error {
			if _, err := binding.Project(context.Background(), sim, sharedSimFQDN, "acme", []capability.Placement{p}, nil,
				binding.Fixed([]*unstructured.Unstructured{wiki}), gitwrite.Identity{Name: "Ada", Email: "ada@acme.omani.homes"}); err != nil {
				return err
			}
			hs.hook["commit fleet*"] = func() error { return fmt.Errorf("%w: gitea answered 503", gitwrite.ErrUnavailable) }
			return nil
		}
		if w := delW("wiki"); w.Code != http.StatusServiceUnavailable || errorCode(t, w) != "shared-section-not-written" {
			t.Fatalf("the delete whose last rebuild fails answered %d %s; want 503 shared-section-not-written", w.Code, w.Body.String())
		}
		if _, _, err := sim.Read(context.Background(), gitwrite.OrgIntent("acme"), intent.TenantRepo("acme"), intent.ApplicationPath("wiki")); !errors.Is(err, gitwrite.ErrNotFound) {
			t.Fatalf("the record of wiki is still there: %v", err)
		}
		if regionsHolding(t, sim, "wiki") == 0 {
			t.Fatal("no region holds wiki's entry: the interleaving did not happen")
		}
		hs.hook = map[string]func() error{}
		if code := del("wiki"); code != http.StatusOK {
			t.Fatalf("the same delete again answered %d; want 200", code)
		}
		endOf(h, sim).holds(t, []string{"acme"}, nil, "")
	})
	t.Run("R25_TheSectionsGoBeforeTheRecord_AFailedFirstStepRemovesNothing", func(t *testing.T) {
		h, sim, hs, del, delW := setup(t, "wiki")
		held := -1
		hs.hook["commit org"] = func() error { held = regionsHolding(t, sim, "wiki"); return nil }
		hs.hook["commit fleet"] = func() error { return fmt.Errorf("%w: gitea answered 503", gitwrite.ErrUnavailable) }
		if w := delW("wiki"); w.Code != http.StatusServiceUnavailable || errorCode(t, w) != "shared-section-not-written" {
			t.Fatalf("the delete whose first step fails answered %d %s; want 503 shared-section-not-written", w.Code, w.Body.String())
		}
		if _, _, err := sim.Read(context.Background(), gitwrite.OrgIntent("acme"), intent.TenantRepo("acme"), intent.ApplicationPath("wiki")); err != nil {
			t.Fatalf("the record of wiki is gone although the first step failed: %v", err)
		}
		if held != -1 || regionsHolding(t, sim, "wiki") == 0 {
			t.Fatalf("the failed first step removed something (record delete reached: %v)", held != -1)
		}
		if code := del("wiki"); code != http.StatusOK {
			t.Fatalf("the same delete again answered %d; want 200", code)
		}
		if held != 0 {
			t.Fatalf("%d regions held wiki's entry when its record was deleted; want none: the sections go first", held)
		}
		endOf(h, sim).holds(t, []string{"acme"}, nil, "")
	})
	unavailable := func() error { return fmt.Errorf("%w: gitea answered 503", gitwrite.ErrUnavailable) }
	t.Run("R26_TheDeleteOfWikiWholeAtTheCreatesSectionCommit", func(t *testing.T) {
		h, sim, hs, del, _ := setup(t, "wiki")
		inner := 0
		hs.hook["commit fleet"] = func() error { inner = del("wiki"); return nil }
		if rec := postAs(h, "acme", "blog", sharedObjects); rec.Code != http.StatusCreated || !removed(inner) || len(hs.hook) != 0 {
			t.Fatalf("the create answered %d %s and the delete %d (hooks left %d); want 201 and 200", rec.Code, rec.Body.String(), inner, len(hs.hook))
		}
		if k := regionsHolding(t, sim, "wiki"); k != 0 {
			t.Fatalf("%d regions hold wiki, whose record is gone; want none", k)
		}
		endOf(h, sim).holds(t, []string{"acme", "bravo"}, nil, "")
	})
	t.Run("R27_TheCreateOfBlogWholeAtTheFirstReadAfterTheRecordIsGone", func(t *testing.T) {
		h, sim, hs, del, _ := setup(t, "wiki")
		var inner *httptest.ResponseRecorder
		hs.hook["commit org"] = func() error {
			hs.hook["read "+fleetFile("r-a", "object-bucket", binding.ContextsFile)] = func() error {
				inner = postAs(h, "acme", "blog", sharedObjects)
				return nil
			}
			return nil
		}
		if outer := del("wiki"); !removed(outer) || inner == nil || inner.Code != http.StatusCreated || len(hs.hook) != 0 {
			t.Fatalf("the delete answered %d and the create %v (hooks left %d); want 200 and 201", outer, inner, len(hs.hook))
		}
		if k := regionsHolding(t, sim, "blog"); k != len(sharedSimRegions) {
			t.Fatalf("%d regions hold blog; want every region", k)
		}
		endOf(h, sim).holds(t, []string{"acme", "bravo"}, nil, "")
	})
	t.Run("P2_TwoRemovalsWhoseSectionCommitsFail_TheRepeatHeals", func(t *testing.T) {
		h, sim, hs, del, delW := setup(t, "wiki", "blog")
		var inner *httptest.ResponseRecorder
		hs.hook["commit org"] = func() error {
			hs.hook["commit fleet*"] = unavailable
			inner = delW("blog")
			return nil
		}
		outer := delW("wiki")
		for _, w := range []*httptest.ResponseRecorder{outer, inner} {
			if w == nil || w.Code != http.StatusServiceUnavailable || errorCode(t, w) != "shared-section-not-written" {
				t.Fatalf("the removals answered %v; want 503 shared-section-not-written each", w)
			}
		}
		endOf(h, sim).holds(t, []string{"acme", "bravo"}, nil, "acme")
		hs.hook = map[string]func() error{}
		for _, n := range []string{"wiki", "blog"} {
			if code := del(n); code != http.StatusOK {
				t.Fatalf("the delete of %s again answered %d; want 200", n, code)
			}
		}
		endOf(h, sim).holds(t, []string{"acme", "bravo"}, nil, "")
	})
}

// endOf is the end state of the shared test handler's Sovereign.
func endOf(h *Handler, sim *fluxSim) endState {
	return endState{git: sim, fqdn: sharedSimFQDN, regions: sharedSimRegions, idx: h.endpointDeps.CapabilityIndex}
}

// pointSim is the fluxSim with a callback before and after each repository read, listing and commit: the hook
// points at which the pair test runs a second operation whole. It also holds the order of the section commits:
// held is each section document's entries by Organization as the last section commit wrote them, emptied by any
// other commit; dropped names a section commit that left out an entry of held whose Application gone does not
// name (a removal leaves its Application's entries out before its record goes): a section written from records
// read before the section it replaced.
type pointSim struct {
	*fluxSim
	at      func(string)
	gone    func(app string) bool
	held    map[string]map[string]string // document path + Organization → its entries → their Application
	dropped []string
}

// order records a successful commit c in held and dropped.
func (s *pointSim) order(ctx context.Context, c gitwrite.Change) {
	var docs []string
	for _, f := range c.Files {
		if strings.HasSuffix(f.Path, "/"+binding.ContextsFile) {
			docs = append(docs, f.Path)
		}
	}
	if len(docs) == 0 {
		s.held = nil // a record changed: the next section may differ either way
		return
	}
	now := map[string]map[string]string{}
	for _, path := range docs {
		raw, _, err := s.fluxSim.Read(ctx, c.Scope, c.Repo, path)
		if err != nil {
			s.dropped = append(s.dropped, fmt.Sprintf("the read of %s after its commit: %v", path, err))
			continue
		}
		sections, err := sectionsOf(raw)
		if err != nil {
			s.dropped = append(s.dropped, fmt.Sprintf("the document %s: %v", path, err))
			continue
		}
		for org, section := range sections {
			set := map[string]string{}
			byNS, _ := section.(map[string]interface{})
			for ns, v := range byNS {
				items, ok := v.([]interface{})
				if !ok {
					items = []interface{}{v}
				}
				for _, item := range items {
					raw, _ := json.Marshal(item)
					m, _ := item.(map[string]interface{})
					app, _ := m["name"].(string)
					set[ns+" "+string(raw)] = app
				}
			}
			now[path+" "+org] = set
		}
		for key, set := range s.held {
			if !strings.HasPrefix(key, path+" ") {
				continue
			}
			for entry, app := range set {
				if _, ok := now[key][entry]; !ok && (s.gone == nil || !s.gone(app)) {
					s.dropped = append(s.dropped, fmt.Sprintf("the commit %q left out of %s the entry %s that the section it replaced held", c.Summary, key, entry))
				}
			}
		}
	}
	s.held = now
}

func (s *pointSim) Read(ctx context.Context, sc gitwrite.Scope, r gitwrite.Repo, path string) ([]byte, string, error) {
	s.at("before read " + path)
	b, sha, err := s.fluxSim.Read(ctx, sc, r, path)
	s.at("after read " + path)
	return b, sha, err
}

func (s *pointSim) List(ctx context.Context, sc gitwrite.Scope, r gitwrite.Repo, dir string) ([]gitwrite.Entry, error) {
	s.at("before list " + dir)
	e, err := s.fluxSim.List(ctx, sc, r, dir)
	s.at("after list " + dir)
	return e, err
}

func (s *pointSim) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	key := c.Repo.Name
	if len(c.Files) > 0 {
		key = c.Files[0].Path
	}
	s.at("before commit " + key)
	res, err := s.fluxSim.Commit(ctx, c)
	if err == nil {
		s.order(ctx, c)
	}
	s.at("after commit " + key)
	return res, err
}

// pairEnv is one fresh Sovereign of the pair test: its handler writes through ps; t is the case that owns it.
type pairEnv struct {
	t   *testing.T
	h   *Handler
	sim *fluxSim
	ps  *pointSim
	dep string
}

// pairOp is one operation of the pair test; it answers its HTTP status and error code.
type pairOp struct {
	name   string
	org    bool // the Organization's deletion
	create bool
	needs  string // the Application that exists before the operation runs
	run    func(e *pairEnv) (int, string)
}

// TestPair_EveryOrderedPairAtEveryPoint — every ordered pair of {create wiki, create blog, the same create of wiki
// again, remove wiki, remove blog, delete the Organization}, the second run whole at every hook point the first
// exposes (before and after each repository read, listing and commit, by path). Each combination answers what the
// routes allow, and its end state is the invariant: every alive Organization's sections are the projection of its
// Applications' records in every region, a deleted one has none; after a 503 the half state for acme, and the repeat
// of what answered 503 gives the invariant. On the way, no section commit leaves out an entry the section commit
// before it wrote while no record changed between them (pointSim.order): a section is never written from records
// read before the section it replaces.
func TestPair_EveryOrderedPairAtEveryPoint(t *testing.T) {
	ctx := context.Background()
	ada := gitwrite.Identity{Name: "Ada", Email: "ada@acme.omani.homes"}
	answer := func(e *pairEnv, rec *httptest.ResponseRecorder) (int, string) {
		if rec.Code < 400 {
			return rec.Code, ""
		}
		return rec.Code, errorCode(e.t, rec)
	}
	create := func(n string) func(e *pairEnv) (int, string) {
		return func(e *pairEnv) (int, string) { return answer(e, postAs(e.h, "acme", n, sharedObjects)) }
	}
	remove := func(n string) func(e *pairEnv) (int, string) {
		return func(e *pairEnv) (int, string) {
			return answer(e, intentRequest(e.h, http.MethodDelete, "/api/v1/sovereigns/"+e.dep+"/applications/"+n+"?namespace=acme", nil, nil))
		}
	}
	deleteOrg := func(e *pairEnv) (int, string) {
		d, err := e.h.appIntent(ctx, "acme")
		if err != nil {
			return 500, err.Error()
		}
		if ref := binding.RemoveSections(ctx, d, e.h.endpointDeps.CapabilityIndex, "acme", nil, ada); ref != nil {
			return ref.Status, ref.Code
		}
		if _, err := d.Git.Commit(ctx, gitwrite.Change{Scope: gitwrite.FleetIntent(sharedSimFQDN), Repo: intent.OfferRepo,
			Files:   []gitwrite.FileChange{{Path: intent.OrganizationPath(sharedSimFQDN, "acme"), Op: gitwrite.OpDelete}},
			Summary: "delete Organization acme", Author: ada, ChangeID: gitwrite.NewChangeID(), Via: "console"}); err != nil && !errors.Is(err, gitwrite.ErrNotFound) {
			return 500, err.Error()
		}
		if ref := binding.Rebuild(ctx, d, e.h.endpointDeps.CapabilityIndex, "acme", true, ada); ref != nil {
			return ref.Status, ref.Code
		}
		return http.StatusOK, ""
	}
	ops := []pairOp{
		{name: "create wiki", create: true, run: create("wiki")},
		{name: "create blog", create: true, run: create("blog")},
		{name: "the same create of wiki again", create: true, run: create("wiki")},
		{name: "remove wiki", needs: "wiki", run: remove("wiki")},
		{name: "remove blog", needs: "blog", run: remove("blog")},
		{name: "delete acme", org: true, run: deleteOrg},
	}
	fresh := func(t *testing.T, a, b pairOp) *pairEnv {
		h, sim, _, _ := newSharedTestHandler(t)
		for _, n := range []string{"wiki", "blog"} {
			if n != a.needs && n != b.needs {
				continue
			}
			if rec := postAs(h, "acme", n, sharedObjects); rec.Code != http.StatusCreated {
				t.Fatalf("the add of %s: %d %s", n, rec.Code, rec.Body.String())
			}
		}
		h.dynamicFactory = func(string) (dynamic.Interface, error) { return h.endpointDeps.DynamicClient() }
		e := &pairEnv{t: t, h: h, sim: sim, ps: &pointSim{fluxSim: sim, at: func(string) {}}}
		e.dep = installUserAccessDeployment(t, h, "dep-shared").ID
		h.SetApplicationIntent(func(ctx context.Context, org string) (intent.Deps, error) {
			d, err := sim.deps(ctx, org)
			d.Git = e.ps
			return d, err
		})
		return e
	}
	// A create answers 201, or 202 when the cluster has not applied its record in the sync wait (a removal of its name
	// ran); 422 organization-not-found when the Organization's deletion ran; 409 name-collision when the removal of
	// its own name ran after the route found the live Application (nothing is written; the request again adds it).
	allowed := func(op pairOp, other pairOp, code int, errc string) bool {
		switch {
		case code == http.StatusServiceUnavailable && errc == "shared-section-not-written":
			return true
		case op.org:
			return code == http.StatusOK
		case op.create:
			return code == http.StatusCreated || code == http.StatusAccepted ||
				(other.org && code == http.StatusUnprocessableEntity && errc == "organization-not-found") ||
				(other.needs != "" && code == http.StatusConflict && errc == "name-collision" && strings.Contains(op.name, other.needs))
		default:
			return code == http.StatusOK || code == http.StatusAccepted
		}
	}
	// Each combination is a parallel subtest with a Sovereign of its own (handler, simulated repositories, cluster and
	// temporary directory), so the cores of the machine carry them, as many at once as -parallel allows; each ordered
	// pair is a parallel subtest that finds the hook points of its first operation. The cases share the tallies below,
	// under mu, and the region registry, set here once: t.Setenv cannot run in a parallel test, and setRefTestRegistry
	// leaves the registry it finds set. Each iteration of a for loop has its own outer, inner and i (Go 1.22).
	setRefTestRegistry(t)
	var mu sync.Mutex
	ran, halves, failed, answers, halfRows := 0, 0, 0, map[string]int{}, map[string]int{}
	t.Run("pairs", func(t *testing.T) {
		for _, outer := range ops {
			for _, inner := range ops {
				t.Run(outer.name+" with "+inner.name, func(t *testing.T) {
					t.Parallel()
					e := fresh(t, outer, inner)
					var points []string
					e.ps.at = func(p string) { points = append(points, p) }
					outer.run(e)
					for i := range points {
						t.Run(fmt.Sprintf("point %d", i), func(t *testing.T) {
							t.Parallel()
							e := fresh(t, outer, inner)
							e.ps.gone = func(app string) bool { // the Applications a call of the pair removes
								return outer.org || inner.org || outer.needs == app || inner.needs == app
							}
							n, busy, fired := 0, false, false
							var ic int
							var ie string
							e.ps.at = func(string) {
								if busy {
									return
								}
								if n == i {
									busy = true
									ic, ie = inner.run(e)
									busy, fired = false, true
								}
								n++
							}
							oc, oe := outer.run(e)
							e.ps.at = func(string) {}
							mu.Lock()
							ran++
							mu.Unlock()
							row := fmt.Sprintf("row: %q with %q whole at point %d (%s): answers %d %s and %d %s", outer.name, inner.name, i, points[i], oc, oe, ic, ie)
							fail := func(why string) {
								mu.Lock()
								failed++
								report := failed <= 20
								mu.Unlock()
								if report {
									t.Errorf("%s: %s", row, why)
								}
							}
							if !fired {
								fail("the point did not fire")
								return
							}
							if len(e.ps.dropped) > 0 {
								fail("the order of the section commits: " + e.ps.dropped[0])
							}
							if !allowed(outer, inner, oc, oe) || !allowed(inner, outer, ic, ie) {
								k := fmt.Sprintf("%q with %q: answers %d %s and %d %s", outer.name, inner.name, oc, oe, ic, ie)
								mu.Lock()
								answers[k]++
								first := answers[k] == 1
								mu.Unlock()
								if first {
									t.Errorf("row: %q with %q whole at point %d (%s): answers %d %s and %d %s: an answer the routes do not allow",
										outer.name, inner.name, i, points[i], oc, oe, ic, ie)
								}
							}
							deleted := func() map[string]bool {
								_, _, err := e.sim.Read(ctx, gitwrite.FleetIntent(sharedSimFQDN), intent.OfferRepo, intent.OrganizationPath(sharedSimFQDN, "acme"))
								return map[string]bool{"acme": errors.Is(err, gitwrite.ErrNotFound)}
							}
							end := endOf(e.h, e.sim)
							if oc == http.StatusServiceUnavailable || ic == http.StatusServiceUnavailable {
								k := fmt.Sprintf("%q with %q", outer.name, inner.name)
								mu.Lock()
								halves++
								first := halfRows[k] == 0
								halfRows[k]++
								mu.Unlock()
								if first {
									t.Logf("a 503: %s", row)
								}
								if err := end.check([]string{"acme"}, deleted(), "acme"); err != nil {
									fail("the half state after a 503: " + err.Error())
									return
								}
								for _, p := range []struct {
									op    pairOp
									code  int
									other pairOp
								}{{outer, oc, inner}, {inner, ic, outer}} {
									if p.code == http.StatusServiceUnavailable {
										if c, ce := p.op.run(e); !allowed(p.op, p.other, c, ce) || c == http.StatusServiceUnavailable {
											fail(fmt.Sprintf("the repeat of %s answered %d %s", p.op.name, c, ce))
										}
									}
								}
							}
							if err := end.check([]string{"acme"}, deleted(), ""); err != nil {
								fail("the end state: " + err.Error())
							}
						})
					}
				})
			}
		}
	})
	t.Logf("the pair test ran %d combinations of %d ordered pairs; %d ended in the half state after a 503; %d failed", ran, len(ops)*len(ops), halves, failed)
	if failed > 20 {
		t.Errorf("%d more combinations failed", failed-20)
	}
}

// TestWriteSections_TheManagedInstanceTakesTheCatalogueVersion — a managed implementation's HelmRelease is
// written into its module with the chart version the catalogue names.
func TestWriteSections_TheManagedInstanceTakesTheCatalogueVersion(t *testing.T) {
	h, sim, post, _ := newSharedTestHandler(t)
	if rec := post(`[{"capability":"object-storage","alias":"objects"}]`); rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	managed, _ := h.endpointDeps.CapabilityIndex.Placement("object-storage", "bp-object-bucket-managed")
	d, err := h.appIntent(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	catalogue := func(ctx context.Context, bp string) (string, error) {
		doc, err := h.resolveBlueprintMeta(ctx, bp, "")
		if doc == nil {
			return "", err
		}
		return doc.Version, err
	}
	if r := binding.WriteSections(context.Background(), d, "acme", []capability.Placement{managed}, catalogue, "c1", gitwrite.Identity{Name: "Ada", Email: "ada@acme.omani.homes"}); r != nil {
		t.Fatalf("WriteSections: %s %s", r.Code, r.Message)
	}
	raw, _, err := sim.Read(context.Background(), gitwrite.RegionPlatform(sharedSimFQDN, []string{managed.Module}, sharedSimRegions),
		compliance.FleetRepo, fleetFile("r-b", managed.Module, binding.InstanceFile))
	if err != nil {
		t.Fatalf("no HelmRelease of the managed instance in region r-b: %v", err)
	}
	var hr map[string]interface{}
	if err := yaml.Unmarshal(raw, &hr); err != nil {
		t.Fatal(err)
	}
	v, _, _ := unstructured.NestedString(hr, "spec", "chart", "spec", "version")
	if v != "0.1.0" {
		t.Fatalf("the HelmRelease's chart version is %q; want the catalogue's 0.1.0", v)
	}
}

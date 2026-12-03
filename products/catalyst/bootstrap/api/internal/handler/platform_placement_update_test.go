package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// placementSim stands in for Git and for Flux's sovereign-intent in the
// tests of the platform placement (CTL-174): a commit goes through the fake
// commit library, and a committed ConfigMap is applied to its cache at once.
type placementSim struct {
	*fake.Writer
	mu    sync.Mutex
	cms   map[string]*unstructured.Unstructured // by namespace/name
	hrs   map[string]*unstructured.Unstructured // the HelmReleases of the cache, by namespace/name
	asked []string                              // the org of every call of deps
}

func (s *placementSim) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	res, err := s.Writer.Commit(ctx, c)
	if err != nil || !res.Committed {
		return res, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, fc := range c.Files {
		u := &unstructured.Unstructured{Object: map[string]interface{}{}}
		if yaml.Unmarshal(fc.Content, &u.Object) == nil && u.GetKind() == "ConfigMap" {
			s.cms[u.GetNamespace()+"/"+u.GetName()] = u
		}
	}
	return res, nil
}

func (s *placementSim) Get(_, kind, namespace, name string) *unstructured.Unstructured {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o := s.cms[namespace+"/"+name]; kind == "configmap" && o != nil {
		return o.DeepCopy()
	}
	if o := s.hrs[namespace+"/"+name]; kind == "helmrelease" && o != nil {
		return o.DeepCopy()
	}
	return nil
}

// Watch delivers nothing: the sim applies a commit before Commit returns.
func (s *placementSim) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	return make(chan intent.CacheEvent), func() {}
}

func (s *placementSim) deps(_ context.Context, org string) (intent.Deps, error) {
	s.mu.Lock()
	s.asked = append(s.asked, org)
	s.mu.Unlock()
	return intent.Deps{Git: s, Cache: s, ClusterID: "sim", FQDN: "omantel.omani.works", SyncWait: 200 * time.Millisecond}, nil
}

// file is the data of the committed platform placement.
func (s *placementSim) file(t *testing.T) map[string]interface{} {
	t.Helper()
	b, _, err := s.Read(context.Background(), gitwrite.FleetIntent("omantel.omani.works"), intent.OfferRepo, intent.PlacementPath("omantel.omani.works"))
	if err != nil {
		t.Fatalf("read the platform placement: %v", err)
	}
	obj := map[string]interface{}{}
	if err := yaml.Unmarshal(b, &obj); err != nil {
		t.Fatal(err)
	}
	data, _ := obj["data"].(map[string]interface{})
	return data
}

// slotRelease is a HelmRelease of flux-system that reads its key
// "<name>.yaml" of the platform placement, as the slots of the kit do.
func slotRelease(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": name, "namespace": "flux-system"},
		"spec": map[string]interface{}{"valuesFrom": []interface{}{
			map[string]interface{}{"kind": "ConfigMap", "name": "platform-placement", "valuesKey": name + ".yaml", "optional": true}}}}}
}

// placementFixture is a Handler whose cluster holds the chart-seeded
// Application harbor/harbor of HelmRelease helmRelease, with the Application
// routes on a placementSim whose cache holds the HelmReleases bp-harbor and
// bp-gitea, which read the platform placement; with export the platform
// placement is in Git, exported as catalyst-api does at start.
func placementFixture(t *testing.T, helmRelease string, export bool) (*Handler, *dynamicfake.FakeDynamicClient, *placementSim, string) {
	t.Helper()
	cr := makeAppCR("harbor", "harbor", "1.2.3", "singleton", []string{"hz-fsn-rtz-prod"})
	cr.SetLabels(map[string]string{intent.BootstrapOwnedLabel: "true"})
	_ = unstructured.SetNestedField(cr.Object, true, "spec", "bootstrap")
	_ = unstructured.SetNestedMap(cr.Object, map[string]interface{}{"name": helmRelease, "namespace": "flux-system"}, "spec", "helmRelease")
	h := NewWithPDM(silentLogger(), &fakePDM{})
	factory, client := fakeApplicationDynamicFactory(cr)
	h.dynamicFactory = factory
	h.SetCatalogClient(newFakeCatalog(sampleWordpressBlueprint()))
	dep := installUserAccessDeployment(t, h, "dep-placement")
	w := fake.New()
	t.Cleanup(w.Close)
	releases := []*unstructured.Unstructured{slotRelease("bp-harbor"), slotRelease("bp-gitea")}
	sim := &placementSim{Writer: w, cms: map[string]*unstructured.Unstructured{}, hrs: map[string]*unstructured.Unstructured{}}
	for _, hr := range releases {
		sim.hrs["flux-system/"+hr.GetName()] = hr
	}
	h.SetApplicationIntent(sim.deps)
	if export {
		d, _ := sim.deps(context.Background(), intent.PlatformOrg)
		if _, err := intent.ExportPlacement(context.Background(), d, []*unstructured.Unstructured{cr}, releases); err != nil {
			t.Fatal(err)
		}
		sim.asked = nil
	}
	return h, client, sim, "/api/v1/sovereigns/" + dep.ID + "/applications/harbor?namespace=harbor"
}

// writes lists the writes the route made to the cluster.
func writes(client *dynamicfake.FakeDynamicClient) []string {
	var out []string
	for _, a := range client.Actions() {
		if v := a.GetVerb(); v != "get" && v != "list" && v != "watch" {
			out = append(out, v+" "+a.GetResource().Resource)
		}
	}
	return out
}

var toHotStandby = applicationUpdateRequest{Placement: &applicationPlacement{Mode: "active-hot-standby", Regions: []string{"hz-fsn-rtz-prod", "hz-hel-rtz-prod"}}}

const harborHotStandby = "bootstrapOwned:\n  intent:\n    placement:\n      mode: active-hot-standby\n      regions:\n      - hz-fsn-rtz-prod\n      - hz-hel-rtz-prod\n" +
	"    regions:\n    - hz-fsn-rtz-prod\n    - hz-hel-rtz-prod\n"

// A placement edit of a chart-seeded Application commits the new placement
// to its slot's key of the platform placement and answers 202; the route
// writes nothing to the cluster, so the chart stays the Application's only
// writer.
func TestApplicationUpdateCommitsThePlacementOfAChartSeededApplication(t *testing.T) {
	h, client, sim, path := placementFixture(t, "bp-harbor", true)
	before := sim.file(t)
	if before["bp-harbor.yaml"] != "bootstrapOwned:\n  intent:\n    placement: singleton\n    regions:\n    - hz-fsn-rtz-prod\n" {
		t.Fatalf("the export wrote bp-harbor.yaml %q; want the live placement", before["bp-harbor.yaml"])
	}
	client.ClearActions()
	rec := intentRequest(h, http.MethodPut, path, toHotStandby, nil)
	var resp struct {
		ChangeID, Commit, State, Repo string
		Targets                       []map[string]string
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	commits := sim.Commits()
	if rec.Code != http.StatusAccepted || resp.State != "committed" || resp.Repo != "openova/sovereign-regions" || len(resp.Targets) != 1 ||
		resp.Targets[0]["kind"] != "ConfigMap" || resp.Targets[0]["name"] != "platform-placement" || resp.Targets[0]["path"] != "clusters/omantel.omani.works/intent/platform/placement.yaml" ||
		len(commits) != 2 || resp.Commit != commits[1].SHA || resp.ChangeID != rec.Header().Get("Catalyst-Change-Id") || !strings.HasPrefix(commits[1].Message, "Place bp-harbor\n") {
		t.Fatalf("update: %d %s; commits %+v", rec.Code, rec.Body.String(), commits)
	}
	after := sim.file(t)
	if after["bp-harbor.yaml"] != harborHotStandby {
		t.Fatalf("bp-harbor.yaml holds %q; want %q", after["bp-harbor.yaml"], harborHotStandby)
	}
	delete(before, "bp-harbor.yaml")
	delete(after, "bp-harbor.yaml")
	if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(after, map[string]interface{}{"bp-gitea.yaml": "bootstrapOwned:\n  intent: {}\n"}) {
		t.Fatalf("the other keys changed: before %v, after %v", before, after)
	}
	if cm := sim.Get("sim", "configmap", "flux-system", "platform-placement"); cm == nil || cm.GetAnnotations()[intent.ChangeIDAnnotation] != resp.ChangeID {
		t.Fatalf("the applied ConfigMap %v does not carry the change %s", cm, resp.ChangeID)
	}
	live, _ := client.Resource(ApplicationGVR()).Namespace("harbor").Get(context.Background(), "harbor", metav1.GetOptions{})
	if w := writes(client); len(w) != 0 || live.Object["spec"].(map[string]interface{})["placement"] != "singleton" || !reflect.DeepEqual(sim.asked, []string{intent.PlatformOrg}) {
		t.Fatalf("writes to the cluster %v, live placement %v, dependencies asked for %q; want none, singleton until the chart renders, and the platform's", w, live.Object["spec"], sim.asked)
	}
	rec = intentRequest(h, http.MethodPut, path, toHotStandby, map[string]string{"If-Match": `"0000000000000000000000000000000000000000"`})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"error":"conflict"`) || len(sim.Commits()) != 2 {
		t.Fatalf("stale If-Match: %d %s, %d commits; want 409 conflict and no commit", rec.Code, rec.Body.String(), len(sim.Commits()))
	}
}

// A field the chart renders is refused with 409 managed-by-git, alone or
// with a placement; a request that sets nothing answers the Application as
// it runs. Nothing is committed and nothing is written to the cluster.
func TestApplicationUpdateRefusesWhatTheChartRendersOnAChartSeededApplication(t *testing.T) {
	h, client, sim, path := placementFixture(t, "bp-harbor", true)
	client.ClearActions()
	for _, body := range []applicationUpdateRequest{{DisplayName: "Registry"}, {DisplayName: "Registry", Placement: toHotStandby.Placement}} {
		rec := intentRequest(h, http.MethodPut, path, body, nil)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"error":"managed-by-git"`) || !strings.Contains(rec.Body.String(), `"owner":"bp-harbor"`) {
			t.Fatalf("update %+v: %d %s; want 409 managed-by-git owned by bp-harbor", body, rec.Code, rec.Body.String())
		}
	}
	rec := intentRequest(h, http.MethodPut, path, applicationUpdateRequest{}, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"harbor"`) || !strings.Contains(rec.Body.String(), `"placement":"singleton"`) {
		t.Fatalf("an empty update: %d %s; want 200 with the Application as it runs", rec.Code, rec.Body.String())
	}
	if n, w := len(sim.Commits()), writes(client); n != 1 || len(w) != 0 || len(sim.asked) != 0 {
		t.Fatalf("%d commits, writes %v, dependencies asked for %q; want the export alone, no write and no dependencies", n, w, sim.asked)
	}
}

// A chart-seeded Application whose HelmRelease reads no key of the platform
// placement (here: the cache holds no such HelmRelease) cannot have its
// placement committed: 409 managed-by-git. Before the export the route
// answers 503 intent-not-ready.
func TestApplicationUpdateOfAChartSeededApplicationWithoutItsKey(t *testing.T) {
	h, _, sim, path := placementFixture(t, "bp-other", true)
	rec := intentRequest(h, http.MethodPut, path, toHotStandby, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"error":"managed-by-git"`) || !strings.Contains(rec.Body.String(), `"owner":"bp-other"`) || len(sim.Commits()) != 1 {
		t.Fatalf("placement of an Application whose HelmRelease reads no key: %d %s, %d commits; want 409 managed-by-git and no commit", rec.Code, rec.Body.String(), len(sim.Commits()))
	}
	h, client, sim, path := placementFixture(t, "bp-harbor", false)
	client.ClearActions()
	rec = intentRequest(h, http.MethodPut, path, toHotStandby, nil)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"error":"intent-not-ready"`) || len(sim.Commits()) != 0 || len(writes(client)) != 0 {
		t.Fatalf("update before the export: %d %s, %d commits, writes %v; want 503 intent-not-ready, no commit and no write", rec.Code, rec.Body.String(), len(sim.Commits()), writes(client))
	}
}

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// fluxSim stands in for Flux in the handler tests (CTL-162). The Application
// routes commit to Git; fluxSim applies each committed Application file to
// the test's fake cluster at once, and its cache reads that cluster. The
// first call of the routes' dependencies adopts the Applications the test
// seeded, as catalyst-api does at start, so each has its file.
type fluxSim struct {
	*fake.Writer
	cluster func() dynamic.Interface
	off     bool          // when true a commit is not applied: the route answers 202
	hold    bool          // when true a delete leaves the object marked for deletion, as a finalizer does
	wait    time.Duration // the sync wait; 0 is 200 ms
	once    sync.Once
}

// simGVR maps the cache's kind names the routes read to the fake cluster.
var simGVR = map[string]schema.GroupVersionResource{"application": ApplicationGVR(), "blueprint": blueprintCRGVR()}

func (f *fluxSim) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	res, err := f.Writer.Commit(ctx, c)
	if err != nil || !res.Committed || f.off {
		return res, err
	}
	for _, fc := range c.Files {
		ns := c.Repo.Owner
		if strings.Contains(fc.Path, "/intent/platform/applications/") {
			ns = "catalyst" // the platform's own (CTL-650)
		}
		apps := f.cluster().Resource(ApplicationGVR()).Namespace(ns)
		if ns != "catalyst" && !strings.HasPrefix(fc.Path, "intent/") || !strings.HasSuffix(fc.Path, ".yaml") {
			continue // the earlier pipeline's files (vcluster/...) and the epoch mark (Flux applies only YAML) are not Applications
		}
		name := strings.TrimSuffix(path.Base(fc.Path), ".yaml")
		if cur, gerr := apps.Get(ctx, name, metav1.GetOptions{}); fc.Op == gitwrite.OpDelete && f.hold && gerr == nil {
			_ = unstructured.SetNestedField(cur.Object, "2026-12-02T08:00:00Z", "metadata", "deletionTimestamp")
			_, _ = apps.Update(ctx, cur, metav1.UpdateOptions{})
			continue
		}
		if fc.Op == gitwrite.OpDelete {
			_ = apps.Delete(ctx, name, metav1.DeleteOptions{})
			continue
		}
		if err := applyFile(ctx, apps, name, fc.Content); err != nil {
			return res, err
		}
	}
	return res, nil
}

// applyFile creates or updates Application name as its file's content says.
func applyFile(ctx context.Context, apps dynamic.ResourceInterface, name string, content []byte) error {
	// Decoded as the API server decodes it: integers stay int64.
	j, err := yaml.YAMLToJSON(content)
	if err != nil {
		return err
	}
	u := &unstructured.Unstructured{}
	if err := u.UnmarshalJSON(j); err != nil {
		return err
	}
	if cur, gerr := apps.Get(ctx, name, metav1.GetOptions{}); gerr == nil {
		u.SetResourceVersion(cur.GetResourceVersion())
		_, err = apps.Update(ctx, u, metav1.UpdateOptions{})
	} else {
		_, err = apps.Create(ctx, u, metav1.CreateOptions{})
	}
	return err
}

// reconcile stands in for one later reconcile of Flux, without a commit: it
// applies the file of Application name of Organization org as Git holds it
// now, and does nothing when Git holds none. It reports whether the
// Application is in the cluster afterwards.
func (f *fluxSim) reconcile(t *testing.T, org, name string) bool {
	t.Helper()
	ctx := context.Background()
	apps := f.cluster().Resource(ApplicationGVR()).Namespace(org)
	content, _, err := f.Read(ctx, gitwrite.OrgIntent(org), intent.TenantRepo(org), intent.ApplicationPath(name))
	if err == nil {
		err = applyFile(ctx, apps, name, content)
	}
	if err != nil && !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("reconcile %s/%s: %v", org, name, err)
	}
	_, err = apps.Get(ctx, name, metav1.GetOptions{})
	return err == nil
}

func (f *fluxSim) Get(_, kind, namespace, name string) *unstructured.Unstructured {
	var ri dynamic.ResourceInterface = f.cluster().Resource(simGVR[kind])
	if namespace != "" {
		ri = f.cluster().Resource(simGVR[kind]).Namespace(namespace)
	}
	o, err := ri.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return o
}

// Watch delivers nothing: fluxSim applies a commit before Commit returns.
func (f *fluxSim) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	return make(chan intent.CacheEvent), func() {}
}

// deps adopts the seeded Applications once and returns the dependencies.
func (f *fluxSim) deps(context.Context, string) (intent.Deps, error) {
	// A change the cluster does not show waits briefly.
	d := intent.Deps{Git: f, Cache: f, ClusterID: "sim", FQDN: "omantel.omani.works", SyncWait: 200 * time.Millisecond}
	if f.wait > 0 {
		d.SyncWait = f.wait
	}
	var err error
	f.once.Do(func() {
		list, lerr := f.cluster().Resource(ApplicationGVR()).Namespace("").List(context.Background(), metav1.ListOptions{})
		if err = lerr; err != nil {
			return
		}
		for i := range list.Items {
			o := &list.Items[i]
			if intent.PlatformOwned(o) {
				continue
			}
			b, serr := intent.Serialize(o)
			if err = serr; err != nil {
				return
			}
			f.Put(intent.TenantRepo(o.GetNamespace()), intent.ApplicationPath(o.GetName()), b)
		}
	})
	return d, err
}

// wireFluxSim gives h's Application routes a fluxSim over the cluster that
// cluster returns, read at each call.
func wireFluxSim(t *testing.T, h *Handler, cluster func() dynamic.Interface) *fluxSim {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	f := &fluxSim{Writer: w, cluster: cluster}
	h.SetApplicationIntent(f.deps)
	return f
}

// fileOf reads the committed file of Application name of Organization org.
func (f *fluxSim) fileOf(t *testing.T, org, name string) *unstructured.Unstructured {
	t.Helper()
	b, _, err := f.Read(context.Background(), gitwrite.OrgIntent(org), intent.TenantRepo(org), intent.ApplicationPath(name))
	if err != nil {
		t.Fatalf("read the file of Application %s/%s: %v", org, name, err)
	}
	j, err := yaml.YAMLToJSON(b)
	obj := &unstructured.Unstructured{}
	if err == nil {
		err = obj.UnmarshalJSON(j)
	}
	if err != nil {
		t.Fatalf("parse the file of Application %s/%s: %v", org, name, err)
	}
	return obj
}

// changeOf is the Change-Id of the last commit of h's routes that wrote path
// of Organization org.
func changeOf(t *testing.T, h *Handler, org, path string) string {
	t.Helper()
	d, err := h.appIntent(context.Background(), org)
	sim, _ := d.Git.(*fluxSim)
	if err != nil || sim == nil {
		t.Fatalf("the routes have no fluxSim: %v", err)
	}
	id := ""
	for _, c := range sim.Commits() {
		if c.Repo.Owner == org && slices.Contains(c.Paths, path) {
			_, after, _ := strings.Cut(c.Message, "\nChange-Id: ")
			id, _, _ = strings.Cut(after, "\n")
		}
	}
	if id == "" {
		t.Fatalf("no commit wrote %s of %s", path, org)
	}
	return id
}

// ── CTL-162: the Application routes commit to Git ─────────────────────

// intentRequest sends one request to the Application routes with the headers.
func intentRequest(h *Handler, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	registerApplicationRoutes(r, h)
	registerApplicationUpdateRoutes(r, h)
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// intentFixture is a Handler whose cluster holds Application wp-prod of acme
// (bootstrap-owned when chart is true), with its routes on a fluxSim.
func intentFixture(t *testing.T, chart bool) (*Handler, *dynamicfake.FakeDynamicClient, *fluxSim, string) {
	t.Helper()
	cr := makeAppCR("acme", "wp-prod", "1.2.3", "single-region", []string{"hz-fsn-rtz-prod"})
	if chart {
		cr.SetLabels(map[string]string{intent.BootstrapOwnedLabel: "true"})
	}
	h := NewWithPDM(silentLogger(), &fakePDM{})
	factory, client := fakeApplicationDynamicFactory(cr)
	h.dynamicFactory = factory
	h.SetCatalogClient(newFakeCatalog(sampleWordpressBlueprint()))
	dep := installUserAccessDeployment(t, h, "dep-intent")
	sim := wireFluxSim(t, h, func() dynamic.Interface { return client })
	return h, client, sim, "/api/v1/sovereigns/" + dep.ID + "/applications"
}

var installWP = applicationInstallRequest{
	BlueprintRef:    applicationBlueprintRef{Name: "bp-wordpress", Version: "1.2.3"},
	Name:            "wp-new",
	OrganizationRef: "acme",
	EnvironmentRef:  "acme-prod",
	Parameters:      map[string]interface{}{"domain": "new.acme.com", "replicas": float64(1)},
	Placement:       applicationPlacement{Mode: "singleton", Regions: []string{"hz-fsn-rtz-prod"}},
}

func TestApplicationInstallCommitsTheApplicationAndFluxAppliesIt(t *testing.T) {
	h, client, sim, base := intentFixture(t, false)
	rec := intentRequest(h, http.MethodPost, base, installWP, nil)
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	commits := sim.Commits()
	if rec.Code != http.StatusCreated || resp["httpStatus"] != "201" || resp["noop"] != false || len(commits) != 1 ||
		resp["changeId"] != rec.Header().Get("Catalyst-Change-Id") || resp["commit"] != commits[0].SHA || !strings.Contains(commits[0].Message, fmt.Sprintf("Change-Id: %v\n", resp["changeId"])) ||
		!reflect.DeepEqual(commits[0].Paths, []string{"intent/applications/wp-new.yaml"}) || commits[0].Repo.Owner+"/"+commits[0].Repo.Name != "acme/catalyst-tenant" {
		t.Fatalf("install: %d %v; commits %+v", rec.Code, resp, commits)
	}
	live, err := client.Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), "wp-new", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	file := sim.fileOf(t, "acme", "wp-new")
	fileSpec, _ := json.Marshal(file.Object["spec"])
	liveSpec, _ := json.Marshal(live.Object["spec"])
	if string(fileSpec) != string(liveSpec) || live.GetAnnotations()[intent.ChangeIDAnnotation] != resp["changeId"] {
		t.Fatalf("the live spec %s is not the file's %s, or the change %v is not on it", liveSpec, fileSpec, resp["changeId"])
	}
}

func TestApplicationInstallAnswers202UntilFluxAppliesIt(t *testing.T) {
	h, client, sim, base := intentFixture(t, false)
	sim.off = true
	rec := intentRequest(h, http.MethodPost, base, installWP, nil)
	var resp struct {
		ChangeID, Commit, State, Repo string
		Targets                       []map[string]string
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if rec.Code != http.StatusAccepted || resp.State != "committed" || resp.Repo != "acme/catalyst-tenant" || len(resp.Targets) != 1 ||
		resp.Targets[0]["path"] != "intent/applications/wp-new.yaml" || resp.Commit != sim.Commits()[0].SHA {
		t.Fatalf("install: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := client.Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), "wp-new", metav1.GetOptions{}); err == nil {
		t.Fatal("the route wrote the Application to the cluster itself")
	}
}

// The routes ask for the dependencies of their own Organization, and answer
// 503 until that Organization is adopted.
func TestApplicationRoutesAnswer503UntilAdoptionHasFinished(t *testing.T) {
	h, client, sim, base := intentFixture(t, false)
	var asked []string
	h.SetApplicationIntent(func(_ context.Context, org string) (intent.Deps, error) {
		asked = append(asked, org)
		return intent.Deps{}, intent.ErrNotReady
	})
	for _, c := range []struct{ method, path string }{{http.MethodPost, base}, {http.MethodPut, base + "/wp-prod?namespace=acme"}, {http.MethodDelete, base + "/wp-prod?namespace=acme"}} {
		rec := intentRequest(h, c.method, c.path, installWP, nil)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"error":"intent-not-ready"`) {
			t.Fatalf("%s %s: %d %s; want 503 intent-not-ready", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
	if n := len(sim.Commits()); n != 0 || strings.Join(asked, ",") != "acme,acme,acme" {
		t.Fatalf("%d commits, Organizations asked for %v; want none, and acme for each route", n, asked)
	}
	if _, err := client.Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), "wp-prod", metav1.GetOptions{}); err != nil {
		t.Fatalf("the Application is gone: %v", err)
	}
}

func TestApplicationUpdateChecksTheParametersAgainstTheBlueprintBeforeTheCommit(t *testing.T) {
	h, client, sim, base := intentFixture(t, false)
	bps := client.Resource(blueprintCRGVR())
	bp, err := bps.Get(context.Background(), "bp-wordpress", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedMap(bp.Object, map[string]interface{}{"type": "object", "properties": map[string]interface{}{
		"replicas": map[string]interface{}{"type": "integer", "maximum": int64(1)}}}, "spec", "configSchema")
	if _, err := bps.Update(context.Background(), bp, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// The Blueprint allows one replica now; the Application runs two.
	rec := intentRequest(h, http.MethodPut, base+"/wp-prod?namespace=acme", applicationUpdateRequest{Parameters: map[string]interface{}{"domain": "shop.acme.com", "replicas": 3}}, nil)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"error":"schema-invalid"`) ||
		!strings.Contains(rec.Body.String(), `"path":"spec.parameters.replicas"`) {
		t.Fatalf("update: %d %s; want 422 schema-invalid on spec.parameters.replicas", rec.Code, rec.Body.String())
	}
	if n := len(sim.Commits()); n != 0 {
		t.Fatalf("%d commits; want none", n)
	}
	// What stands already stops no change of something else.
	rec = intentRequest(h, http.MethodPut, base+"/wp-prod?namespace=acme", applicationUpdateRequest{DisplayName: "Shop"}, nil)
	if rec.Code != http.StatusOK || len(sim.Commits()) != 1 {
		t.Fatalf("a new display name: %d %s, %d commits; want 200 and one commit", rec.Code, rec.Body.String(), len(sim.Commits()))
	}
}

func TestApplicationUpdateCommitsTheEditAndHonoursIfMatch(t *testing.T) {
	h, client, sim, base := intentFixture(t, false)
	path := base + "/wp-prod?namespace=acme"
	_, _ = sim.deps(context.Background(), "acme") // adoption gives wp-prod its file
	_, sha, err := sim.Read(context.Background(), gitwrite.OrgIntent("acme"), intent.TenantRepo("acme"), intent.ApplicationPath("wp-prod"))
	if err != nil {
		t.Fatal(err)
	}
	rec := intentRequest(h, http.MethodPut, path, applicationUpdateRequest{DisplayName: "Shop"}, map[string]string{"If-Match": `"0000000000000000000000000000000000000000"`})
	var refused map[string]any
	if _ = json.Unmarshal(rec.Body.Bytes(), &refused); rec.Code != http.StatusConflict || refused["error"] != "conflict" || refused["currentRevision"] != sha {
		t.Fatalf("stale If-Match: %d %s; want 409 conflict naming the file's blob %s", rec.Code, rec.Body.String(), sha)
	}
	rec = intentRequest(h, http.MethodPut, path, applicationUpdateRequest{DisplayName: "Shop"}, map[string]string{"If-Match": `"` + sha + `"`})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"displayName":"Shop"`) || len(sim.Commits()) != 1 {
		t.Fatalf("update: %d %s, %d commits; want 200 and one commit", rec.Code, rec.Body.String(), len(sim.Commits()))
	}
	live, _ := client.Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), "wp-prod", metav1.GetOptions{})
	id := rec.Header().Get("Catalyst-Change-Id")
	if dn, _, _ := unstructured.NestedString(sim.fileOf(t, "acme", "wp-prod").Object, "spec", "displayName"); dn != "Shop" || id == "" ||
		live.GetAnnotations()[intent.ChangeIDAnnotation] != id || !strings.Contains(sim.Commits()[0].Message, "Change-Id: "+id+"\n") {
		t.Fatalf("file displayName %q, live annotations %v, commit %q; want Shop and the committed change %s", dn, live.GetAnnotations(), sim.Commits()[0].Message, id)
	}
}

// A chart-seeded Application runs with no file and keeps its name: an install
// of that name is 409 application-exists, as AlreadyExists was, and a PUT of a
// field its chart renders is 409 managed-by-git (CTL-174; its placement is
// committed to the platform placement, platform_placement_update_test.go). Its
// DELETE is 409 managed-by-git too and deletes nothing. A spine Application of
// namespace catalyst (spine label, spec.bootstrap, no bootstrap-owned label) is
// the platform's as well, with a file of its own (CTL-650): PUT and DELETE each
// commit that file, and no Organization catalyst is asked for or adopted.
func TestApplicationRoutesLeaveAChartSeededApplicationInTheCluster(t *testing.T) {
	h, client, sim, base := intentFixture(t, true)
	var asked []string
	h.SetApplicationIntent(func(ctx context.Context, org string) (intent.Deps, error) {
		asked = append(asked, org)
		return sim.deps(ctx, org)
	})
	body := installWP
	body.Name = "wp-prod"
	if rec := intentRequest(h, http.MethodPost, base, body, nil); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"error":"application-exists"`) {
		t.Fatalf("install of wp-prod: %d %s; want 409 application-exists", rec.Code, rec.Body.String())
	}
	spine := makeAppCR("catalyst", "spine-gitea", "1.2.3", "single-region", []string{"hz-fsn-rtz-prod"})
	spine.SetLabels(map[string]string{intent.SpineLabel: "true"})
	_ = unstructured.SetNestedField(spine.Object, true, "spec", "bootstrap")
	if _, err := client.Resource(ApplicationGVR()).Namespace("catalyst").Create(context.Background(), spine, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	file := []string{intent.PlatformApplicationPath("omantel.omani.works", "spine-gitea")}
	for _, c := range []struct {
		ns, name, want string
		code, commits  int
	}{{"acme", "wp-prod", "", http.StatusConflict, 0}, {"catalyst", "spine-gitea", "Shop", http.StatusOK, 1}} {
		rec := intentRequest(h, http.MethodPut, base+"/"+c.name+"?namespace="+c.ns, applicationUpdateRequest{DisplayName: "Shop"}, nil)
		live, _ := client.Resource(ApplicationGVR()).Namespace(c.ns).Get(context.Background(), c.name, metav1.GetOptions{})
		if dn, _, _ := unstructured.NestedString(live.Object, "spec", "displayName"); rec.Code != c.code || dn != c.want || len(sim.Commits()) != c.commits {
			t.Fatalf("update of %s/%s: %d %s, live displayName %q, %d commits; want %d, %q and %d", c.ns, c.name, rec.Code, rec.Body.String(), dn, len(sim.Commits()), c.code, c.want, c.commits)
		}
	}
	rec := intentRequest(h, http.MethodDelete, base+"/wp-prod?namespace=acme", nil, nil)
	_, err := client.Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), "wp-prod", metav1.GetOptions{})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"error":"managed-by-git"`) || err != nil || len(sim.Commits()) != 1 {
		t.Fatalf("delete of acme/wp-prod: %d %s, get %v, %d commits; want 409 managed-by-git, the object still there and no commit", rec.Code, rec.Body.String(), err, len(sim.Commits()))
	}
	rec = intentRequest(h, http.MethodDelete, base+"/spine-gitea?namespace=catalyst", nil, nil)
	_, err = client.Resource(ApplicationGVR()).Namespace("catalyst").Get(context.Background(), "spine-gitea", metav1.GetOptions{})
	commits := sim.Commits()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"deleted"`) || err == nil || len(commits) != 2 || slices.Contains(asked, "catalyst") {
		t.Fatalf("delete of catalyst/spine-gitea: %d %s, get %v, %d commits, asked %v; want 200 deleted, one more commit, catalyst never asked", rec.Code, rec.Body.String(), err, len(commits), asked)
	}
	for _, c := range commits {
		if !reflect.DeepEqual(c.Paths, file) {
			t.Fatalf("a commit wrote %v; want %v", c.Paths, file)
		}
	}
}

// A live Application with no file (created in the cluster after its
// Organization was adopted) is adopted when a PUT or DELETE names it, then
// the route acts on its file: the edit is applied, the delete prunes it.
func TestApplicationRoutesAdoptALiveApplicationThatHasNoFile(t *testing.T) {
	h, client, sim, base := intentFixture(t, false)
	if _, err := sim.deps(context.Background(), "acme"); err != nil { // wp-prod has its file
		t.Fatal(err)
	}
	apps := client.Resource(ApplicationGVR()).Namespace("acme")
	for _, name := range []string{"wp-late", "wp-gone"} {
		if _, err := apps.Create(context.Background(), makeAppCR("acme", name, "1.2.3", "single-region", []string{"hz-fsn-rtz-prod"}), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	paths := func(from int) (out []string) {
		for _, c := range sim.Commits()[from:] {
			out = append(out, strings.SplitN(c.Message, "\n", 2)[0]+" "+strings.Join(c.Paths, ","))
		}
		return out
	}
	rec := intentRequest(h, http.MethodPut, base+"/wp-late?namespace=acme", applicationUpdateRequest{DisplayName: "Shop"}, nil)
	live, _ := apps.Get(context.Background(), "wp-late", metav1.GetOptions{})
	dn, _, _ := unstructured.NestedString(live.Object, "spec", "displayName")
	want := []string{"Adopt existing Applications intent/applications/wp-late.yaml", "Update Application wp-late intent/applications/wp-late.yaml"}
	if got := paths(0); rec.Code != http.StatusOK || dn != "Shop" || !reflect.DeepEqual(got, want) {
		t.Fatalf("update of wp-late: %d %s, live displayName %q, commits %q; want 200, Shop and %q", rec.Code, rec.Body.String(), dn, got, want)
	}
	rec = intentRequest(h, http.MethodDelete, base+"/wp-gone?namespace=acme", nil, nil)
	_, err := apps.Get(context.Background(), "wp-gone", metav1.GetOptions{})
	want = []string{"Adopt existing Applications intent/applications/wp-gone.yaml", "Delete Application wp-gone intent/applications/wp-gone.yaml"}
	if got := paths(2); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"deleted"`) || err == nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("delete of wp-gone: %d %s, get %v, commits %q; want 200 deleted, the object pruned and %q", rec.Code, rec.Body.String(), err, got, want)
	}
}

func TestApplicationDeleteDeletesTheFileAndFluxPrunesTheObject(t *testing.T) {
	h, client, sim, base := intentFixture(t, false)
	rec := intentRequest(h, http.MethodDelete, base+"/wp-prod?namespace=acme", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"deleted"`) || len(sim.Commits()) != 1 {
		t.Fatalf("delete: %d %s, %d commits; want 200 deleted and one commit", rec.Code, rec.Body.String(), len(sim.Commits()))
	}
	if _, _, err := sim.Read(context.Background(), gitwrite.OrgIntent("acme"), intent.TenantRepo("acme"), intent.ApplicationPath("wp-prod")); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("the file is still there: %v", err)
	}
	if _, err := client.Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), "wp-prod", metav1.GetOptions{}); err == nil {
		t.Fatal("the Application is still in the cluster")
	}
}

// A removal lasts only when it goes through Git (CTL-621): an Application
// deleted by hand is back at the next reconcile, one removed with the route
// the console's Uninstall calls stays gone over several.
func TestApplicationRemovedThroughTheRouteStaysGoneAndOneDeletedByHandComesBack(t *testing.T) {
	h, client, sim, base := intentFixture(t, false)
	if _, err := sim.deps(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}
	if err := client.Resource(ApplicationGVR()).Namespace("acme").Delete(context.Background(), "wp-prod", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if !sim.reconcile(t, "acme", "wp-prod") {
		t.Fatal("deleted by hand, its file still in Git: want it back after a reconcile")
	}
	rec := intentRequest(h, http.MethodDelete, base+"/wp-prod?namespace=acme", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"deleted"`) {
		t.Fatalf("delete: %d %s; want 200 deleted", rec.Code, rec.Body.String())
	}
	for i := 1; i <= 3; i++ {
		if sim.reconcile(t, "acme", "wp-prod") {
			t.Fatalf("removed through the route, but back after reconcile %d", i)
		}
	}
}

// The application-controller's finalizer holds a deleted Application while it
// uninstalls, longer than the sync wait: DELETE answers 202 uninstalling as
// soon as Flux has marked the object for deletion.
func TestApplicationDeleteAnswersOnceTheDeletionIsObserved(t *testing.T) {
	h, _, sim, base := intentFixture(t, false)
	sim.hold, sim.wait = true, 5*time.Second
	start := time.Now()
	rec := intentRequest(h, http.MethodDelete, base+"/wp-prod?namespace=acme", nil, nil)
	if took := time.Since(start); rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"status":"uninstalling"`) || took > 2*time.Second {
		t.Fatalf("delete: %d %s after %v; want 202 uninstalling well within the sync wait", rec.Code, rec.Body.String(), took)
	}
}

// POST /api/v1/org/applications commits to the repository of the caller's own
// Organization, through the same create as the Sovereign route.
func TestOrgApplicationInstallCommitsToTheOrganizationsRepository(t *testing.T) {
	h, client, sim, _ := intentFixture(t, false)
	t.Setenv("CATALYST_SELF_DEPLOYMENT_ID", "dep-intent")
	reg, err := newTestTenantIndex(t.TempDir())
	if err == nil {
		err = seedIndex(reg, store.TenantRegistration{Host: "console.acme.omani.homes", TenantID: "acme-uuid", TenantKind: store.TenantKindOrg, OrganizationNamespace: "acme"})
	}
	if err != nil {
		t.Fatal(err)
	}
	h.SetTenantIndex(reg)
	raw, _ := json.Marshal(installWP)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/org/applications", bytes.NewReader(raw))
	req.Header.Set("X-Tenant-Host", "console.acme.omani.homes")
	rec := httptest.NewRecorder()
	h.HandleOrgApplicationInstall(rec, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Tier: orgScopedTier, Org: "acme"})))
	commits := sim.Commits()
	if rec.Code != http.StatusCreated || len(commits) != 1 || commits[0].Repo.Owner != "acme" || !reflect.DeepEqual(commits[0].Paths, []string{"intent/applications/wp-new.yaml"}) {
		t.Fatalf("install: %d %s; commits %+v; want 201 and one commit of wp-new to acme", rec.Code, rec.Body.String(), commits)
	}
	live, err := client.Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), "wp-new", metav1.GetOptions{})
	if err != nil || live.GetAnnotations()[intent.ChangeIDAnnotation] != rec.Header().Get("Catalyst-Change-Id") {
		t.Fatalf("the live Application: %v; want it carrying the change of the answer", err)
	}
}

// A reused backing instance takes the new Context on its file as Git holds
// it, so an edit of the instance committed but not applied yet stays, in the
// consumer's commit: a consumer refused 409 or 503 leaves the instance's file
// as it was and commits nothing.
func TestCreateInstanceReuseCommitsTheConsumerAndTheInstanceFileInOneCommit(t *testing.T) {
	target := seedApp("uid-pg-demo", "demo-pg", "acme", "postgres")
	_ = unstructured.SetNestedMap(target.Object, map[string]interface{}{}, "spec", "parameters")
	h, dyn := newTestHandlerWithEndpoint(t, target, seedApp("uid-pg-other", "other-pg", "globex", "postgres"), refTestBlueprint("bp-wordpress"))
	h.SetCatalogClient(newFakeCatalog(shareablePostgresCatalog().byKey["bp-postgres@0.1.6"],
		fakeBlueprintInCatalog("bp-wordpress", []map[string]interface{}{}, true, []string{"singleton"}).byKey["bp-wordpress@1.0.0"]))
	sim := wireFluxSim(t, h, func() dynamic.Interface { return dyn })
	if _, err := sim.deps(context.Background(), "acme"); err != nil { // adoption gives demo-pg its file
		t.Fatal(err)
	}
	pending := sim.fileOf(t, "acme", "demo-pg")
	_ = unstructured.SetNestedField(pending.Object, "large", "spec", "parameters", "size")
	b, err := intent.Serialize(pending)
	if err != nil {
		t.Fatal(err)
	}
	sim.Put(intent.TenantRepo("acme"), intent.ApplicationPath("demo-pg"), b) // committed, not applied
	sim.Put(intent.TenantRepo("acme"), intent.ApplicationPath("wiki"), b)    // a file named wiki, not applied
	install := func(name string, instance ...string) *httptest.ResponseRecorder {
		body := `{"blueprint":"bp-wordpress","org":"acme","name":"` + name + `","topology":"singleton","backing":[{"blueprint":"bp-postgres","mode":"reuse","instance":"` + append(instance, "demo-pg")[0] + `"}]}`
		rec := httptest.NewRecorder()
		newTestRouter(h).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/catalyst/v1/apps/instances", strings.NewReader(body)))
		return rec
	}
	if rec := install("wiki"); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "name-collision") || len(sim.Commits()) != 0 {
		t.Fatalf("install of wiki: %d %s, %d commits; want 409 and no commit", rec.Code, rec.Body.String(), len(sim.Commits()))
	}
	if rec := install("blog", "other-pg"); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "backing-instance-other-organization") || len(sim.Commits()) != 0 {
		t.Fatalf("install reusing an instance of globex: %d %s; want 409 and no commit", rec.Code, rec.Body.String())
	}
	h.SetApplicationIntent(func(context.Context, string) (intent.Deps, error) { return intent.Deps{}, intent.ErrNotReady })
	if rec := install("blog"); rec.Code != http.StatusServiceUnavailable || len(sim.Commits()) != 0 {
		t.Fatalf("install of blog before adoption: %d %s, %d commits; want 503 and no commit", rec.Code, rec.Body.String(), len(sim.Commits()))
	}
	h.SetApplicationIntent(sim.deps)
	if got := sim.fileOf(t, "acme", "demo-pg"); !reflect.DeepEqual(got.Object, pending.Object) {
		t.Fatalf("a refused install changed the file of demo-pg: %v", got.Object)
	}
	if rec := install("blog"); rec.Code != http.StatusCreated {
		t.Fatalf("install of blog: %d %s; want 201", rec.Code, rec.Body.String())
	}
	commits := sim.Commits()
	if len(commits) != 1 || !reflect.DeepEqual(commits[0].Paths, []string{"intent/applications/blog.yaml", "intent/applications/demo-pg.yaml"}) {
		t.Fatalf("commits %+v; want one commit of the consumer blog and the file of demo-pg", commits)
	}
	params, _, _ := unstructured.NestedMap(sim.fileOf(t, "acme", "demo-pg").Object, "spec", "parameters")
	dbs, _ := params["databases"].([]interface{})
	if params["size"] != "large" || len(dbs) != 1 || dbs[0].(map[string]interface{})["name"] != "blog" {
		t.Fatalf("file of demo-pg: parameters %v; want the pending size kept and the Context of blog added", params)
	}
}

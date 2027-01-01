package routes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

const miBase = "/api/v1/sovereign/machine-ops/"

// Valid specs of the five kinds that have a schema.
const (
	miWindow   = `{"timeZone":"UTC","spans":[{"days":["mo"],"start":"02:00","duration":"2h"}]}`
	miPatch    = `{"machineSelector":{"matchLabels":{"a":"b"}},"windowRef":{"name":"nightly"},"rings":[{"name":"r1","matchLabels":{"machines.openova.io/ring":"r1"}}]}`
	miScan     = `{"machineSelector":{"matchLabels":{"a":"b"}},"profiles":["inventory"]}`
	miBaseline = `{"content":{"source":"complianceascode","release":"0.1.76"},"profiles":[{"osFamily":"ubuntu","osVersion":"24.04","profileId":"xccdf_org.ssgproject.content_profile_cis"}]}`
	miSource   = `{"type":"declared"}`
)

// miWindowFile is a valid window's file, as a region folder holds it.
func miWindowFile(name string) []byte {
	return []byte("apiVersion: machines.openova.io/v1alpha1\nkind: MaintenanceWindow\nmetadata:\n  name: " + name + "\n  namespace: catalyst-infra\nspec:\n  timeZone: UTC\n  spans:\n  - days: [mo]\n    start: \"02:00\"\n    duration: 2h\n")
}

// noCache is an informer cache that never holds the object: a set is
// committed and not seen applied within the wait.
type noCache struct{}

func (noCache) Get(string, string, string, string) *unstructured.Unstructured { return nil }

func (noCache) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	return make(chan intent.CacheEvent), func() {}
}

// liveStub is the informer cache of the region clusters: every intent kind
// synced on every cluster but the ones unsynced names, the objects of items,
// and a list that fails on the clusters of listErr.
type liveStub struct {
	clusters []string
	unsynced map[string]string
	items    map[string][]*unstructured.Unstructured
	listErr  map[string]error
}

func (s liveStub) Clusters() []string { return s.clusters }

func (s liveStub) Synced() map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, id := range s.clusters {
		out[id] = map[string]bool{}
		for _, kind := range IntentKinds {
			if s.unsynced[id] != strings.ToLower(kind) {
				out[id][strings.ToLower(kind)] = true
			}
		}
	}
	return out
}

func (s liveStub) List(id, kind string, _ labels.Selector) ([]*unstructured.Unstructured, time.Duration, error) {
	if err := s.listErr[id]; err != nil {
		return nil, 0, err
	}
	var out []*unstructured.Unstructured
	for _, u := range s.items[id] {
		if strings.ToLower(u.GetKind()) == kind {
			out = append(out, u)
		}
	}
	return out, 0, nil
}

// miClusters are the clusters of the two region folders of fleet.
var miClusters = []string{"t1-alpha", "t1-beta"}

// emptyLive is the cache of two clusters that hold no machine object.
func emptyLive() counter { return liveStub{clusters: miClusters} }

// liveSource is a MachineSource of the type typ as a region cluster holds it.
func liveSource(name, typ string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"type": typ}}}
	u.SetAPIVersion(IntentAPIVersion)
	u.SetKind("MachineSource")
	u.SetNamespace("catalyst-infra")
	u.SetName(name)
	return u
}

// gitFault is the fake with one folder whose listing fails, one file whose
// read fails and one listed file that is gone when it is read.
type gitFault struct {
	*fake.Writer
	listOn  string
	listErr error
	readOn  string
	readErr error
	phantom string
}

func (g gitFault) List(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, dir string) ([]gitwrite.Entry, error) {
	if g.listOn != "" && dir == g.listOn {
		return nil, g.listErr
	}
	return g.Writer.List(ctx, s, r, dir)
}

func (g gitFault) Read(ctx context.Context, s gitwrite.Scope, r gitwrite.Repo, p string) ([]byte, string, error) {
	if g.phantom != "" && p == g.phantom {
		return nil, "", gitwrite.ErrNotFound
	}
	if g.readOn != "" && p == g.readOn {
		return nil, "", g.readErr
	}
	return g.Writer.Read(ctx, s, r, p)
}

// mopsDir is the folder of one plural in one region, written out here
// rather than taken from the routes.
func mopsDir(region, plural string) string {
	return "clusters/t1.omani.works/regions/" + region + "/platform/machine-ops/" + plural + "/catalyst-infra"
}

func mopsFile(region, plural, name string) string {
	return mopsDir(region, plural) + "/" + name + ".yaml"
}

func depsOf(w gitwrite.Writer) func() (intent.Deps, error) {
	return func() (intent.Deps, error) {
		return intent.Deps{Git: w, Cache: noCache{}, FQDN: fqdn, SyncWait: time.Millisecond}, nil
	}
}

func miServe(t *testing.T, in *Intent, method, path, body string, claims *auth.Claims, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := chi.NewRouter()
	r.Put(miBase+"{plural}/{namespace}/{name}", in.Put)
	r.Delete(miBase+"{plural}/{namespace}/{name}", in.Delete)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func miBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body %q is not a JSON object: %v", rec.Body.String(), err)
	}
	return out
}

// miDoc reads a file of the fake as an object; nil when it is absent.
func miDoc(t *testing.T, w gitwrite.Writer, p string) map[string]any {
	t.Helper()
	raw, _, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, p)
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse %s: %v", p, err)
	}
	return doc
}

func miJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// miPolicy is the file of a patch policy that names a window.
func miPolicy(window string) []byte {
	return []byte("apiVersion: machines.openova.io/v1alpha1\nkind: PatchPolicy\nmetadata:\n  name: p\n  namespace: catalyst-infra\nspec:\n  windowRef:\n    name: " + window + "\n")
}

func TestIntentPutWritesEveryRegionInOneCommit(t *testing.T) {
	w := fleet(t, "")
	in := &Intent{Deps: depsOf(w), Live: emptyLive}
	rec := miServe(t, in, http.MethodPut, miBase+"maintenancewindows/catalyst-infra/nightly", miWindow, owner, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("PUT = %d %s, want 202", rec.Code, rec.Body)
	}
	body := miBody(t, rec)
	id, _ := body["changeId"].(string)
	if id == "" || rec.Header().Get("Catalyst-Change-Id") != id {
		t.Errorf("changeId %q, header %q: want the same non-empty id", id, rec.Header().Get("Catalyst-Change-Id"))
	}
	if body["state"] != "committed" || body["repo"] != "openova/sovereign-regions" {
		t.Errorf("state %v repo %v, want committed openova/sovereign-regions", body["state"], body["repo"])
	}
	want := []string{mopsFile("alpha", "maintenancewindows", "nightly"), mopsFile("beta", "maintenancewindows", "nightly")}
	targets, _ := body["targets"].([]any)
	var got []string
	for _, x := range targets {
		m, _ := x.(map[string]any)
		if m["op"] != "upsert" || m["kind"] != "MaintenanceWindow" || m["apiVersion"] != "machines.openova.io/v1alpha1" || m["namespace"] != "catalyst-infra" || m["name"] != "nightly" {
			t.Errorf("target %v, want an upsert of MaintenanceWindow catalyst-infra/nightly", m)
		}
		p, _ := m["path"].(string)
		got = append(got, p)
	}
	if !slices.Equal(got, want) {
		t.Errorf("target paths %v, want %v", got, want)
	}
	commits := w.Commits()
	if len(commits) != 1 {
		t.Fatalf("%d commits, want 1", len(commits))
	}
	c := commits[0]
	if !slices.Equal(c.Paths, want) || c.Author.Email != "owner@example.test" || !strings.HasPrefix(c.Message, "machine-ops: set MaintenanceWindow catalyst-infra/nightly") {
		t.Errorf("commit paths %v author %v message %q", c.Paths, c.Author, c.Message)
	}
	_, sha, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, want[0])
	if err != nil || rec.Header().Get("ETag") != `"`+sha+`"` {
		t.Errorf("ETag %q, want the first region's file %q (%v)", rec.Header().Get("ETag"), sha, err)
	}
	spec := miJSON(t, miWindow)
	for _, p := range want {
		doc := miDoc(t, w, p)
		meta, _ := doc["metadata"].(map[string]any)
		labels, _ := meta["labels"].(map[string]any)
		notes, _ := meta["annotations"].(map[string]any)
		if doc["apiVersion"] != "machines.openova.io/v1alpha1" || doc["kind"] != "MaintenanceWindow" || meta["name"] != "nightly" || meta["namespace"] != "catalyst-infra" {
			t.Errorf("%s: %v", p, doc)
		}
		if labels["app.kubernetes.io/managed-by"] != "flux" || notes["catalyst.openova.io/change-id"] != id {
			t.Errorf("%s: labels %v annotations %v, want managed-by flux and change-id %s", p, labels, notes, id)
		}
		// Flux substitutes no ${...} of the region Kustomization into it.
		if notes["kustomize.toolkit.fluxcd.io/substitute"] != "disabled" {
			t.Errorf("%s: annotations %v, want substitute disabled", p, notes)
		}
		if !reflect.DeepEqual(doc["spec"], spec) {
			t.Errorf("%s: spec %v, want %v", p, doc["spec"], spec)
		}
	}
}

func TestIntentPutEachKind(t *testing.T) {
	cases := []struct {
		plural, kind, body string
		code               int
		errCode            string
	}{
		{"maintenancewindows", "MaintenanceWindow", miWindow, http.StatusAccepted, ""},
		{"patchpolicies", "PatchPolicy", miPatch, http.StatusAccepted, ""},
		{"scanpolicies", "ScanPolicy", miScan, http.StatusAccepted, ""},
		{"hardeningbaselines", "HardeningBaseline", miBaseline, http.StatusAccepted, ""},
		{"machinesources", "MachineSource", miSource, http.StatusAccepted, ""},
		{"testscopes", "TestScope", `{"machineSelector":{"matchLabels":{"a":"b"}},"profiles":["web-passive"],"windowRef":{"name":"nightly"},"expiresAt":"2027-01-01T00:00:00Z","approvers":["approver@example.com"]}`, http.StatusAccepted, ""},
		{"machineworkers", "MachineWorker", `{"machineRef":{"namespace":"catalyst-infra","name":"rack-7"}}`, http.StatusAccepted, ""},
	}
	for _, c := range cases {
		t.Run(c.plural, func(t *testing.T) {
			w := fleet(t, "")
			if c.plural == "patchpolicies" || c.plural == "testscopes" { // the window the object names
				for _, region := range []string{"alpha", "beta"} {
					w.Put(FleetRepo, mopsFile(region, "maintenancewindows", "nightly"), miWindowFile("nightly"))
				}
			}
			rec := miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodPut, miBase+c.plural+"/catalyst-infra/custom", c.body, owner, nil)
			if rec.Code != c.code || errCode(t, rec) != c.errCode {
				t.Fatalf("PUT = %d %s, want %d %q", rec.Code, rec.Body, c.code, c.errCode)
			}
			for _, region := range []string{"alpha", "beta"} {
				doc := miDoc(t, w, mopsFile(region, c.plural, "custom"))
				if c.code != http.StatusAccepted {
					if doc != nil || len(w.Commits()) != 0 {
						t.Errorf("a refused PUT wrote %v", doc)
					}
					continue
				}
				if doc == nil || doc["kind"] != c.kind || !reflect.DeepEqual(doc["spec"], miJSON(t, c.body)) {
					t.Errorf("%s holds %v, want the %s", region, doc, c.kind)
				}
				if c.plural == "patchpolicies" { // the commit wrote the window again
					id, _, _ := unstructured.NestedString(miDoc(t, w, mopsFile(region, "maintenancewindows", "nightly")), "metadata", "annotations", intent.ChangeIDAnnotation)
					if id == "" || id != miBody(t, rec)["changeId"] {
						t.Errorf("%s: the named window carries change-id %q, want the PUT's", region, id)
					}
				}
			}
		})
	}
}

func TestIntentPutRefusals(t *testing.T) {
	limit := "2027-03-01T00:00:00Z" // 90 days after the clock below
	cases := []struct {
		name, path, body string
		claims           *auth.Claims
		code             int
		errCode          string
	}{
		{"no session", "maintenancewindows/catalyst-infra/nightly", miWindow, nil, http.StatusUnauthorized, "unauthorized"},
		{"a developer", "maintenancewindows/catalyst-infra/nightly", miWindow, member, http.StatusForbidden, "forbidden"},
		{"a plural of no kind", "machines/catalyst-infra/nightly", miWindow, owner, http.StatusNotFound, "unknown-kind"},
		{"a kind's singular", "maintenancewindow/catalyst-infra/nightly", miWindow, owner, http.StatusNotFound, "unknown-kind"},
		{"another namespace", "maintenancewindows/default/nightly", miWindow, owner, http.StatusUnprocessableEntity, "namespace-not-allowed"},
		{"a name that is no DNS name", "maintenancewindows/catalyst-infra/Bad_Name", miWindow, owner, http.StatusUnprocessableEntity, "invalid-name"},
		{"a chart's scan policy", "scanpolicies/catalyst-infra/nodes", miScan, owner, http.StatusConflict, "chart-default"},
		{"a chart's baseline", "hardeningbaselines/catalyst-infra/virtual-machines", miBaseline, owner, http.StatusConflict, "chart-default"},
		{"a chart's source", "machinesources/catalyst-infra/cloud-account", miSource, owner, http.StatusConflict, "chart-default"},
		{"an array", "maintenancewindows/catalyst-infra/nightly", `[]`, owner, http.StatusBadRequest, "bad-request"},
		{"two objects", "maintenancewindows/catalyst-infra/nightly", `{} {}`, owner, http.StatusBadRequest, "bad-request"},
		{"null", "maintenancewindows/catalyst-infra/nightly", `null`, owner, http.StatusBadRequest, "bad-request"},
		{"a string", "maintenancewindows/catalyst-infra/nightly", `"x"`, owner, http.StatusBadRequest, "bad-request"},
		{"no body", "maintenancewindows/catalyst-infra/nightly", ``, owner, http.StatusBadRequest, "bad-request"},
		{"a broken object", "maintenancewindows/catalyst-infra/nightly", `{`, owner, http.StatusBadRequest, "bad-request"},
		{"a reserved label key", "machinesources/catalyst-infra/lab", `{"type":"declared","labelRules":[{"labels":{"machines.openova.io/os":"x"}}]}`, owner, http.StatusUnprocessableEntity, "reserved-label-key"},
		{"an expiry that is no time", "testscopes/catalyst-infra/t", `{"expiresAt":"soon"}`, owner, http.StatusUnprocessableEntity, "expiry-invalid"},
		{"an expiry that is a number", "testscopes/catalyst-infra/t", `{"expiresAt":5}`, owner, http.StatusUnprocessableEntity, "expiry-invalid"},
		{"an expiry a second too far", "testscopes/catalyst-infra/t", `{"expiresAt":"2027-03-01T00:00:01Z"}`, owner, http.StatusUnprocessableEntity, "expiry-too-far"},
		{"an expiry at the limit", "testscopes/catalyst-infra/t", `{"expiresAt":"` + limit + `"}`, owner, http.StatusUnprocessableEntity, "schema-invalid"},
		{"an expiry at the limit in another zone", "testscopes/catalyst-infra/t", `{"expiresAt":"2027-03-01T04:00:00+04:00"}`, owner, http.StatusUnprocessableEntity, "schema-invalid"},
		{"a window without spans", "maintenancewindows/catalyst-infra/nightly", `{"timeZone":"UTC"}`, owner, http.StatusUnprocessableEntity, "schema-invalid"},
		{"a span at 24:00", "maintenancewindows/catalyst-infra/nightly", `{"timeZone":"UTC","spans":[{"days":["mo"],"start":"24:00","duration":"2h"}]}`, owner, http.StatusUnprocessableEntity, "schema-invalid"},
	}
	clock := func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := fleet(t, "")
			rec := miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive, Now: clock}, http.MethodPut, miBase+c.path, c.body, c.claims, nil)
			if rec.Code != c.code || errCode(t, rec) != c.errCode {
				t.Fatalf("PUT = %d %s, want %d %q", rec.Code, rec.Body, c.code, c.errCode)
			}
			if n := len(w.Commits()); n != 0 {
				t.Errorf("a refused PUT made %d commits", n)
			}
			if c.errCode == "expiry-too-far" {
				body := miBody(t, rec)
				if body["maxDays"] != float64(90) || !strings.Contains(body["detail"].(string), "the latest is "+limit) {
					t.Errorf("body %v, want maxDays 90 and the latest time %s", body, limit)
				}
			}
		})
	}
}

// The checks that need nothing of Git answer before the dependencies are
// read: with none configured they still answer their own refusal.
func TestIntentChecksBeforeTheDependencies(t *testing.T) {
	cases := []struct {
		method, path, body string
		claims             *auth.Claims
		code               int
		errCode            string
	}{
		{http.MethodPut, "maintenancewindows/catalyst-infra/nightly", miWindow, member, http.StatusForbidden, "forbidden"},
		{http.MethodDelete, "maintenancewindows/catalyst-infra/nightly", "", member, http.StatusForbidden, "forbidden"},
		{http.MethodDelete, "nodes/catalyst-infra/nightly", "", owner, http.StatusNotFound, "unknown-kind"},
		{http.MethodDelete, "maintenancewindows/kube-system/nightly", "", owner, http.StatusUnprocessableEntity, "namespace-not-allowed"},
		{http.MethodDelete, "maintenancewindows/catalyst-infra/-x", "", owner, http.StatusUnprocessableEntity, "invalid-name"},
		{http.MethodDelete, "machinesources/catalyst-infra/nodes", "", owner, http.StatusConflict, "chart-default"},
		{http.MethodPut, "scanpolicies/catalyst-infra/virtual-machines", "{", owner, http.StatusConflict, "chart-default"},
		{http.MethodPut, "maintenancewindows/catalyst-infra/nightly", "[1]", owner, http.StatusBadRequest, "bad-request"},
		{http.MethodPut, "machinesources/catalyst-infra/lab", `{"labelRules":[{"labels":{"machines.openova.io/class":"x"}}]}`, owner, http.StatusUnprocessableEntity, "reserved-label-key"},
		{http.MethodPut, "testscopes/catalyst-infra/t", `{"expiresAt":"2099-01-01T00:00:00Z"}`, owner, http.StatusUnprocessableEntity, "expiry-too-far"},
	}
	for _, c := range cases {
		rec := miServe(t, &Intent{}, c.method, miBase+c.path, c.body, c.claims, nil)
		if rec.Code != c.code || errCode(t, rec) != c.errCode {
			t.Errorf("%s %s = %d %s, want %d %q", c.method, c.path, rec.Code, rec.Body, c.code, c.errCode)
		}
	}
}

func TestIntentReservedLabelKeys(t *testing.T) {
	body := `{"type":"declared","labelRules":[{"labels":{"machines.openova.io/zone":"x","team":"a"}},{"labels":{"machines.openova.io/class":"y","machines.openova.io/ring":"r1"}}]}`
	for i := 0; i < 8; i++ { // the keys come out of maps: their order is random
		rec := miServe(t, &Intent{}, http.MethodPut, miBase+"machinesources/catalyst-infra/lab", body, owner, nil)
		detail, _ := miBody(t, rec)["detail"].(string)
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(detail, "a label rule sets machines.openova.io/class, machines.openova.io/zone:") {
			t.Fatalf("PUT = %d %q, want 422 naming the two reserved keys in order", rec.Code, detail)
		}
	}
	w := fleet(t, "")
	allowed := `{"type":"declared","labelRules":[{"labels":{"machines.openova.io/ring":"r1","machines.openova.io/exposure":"internal","team":"a"}}]}`
	rec := miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodPut, miBase+"machinesources/catalyst-infra/lab", allowed, owner, nil)
	if rec.Code != http.StatusAccepted || len(w.Commits()) != 1 {
		t.Fatalf("PUT of the ring and exposure labels = %d %s, want 202 and a commit", rec.Code, rec.Body)
	}
}

func TestIntentPutIfMatch(t *testing.T) {
	w := fleet(t, "")
	in := &Intent{Deps: depsOf(w), Live: emptyLive}
	path := miBase + "maintenancewindows/catalyst-infra/nightly"
	if rec := miServe(t, in, http.MethodPut, path, miWindow, owner, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("first PUT = %d %s", rec.Code, rec.Body)
	}
	_, sha, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, mopsFile("alpha", "maintenancewindows", "nightly"))
	if err != nil {
		t.Fatal(err)
	}
	longer := strings.Replace(miWindow, `"2h"`, `"3h"`, 1)
	rec := miServe(t, in, http.MethodPut, path, longer, owner, map[string]string{"If-Match": `"0123456789abcdef0123456789abcdef01234567"`})
	if rec.Code != http.StatusConflict || errCode(t, rec) != "conflict" || len(w.Commits()) != 1 {
		t.Fatalf("PUT on a stale version = %d %s with %d commits, want 409 conflict and none more", rec.Code, rec.Body, len(w.Commits()))
	}
	rec = miServe(t, in, http.MethodPut, path, longer, owner, map[string]string{"If-Match": `"` + sha + `"`})
	if rec.Code != http.StatusAccepted || len(w.Commits()) != 2 {
		t.Fatalf("PUT on the read version = %d %s, want 202 and a second commit", rec.Code, rec.Body)
	}
	spans, _ := miDoc(t, w, mopsFile("beta", "maintenancewindows", "nightly"))["spec"].(map[string]any)["spans"].([]any)
	if len(spans) != 1 || spans[0].(map[string]any)["duration"] != "3h" {
		t.Errorf("beta's spans %v, want the 3h span", spans)
	}
}

func TestIntentDependencies(t *testing.T) {
	ok := fleet(t, "")
	deps := func(d intent.Deps, err error) func() (intent.Deps, error) {
		return func() (intent.Deps, error) { return d, err }
	}
	whole := intent.Deps{Git: ok, Cache: noCache{}, FQDN: fqdn, SyncWait: time.Millisecond}
	without := func(f func(*intent.Deps)) intent.Deps { d := whole; f(&d); return d }
	empty := fake.New()
	t.Cleanup(empty.Close)
	broken := gitFault{Writer: ok, listOn: "clusters/" + fqdn + "/regions", listErr: gitwrite.ErrUnavailable}
	cases := []struct {
		name    string
		deps    func() (intent.Deps, error)
		code    int
		errCode string
	}{
		{"none", nil, http.StatusServiceUnavailable, "git-not-configured"},
		{"not configured", deps(intent.Deps{}, intent.ErrNotConfigured), http.StatusServiceUnavailable, "git-not-configured"},
		{"not ready", deps(intent.Deps{}, intent.ErrNotReady), http.StatusServiceUnavailable, "intent-not-ready"},
		{"another error", deps(intent.Deps{}, errors.New("cache starting")), http.StatusServiceUnavailable, "intent-unavailable"},
		{"no Git", deps(without(func(d *intent.Deps) { d.Git = nil }), nil), http.StatusServiceUnavailable, "git-not-configured"},
		{"no cache", deps(without(func(d *intent.Deps) { d.Cache = nil }), nil), http.StatusServiceUnavailable, "git-not-configured"},
		{"no FQDN", deps(without(func(d *intent.Deps) { d.FQDN = "" }), nil), http.StatusServiceUnavailable, "git-not-configured"},
		{"no region folder", depsOf(empty), http.StatusServiceUnavailable, "no-region"},
		{"region folders unreadable", depsOf(broken), http.StatusServiceUnavailable, "git-unavailable"},
	}
	for _, c := range cases {
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			rec := miServe(t, &Intent{Deps: c.deps, Live: emptyLive}, method, miBase+"maintenancewindows/catalyst-infra/nightly", miWindow, owner, nil)
			if rec.Code != c.code || errCode(t, rec) != c.errCode {
				t.Errorf("%s %s = %d %s, want %d %q", c.name, method, rec.Code, rec.Body, c.code, c.errCode)
			}
			if wantRetry := c.name == "not ready" || c.name == "another error"; (rec.Header().Get("Retry-After") == "5") != wantRetry {
				t.Errorf("%s %s: Retry-After %q", c.name, method, rec.Header().Get("Retry-After"))
			}
		}
	}
	if n := len(ok.Commits()); n != 0 {
		t.Errorf("%d commits without the dependencies", n)
	}
}

func TestIntentDeleteRefusesAReferencedObject(t *testing.T) {
	w := fleet(t, "")
	for _, region := range []string{"alpha", "beta"} {
		w.Put(FleetRepo, mopsFile(region, "maintenancewindows", "nightly"), []byte("kind: MaintenanceWindow\n"))
	}
	w.Put(FleetRepo, mopsFile("alpha", "patchpolicies", "b-policy"), miPolicy("nightly"))
	w.Put(FleetRepo, mopsFile("alpha", "patchpolicies", "a-policy"), miPolicy("nightly"))
	w.Put(FleetRepo, mopsFile("beta", "patchpolicies", "a-policy"), miPolicy("nightly"))
	w.Put(FleetRepo, mopsFile("beta", "patchpolicies", "other"), miPolicy("weekly"))
	w.Put(FleetRepo, mopsDir("alpha", "patchpolicies")+"/README.md", []byte("# policies\nspec: [unclosed\n"))
	w.Put(FleetRepo, mopsDir("alpha", "patchpolicies")+"/sub.yaml/inner.yaml", miPolicy("nightly"))
	w.Put(FleetRepo, mopsFile("beta", "testscopes", "t1"), []byte("kind: TestScope\nspec:\n  windowRef:\n    name: nightly\n"))
	rec := miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodDelete, miBase+"maintenancewindows/catalyst-infra/nightly", "", owner, nil)
	if rec.Code != http.StatusConflict || errCode(t, rec) != "referenced" {
		t.Fatalf("DELETE = %d %s, want 409 referenced", rec.Code, rec.Body)
	}
	got, _ := json.Marshal(miBody(t, rec)["referencedBy"])
	if want := `["patchpolicies/catalyst-infra/a-policy","patchpolicies/catalyst-infra/b-policy","testscopes/catalyst-infra/t1"]`; string(got) != want {
		t.Errorf("referencedBy %s, want %s", got, want)
	}
	if len(w.Commits()) != 0 || miDoc(t, w, mopsFile("alpha", "maintenancewindows", "nightly")) == nil {
		t.Error("a referenced window was removed")
	}

	w.Put(FleetRepo, mopsFile("beta", "hardeningbaselines", "strict"), []byte("kind: HardeningBaseline\n"))
	w.Put(FleetRepo, mopsFile("beta", "scanpolicies", "weekly-scan"), []byte("kind: ScanPolicy\nspec:\n  hardeningBaselineRef:\n    name: strict\n"))
	w.Put(FleetRepo, mopsFile("beta", "patchpolicies", "enforce"), []byte("kind: PatchPolicy\nspec:\n  windowRef:\n    name: weekly\n  hardeningBaselineRef:\n    name: strict\n"))
	rec = miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodDelete, miBase+"hardeningbaselines/catalyst-infra/strict", "", owner, nil)
	got, _ = json.Marshal(miBody(t, rec)["referencedBy"])
	if rec.Code != http.StatusConflict || string(got) != `["patchpolicies/catalyst-infra/enforce","scanpolicies/catalyst-infra/weekly-scan"]` {
		t.Errorf("DELETE of a named baseline = %d %s", rec.Code, rec.Body)
	}
}

func TestIntentDeleteRemovesFromTheRegionsThatHoldIt(t *testing.T) {
	w := fleet(t, "")
	held := mopsFile("beta", "maintenancewindows", "nightly")
	w.Put(FleetRepo, held, []byte("kind: MaintenanceWindow\n"))
	w.Put(FleetRepo, mopsFile("alpha", "patchpolicies", "other"), miPolicy("weekly"))
	in := &Intent{Deps: depsOf(w), Live: emptyLive}
	rec := miServe(t, in, http.MethodDelete, miBase+"maintenancewindows/catalyst-infra/nightly", "", owner, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("DELETE = %d %s, want 202", rec.Code, rec.Body)
	}
	targets, _ := miBody(t, rec)["targets"].([]any)
	if len(targets) != 1 || targets[0].(map[string]any)["path"] != held || targets[0].(map[string]any)["op"] != "delete" {
		t.Errorf("targets %v, want the delete of %s", targets, held)
	}
	commits := w.Commits()
	if len(commits) != 1 || !slices.Equal(commits[0].Paths, []string{held}) || !strings.HasPrefix(commits[0].Message, "machine-ops: remove MaintenanceWindow catalyst-infra/nightly") || commits[0].Author.Email != "owner@example.test" {
		t.Fatalf("commits %+v, want one removing %s", commits, held)
	}
	if miDoc(t, w, held) != nil {
		t.Error("the window is still in beta")
	}
	rec = miServe(t, in, http.MethodDelete, miBase+"maintenancewindows/catalyst-infra/nightly", "", owner, nil)
	if rec.Code != http.StatusNotFound || errCode(t, rec) != "not-found" || len(w.Commits()) != 1 {
		t.Errorf("DELETE of a window no region holds = %d %s, want 404 not-found", rec.Code, rec.Body)
	}
}

func TestIntentDeleteFailedReads(t *testing.T) {
	policy := mopsFile("alpha", "patchpolicies", "p")
	window := mopsFile("alpha", "maintenancewindows", "nightly")
	cases := []struct {
		name    string
		content string
		fault   func(*fake.Writer) gitFault
		code    int
		errCode string
	}{
		{"a policy that is no YAML", "spec: [unclosed\n", nil, http.StatusInternalServerError, "intent-failed"},
		{"a reference that is no string", "spec:\n  windowRef:\n    name: 5\n", nil, http.StatusInternalServerError, "intent-failed"},
		{"a policy folder that cannot be listed", string(miPolicy("weekly")), func(w *fake.Writer) gitFault {
			return gitFault{Writer: w, listOn: mopsDir("alpha", "patchpolicies"), listErr: gitwrite.ErrUnavailable}
		}, http.StatusServiceUnavailable, "git-unavailable"},
		{"a policy that cannot be read", string(miPolicy("weekly")), func(w *fake.Writer) gitFault {
			return gitFault{Writer: w, readOn: policy, readErr: errors.New("timeout")}
		}, http.StatusInternalServerError, "intent-failed"},
		{"a window that cannot be read", string(miPolicy("weekly")), func(w *fake.Writer) gitFault {
			return gitFault{Writer: w, readOn: window, readErr: errors.New("timeout")}
		}, http.StatusInternalServerError, "intent-failed"},
		{"a window Git cannot serve", string(miPolicy("weekly")), func(w *fake.Writer) gitFault {
			return gitFault{Writer: w, readOn: window, readErr: gitwrite.ErrUnavailable}
		}, http.StatusServiceUnavailable, "git-unavailable"},
		{"a policy gone since the listing", string(miPolicy("nightly")), func(w *fake.Writer) gitFault {
			return gitFault{Writer: w, phantom: policy}
		}, http.StatusAccepted, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := fleet(t, "")
			w.Put(FleetRepo, window, []byte("kind: MaintenanceWindow\n"))
			w.Put(FleetRepo, policy, []byte(c.content))
			var g gitwrite.Writer = w
			if c.fault != nil {
				g = c.fault(w)
			}
			rec := miServe(t, &Intent{Deps: depsOf(g), Live: emptyLive}, http.MethodDelete, miBase+"maintenancewindows/catalyst-infra/nightly", "", owner, nil)
			if rec.Code != c.code || errCode(t, rec) != c.errCode {
				t.Fatalf("DELETE = %d %s, want %d %q", rec.Code, rec.Body, c.code, c.errCode)
			}
			commits := 0
			if c.code == http.StatusAccepted {
				commits = 1
			}
			if n := len(w.Commits()); n != commits {
				t.Errorf("%d commits, want %d", n, commits)
			}
		})
	}
}

func TestIntentDeleteIfMatch(t *testing.T) {
	w := fleet(t, "")
	p := mopsFile("alpha", "scanpolicies", "weekly")
	w.Put(FleetRepo, p, []byte("kind: ScanPolicy\n"))
	rec := miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodDelete, miBase+"scanpolicies/catalyst-infra/weekly", "", owner, map[string]string{"If-Match": `"0123456789abcdef0123456789abcdef01234567"`})
	if rec.Code != http.StatusConflict || errCode(t, rec) != "conflict" || len(w.Commits()) != 0 || miDoc(t, w, p) == nil {
		t.Errorf("DELETE on a stale version = %d %s, want 409 conflict and the file kept", rec.Code, rec.Body)
	}
}

// miRoot is the repository's root, seven folders up from this package.
func miRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "platform", "machine-operations", "blueprint.yaml")); err != nil {
		t.Fatalf("not the repository root %s: %v", root, err)
	}
	return root
}

// miCRDs are the chart's CRDs of the group machines.openova.io by plural.
func miCRDs(t *testing.T) map[string]map[string]any {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(miRoot(t), "platform", "machine-operations", "chart", "crds", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no CRD files: %v", err)
	}
	out := map[string]map[string]any{}
	for _, f := range files {
		raw, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		var crd map[string]any
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		group, _, _ := unstructured.NestedString(crd, "spec", "group")
		plural, _, _ := unstructured.NestedString(crd, "spec", "names", "plural")
		if group == "machines.openova.io" && plural != "" {
			out[plural] = crd
		}
	}
	return out
}

// The chart's own objects of the platform's namespace are the ones the routes
// refuse to set or remove.
func TestIntentChartDefaultsAreTheChartsObjects(t *testing.T) {
	plurals := map[string]string{}
	for plural, kind := range IntentKinds {
		plurals[kind] = plural
	}
	got := map[string][]string{}
	dir := filepath.Join(miRoot(t), "platform", "machine-operations", "chart", "templates")
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no templates in %s: %v", dir, err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		plural := ""
		for _, line := range strings.Split(string(raw), "\n") {
			switch {
			case strings.HasPrefix(line, "kind: "):
				plural = plurals[strings.TrimSpace(strings.TrimPrefix(line, "kind: "))]
			case plural != "" && strings.HasPrefix(line, "  name: "):
				got[plural] = append(got[plural], strings.TrimSpace(strings.TrimPrefix(line, "  name: ")))
				plural = ""
			}
		}
	}
	for _, names := range got {
		sort.Strings(names)
	}
	want := map[string][]string{}
	for plural, names := range ChartDefaults {
		want[plural] = slices.Sorted(slices.Values(names))
	}
	if len(got) == 0 || !reflect.DeepEqual(got, want) {
		t.Errorf("the chart creates %v, ChartDefaults holds %v", got, want)
	}
}

func TestIntentKindsAreTheCRDs(t *testing.T) {
	crds := miCRDs(t)
	for plural, kind := range IntentKinds {
		crd, ok := crds[plural]
		if !ok {
			t.Errorf("no CRD of the plural %s", plural)
			continue
		}
		got, _, _ := unstructured.NestedString(crd, "spec", "names", "kind")
		scope, _, _ := unstructured.NestedString(crd, "spec", "scope")
		versions, _, _ := unstructured.NestedSlice(crd, "spec", "versions")
		served := false
		for _, v := range versions {
			m, _ := v.(map[string]any)
			served = served || ("machines.openova.io/"+m["name"].(string) == IntentAPIVersion && m["served"] == true)
		}
		if got != kind || scope != "Namespaced" || !served {
			t.Errorf("CRD %s: kind %q scope %q serves %s %v, want %s", plural, got, scope, IntentAPIVersion, served, kind)
		}
	}
}

func TestIntentReferencesAreFieldsOfTheSchema(t *testing.T) {
	crds := miCRDs(t)
	n := 0
	for target, refs := range references {
		if _, ok := IntentKinds[target]; !ok {
			t.Errorf("references name %s, which is no intent kind", target)
		}
		for _, ref := range refs {
			crd, ok := crds[ref.plural]
			if !ok {
				t.Errorf("no CRD of the referring plural %s", ref.plural)
				continue
			}
			versions, _, _ := unstructured.NestedSlice(crd, "spec", "versions")
			node, _ := versions[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
			for _, f := range ref.field {
				props, _ := node["properties"].(map[string]any)
				node, _ = props[f].(map[string]any)
			}
			if node == nil || node["type"] != "string" {
				t.Errorf("%s has no string field %s", ref.plural, strings.Join(ref.field, "."))
			}
			n++
		}
	}
	if n < 2 {
		t.Errorf("checked %d references, want the patch and scan policies'", n)
	}

	// The other way: every field of an intent kind's schema that names an
	// object (a ...Ref object with a name) is a reference the routes check,
	// so a reference a CRD gains is not removed from under its policy.
	listed := map[string]bool{}
	for _, refs := range references {
		for _, ref := range refs {
			listed[ref.plural+" "+strings.Join(ref.field, ".")] = true
		}
	}
	found := 0
	var walk func(plural string, path []string, node map[string]any)
	walk = func(plural string, path []string, node map[string]any) {
		props, _ := node["properties"].(map[string]any)
		for key, v := range props {
			child, _ := v.(map[string]any)
			at := append(append([]string{}, path...), key)
			if key == "machineRef" {
				continue // a Machine is no intent kind: the controller of its source writes it, Git holds none
			}
			if inner, _ := child["properties"].(map[string]any); strings.HasSuffix(key, "Ref") && inner["name"] != nil {
				found++
				if f := plural + " " + strings.Join(at, ".") + ".name"; !listed[f] {
					t.Errorf("the schema of %s names an object at %s, which references does not list", plural, strings.Join(at, "."))
				}
			}
			walk(plural, at, child)
		}
	}
	for plural := range IntentKinds {
		if crd, ok := crds[plural]; ok {
			versions, _, _ := unstructured.NestedSlice(crd, "spec", "versions")
			root, _ := versions[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
			spec, _ := root["properties"].(map[string]any)["spec"].(map[string]any)
			walk(plural, []string{"spec"}, spec)
		}
	}
	if found < 4 {
		t.Errorf("found %d fields that name an object, want at least the patch policy's two, the scan policy's and the test scope's", found)
	}
}

func TestIntentKindsAreCached(t *testing.T) {
	cached := map[string]k8scache.Kind{}
	for _, k := range k8scache.DefaultKinds {
		cached[k.GVR.Resource] = k
	}
	for plural, kind := range IntentKinds {
		if plural == "testscopes" {
			continue
		}
		k, ok := cached[plural]
		if !ok || k.Name != strings.ToLower(kind) || k.GVR.GroupVersion().String() != IntentAPIVersion || !k.Namespaced || !k.Optional || k.Sensitive {
			t.Errorf("the cache watches %s as %+v, want the optional namespaced kind %s", plural, k, strings.ToLower(kind))
		}
	}
}

func TestRegisterIntent(t *testing.T) {
	w := fleet(t, "")
	r := chi.NewRouter()
	in := RegisterIntent(r, nil, depsOf(w), func() *k8scache.Factory { return nil })
	if in == nil || in.Deps == nil || in.Live == nil {
		t.Fatal("RegisterIntent returned no handler with the dependencies and the cache")
	}
	if RegisterIntent(chi.NewRouter(), nil, depsOf(w), nil).Live != nil {
		t.Error("RegisterIntent without a cache factory set a cache")
	}
	var routes []string
	_ = chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes = append(routes, method+" "+route)
		return nil
	})
	sort.Strings(routes)
	want := []string{"DELETE " + miBase + "{plural}/{namespace}/{name}", "PUT " + miBase + "{plural}/{namespace}/{name}"}
	if !slices.Equal(routes, want) {
		t.Fatalf("routes %v, want %v", routes, want)
	}
	call := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, miBase+"maintenancewindows/catalyst-infra/nightly", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, owner))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	// A cache that is not running yet is no cache, never a typed nil that
	// reads as a cache holding nothing.
	if rec := call(http.MethodPut, miWindow); rec.Code != http.StatusServiceUnavailable || errCode(t, rec) != "region-not-read" || rec.Header().Get("Retry-After") == "" || len(w.Commits()) != 0 {
		t.Fatalf("PUT before the cache runs = %d %s, %d commits, want 503 region-not-read with Retry-After and no commit", rec.Code, rec.Body, len(w.Commits()))
	}
	in.Live = emptyLive
	if rec := call(http.MethodPut, miWindow); rec.Code != http.StatusAccepted || miDoc(t, w, mopsFile("beta", "maintenancewindows", "nightly")) == nil {
		t.Errorf("PUT = %d %s, want 202 and the window written", rec.Code, rec.Body)
	}
	if rec := call(http.MethodDelete, ""); rec.Code != http.StatusAccepted || miDoc(t, w, mopsFile("beta", "maintenancewindows", "nightly")) != nil {
		t.Errorf("DELETE = %d %s, want 202 and the window removed", rec.Code, rec.Body)
	}
}

// committable: the intent library embeds a schema of the kind. A kind it
// embeds none of is refused 422 schema-invalid before any
// CEL rule runs, so its rules are held when its schema is embedded.
func committable(kind string) bool {
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": IntentAPIVersion, "kind": kind,
		"metadata": map[string]any{"name": "x", "namespace": "catalyst-infra"}}}
	for _, e := range intent.Validate(obj) {
		if e.Field == "apiVersion" && strings.HasPrefix(e.Detail, "no schema is embedded") {
			return false
		}
	}
	return true
}

// TestIntentCELRulesAreTheCRDs holds celRules and listRules to the
// x-kubernetes-validations and x-kubernetes-list-type of the machine kinds'
// CRDs, both ways: a rule the CRDs add and the routes do not run would let a
// commit through that Flux then refuses for the whole region.
func TestIntentCELRulesAreTheCRDs(t *testing.T) {
	crds := miCRDs(t)
	var gotCEL, gotList []string
	var walk func(kind, p string, node map[string]any)
	walk = func(kind, p string, node map[string]any) {
		under := p == "spec" || strings.HasPrefix(p, "spec.") || strings.HasPrefix(p, "spec[")
		for _, v := range asList(node["x-kubernetes-validations"]) {
			m := asMap(v)
			if !under {
				t.Errorf("%s: the rule %v at %q is outside spec, which the routes check", kind, m["rule"], p)
				continue
			}
			gotCEL = append(gotCEL, kind+" "+p+" | "+m["rule"].(string)+" | "+m["message"].(string))
		}
		if lt, _ := node["x-kubernetes-list-type"].(string); lt != "" && lt != "atomic" && under {
			var keys []string
			for _, k := range asList(node["x-kubernetes-list-map-keys"]) {
				keys = append(keys, k.(string))
			}
			gotList = append(gotList, kind+" "+p+" "+lt+" "+strings.Join(keys, ","))
		}
		join := func(name string) string {
			if p == "" {
				return name
			}
			return p + "." + name
		}
		for name, child := range asMap(node["properties"]) {
			walk(kind, join(name), asMap(child))
		}
		if items := asMap(node["items"]); items != nil {
			walk(kind, p+"[]", items)
		}
		if more := asMap(node["additionalProperties"]); more != nil {
			walk(kind, p+"{}", more)
		}
	}
	version := strings.TrimPrefix(IntentAPIVersion, "machines.openova.io/")
	for plural, kind := range IntentKinds {
		crd, ok := crds[plural]
		if !ok {
			t.Errorf("no CRD of the plural %s", plural)
			continue
		}
		if !committable(kind) {
			continue // the route refuses it at Validate: none of its rules is reached
		}
		versions, _, _ := unstructured.NestedSlice(crd, "spec", "versions")
		for _, v := range versions {
			if asMap(v)["name"] == version {
				walk(kind, "", asMap(asMap(asMap(v)["schema"])["openAPIV3Schema"]))
			}
		}
	}
	var wantCEL, wantList []string
	for _, c := range celRules {
		wantCEL = append(wantCEL, c.kind+" "+c.path+" | "+c.rule+" | "+c.message)
		if c.transition != strings.Contains(c.rule, "oldSelf") {
			t.Errorf("%s %s: transition %v for the rule %q", c.kind, c.path, c.transition, c.rule)
		}
	}
	for _, l := range listRules {
		wantList = append(wantList, l.kind+" "+l.path+" "+l.listType+" "+strings.Join(l.keys, ","))
	}
	for _, s := range [][]string{gotCEL, wantCEL, gotList, wantList} {
		sort.Strings(s)
	}
	if len(gotCEL) == 0 || !slices.Equal(gotCEL, wantCEL) {
		t.Errorf("the CRDs' rules:\n%s\ncelRules:\n%s", strings.Join(gotCEL, "\n"), strings.Join(wantCEL, "\n"))
	}
	if len(gotList) == 0 || !slices.Equal(gotList, wantList) {
		t.Errorf("the CRDs' list types:\n%s\nlistRules:\n%s", strings.Join(gotList, "\n"), strings.Join(wantList, "\n"))
	}
}

// TestIntentCRDRules: an object the CRD's rules refuse is refused before the
// commit, so Flux never meets it in a region folder.
func TestIntentCRDRules(t *testing.T) {
	cases := []struct {
		name, plural, body, want string
	}{
		{"a span shorter than 30m", "maintenancewindows", `{"timeZone":"UTC","spans":[{"days":["mo"],"start":"02:00","duration":"10m"}]}`, "duration is from 30m to 24h"},
		{"a span longer than 24h", "maintenancewindows", `{"timeZone":"UTC","spans":[{"days":["mo"],"start":"02:00","duration":"25h"}]}`, "duration is from 30m to 24h"},
		{"a freeze that ends before it starts", "maintenancewindows", `{"timeZone":"UTC","spans":[{"days":["mo"],"start":"02:00","duration":"2h"}],"freezes":[{"from":"2027-01-02T00:00:00Z","to":"2027-01-01T00:00:00Z","reason":"year end"}]}`, "a freeze ends after it starts"},
		{"a day twice", "maintenancewindows", `{"timeZone":"UTC","spans":[{"days":["mo","mo"],"start":"02:00","duration":"2h"}]}`, "Duplicate value"},
		{"hardening without a baseline", "scanpolicies", `{"machineSelector":{"matchLabels":{"a":"b"}},"profiles":["hardening"]}`, "spec.hardeningBaselineRef is required when spec.profiles contains hardening"},
		{"an empty machine selector", "patchpolicies", `{"machineSelector":{},"windowRef":{"name":"nightly"},"rings":[{"name":"r1","matchLabels":{"machines.openova.io/ring":"r1"}}]}`, "an empty machineSelector is refused; a PatchPolicy states what it selects"},
		{"machines of class node", "patchpolicies", `{"machineSelector":{"matchLabels":{"machines.openova.io/class":"node"}},"windowRef":{"name":"nightly"},"rings":[{"name":"r1","matchLabels":{"machines.openova.io/ring":"r1"}}]}`, "a PatchPolicy cannot select machines of class node"},
		{"approval without approvers", "patchpolicies", `{"machineSelector":{"matchLabels":{"a":"b"}},"windowRef":{"name":"nightly"},"rings":[{"name":"r1","matchLabels":{"machines.openova.io/ring":"r1"}}],"approval":{"required":true}}`, "approvers is required when approval is required"},
		{"all with another classification", "patchpolicies", `{"machineSelector":{"matchLabels":{"a":"b"}},"windowRef":{"name":"nightly"},"rings":[{"name":"r1","matchLabels":{"machines.openova.io/ring":"r1"}}],"classifications":["all","security"]}`, "all stands alone"},
		{"a path on a tcp check", "patchpolicies", `{"machineSelector":{"matchLabels":{"a":"b"}},"windowRef":{"name":"nightly"},"rings":[{"name":"r1","matchLabels":{"machines.openova.io/ring":"r1"}}],"healthChecks":[{"type":"tcp","port":22,"path":"/x"}]}`, "path and expectStatus are for a check of type http only"},
		{"a ring name twice", "patchpolicies", `{"machineSelector":{"matchLabels":{"a":"b"}},"windowRef":{"name":"nightly"},"rings":[{"name":"r1","matchLabels":{"machines.openova.io/ring":"r1"}},{"name":"r1","matchLabels":{"machines.openova.io/ring":"r2"}}]}`, "ring names are unique"},
		{"a cloud account without a provider", "machinesources", `{"type":"cloud-account"}`, "a source of type cloud-account needs spec.provider and spec.cloudRegion"},
		{"an operating system twice", "hardeningbaselines", `{"content":{"source":"complianceascode","release":"0.1.82"},"profiles":[{"osFamily":"ubuntu","osVersion":"24.04","profileId":"xccdf_org.ssgproject.content_profile_cis"},{"osFamily":"ubuntu","osVersion":"24.04","profileId":"xccdf_org.ssgproject.content_profile_stig"}]}`, "Duplicate value"},
		{"a source whose type changes", "machinesources", `{"type":"nodes"}`, "spec.type is immutable"},
		{"a declared source with a hypervisor", "machinesources", `{"type":"declared","hypervisor":{"provider":"vc1"}}`, "spec.hypervisor is for a source of type hypervisor only"},
		{"a cloud-account source with a hypervisor", "machinesources", `{"type":"cloud-account","provider":"p1","cloudRegion":"r1","hypervisor":{"provider":"vc1"}}`, "spec.hypervisor is for a source of type hypervisor only"},
		{"a hypervisor source without its provider", "machinesources", `{"type":"hypervisor"}`, "a source of type hypervisor needs spec.hypervisor.provider"},
		{"a hypervisor source whose provider changes", "machinesources", `{"type":"hypervisor","hypervisor":{"provider":"vc2"}}`, "spec.hypervisor.provider is immutable"},
		{"a test of machines of class node", "testscopes", `{"machineSelector":{"matchLabels":{"machines.openova.io/class":"node"}},"profiles":["web-passive"],"windowRef":{"name":"nightly"},"expiresAt":"2027-01-01T00:00:00Z","approvers":["approver@example.com"]}`, "a TestScope cannot select machines of class node"},
		{"a test of an empty machine selector", "testscopes", `{"machineSelector":{},"profiles":["web-passive"],"windowRef":{"name":"nightly"},"expiresAt":"2027-01-01T00:00:00Z","approvers":["approver@example.com"]}`, "an empty machineSelector is refused; a TestScope states what it selects"},
		{"a test of the SSH port", "testscopes", `{"machineSelector":{"matchLabels":{"a":"b"}},"profiles":["web-passive"],"windowRef":{"name":"nightly"},"expiresAt":"2027-01-01T00:00:00Z","approvers":["approver@example.com"],"ports":[443,22]}`, "a TestScope never allows the SSH port 22"},
		{"a test of the port of the secrets store", "testscopes", `{"machineSelector":{"matchLabels":{"a":"b"}},"profiles":["web-passive"],"windowRef":{"name":"nightly"},"expiresAt":"2027-01-01T00:00:00Z","approvers":["approver@example.com"],"ports":[8200]}`, "a TestScope never allows the port 8200 of the secrets store OpenBao"},
		{"a test without a time limit", "testscopes", `{"machineSelector":{"matchLabels":{"a":"b"}},"profiles":["web-passive"],"windowRef":{"name":"nightly"},"expiresAt":"2027-01-01T00:00:00Z","approvers":["approver@example.com"],"maxRunDuration":"0s"}`, "maxRunDuration is more than zero and at most 4h"},
		{"a test longer than 4h", "testscopes", `{"machineSelector":{"matchLabels":{"a":"b"}},"profiles":["web-passive"],"windowRef":{"name":"nightly"},"expiresAt":"2027-01-01T00:00:00Z","approvers":["approver@example.com"],"maxRunDuration":"5h"}`, "maxRunDuration is more than zero and at most 4h"},
		{"a test profile twice", "testscopes", `{"machineSelector":{"matchLabels":{"a":"b"}},"profiles":["web-passive","web-passive"],"windowRef":{"name":"nightly"},"expiresAt":"2027-01-01T00:00:00Z","approvers":["approver@example.com"]}`, "Duplicate value"},
		{"a worker of another machine", "machineworkers", `{"machineRef":{"namespace":"catalyst-infra","name":"rack-8"}}`, "spec.machineRef.name is immutable"},
		{"a worker of a machine elsewhere", "machineworkers", `{"machineRef":{"namespace":"other","name":"rack-7"}}`, "spec.machineRef.namespace is immutable"},
	}
	// The spec of the source lab that the region folder holds before the PUT.
	held := map[string]string{
		"a cloud-account source with a hypervisor":   "  type: cloud-account\n  provider: p1\n  cloudRegion: r1\n",
		"a hypervisor source without its provider":   "  type: hypervisor\n  hypervisor:\n    provider: vc1\n",
		"a hypervisor source whose provider changes": "  type: hypervisor\n  hypervisor:\n    provider: vc1\n",
	}
	hit := map[string]bool{}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := fleet(t, "")
			spec := held[c.name]
			if spec == "" {
				spec = "  type: declared\n"
			}
			w.Put(FleetRepo, mopsFile("alpha", "machinesources", "lab"), []byte("apiVersion: machines.openova.io/v1alpha1\nkind: MachineSource\nmetadata:\n  name: lab\n  namespace: catalyst-infra\nspec:\n"+spec))
			w.Put(FleetRepo, mopsFile("alpha", "machineworkers", "lab"), []byte("apiVersion: machines.openova.io/v1alpha1\nkind: MachineWorker\nmetadata:\n  name: lab\n  namespace: catalyst-infra\nspec:\n  machineRef:\n    namespace: catalyst-infra\n    name: rack-7\n"))
			for _, region := range []string{"alpha", "beta"} {
				w.Put(FleetRepo, mopsFile(region, "maintenancewindows", "nightly"), miWindowFile("nightly"))
			}
			name := "x"
			if c.plural == "machinesources" || c.plural == "machineworkers" {
				name = "lab"
			}
			rec := miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodPut, miBase+c.plural+"/catalyst-infra/"+name, c.body, owner, nil)
			if rec.Code != http.StatusUnprocessableEntity || errCode(t, rec) != "schema-invalid" || !strings.Contains(rec.Body.String(), c.want) {
				t.Fatalf("PUT = %d %s, want 422 schema-invalid naming %q", rec.Code, rec.Body, c.want)
			}
			if n := len(w.Commits()); n != 0 {
				t.Errorf("%d commits of an object the CRD refuses", n)
			}
			hit[c.want] = true
		})
	}
	// The reserved label keys are refused before (TestIntentReservedLabelKeys);
	// the rule itself holds here.
	doc := miJSON(t, `{"kind":"MachineSource","spec":{"type":"declared","labelRules":[{"labels":{"machines.openova.io/class":"vm"}}]}}`)
	if errs := crdRules(doc, nil); len(errs) != 1 || !strings.Contains(errs[0].Error(), "a label rule may set only") {
		t.Errorf("crdRules of a reserved label = %v", errs)
	}
	hit["a label rule may set only machines.openova.io/ring and machines.openova.io/exposure of the group machines.openova.io/"] = true
	// The hypervisor rules admit what they must: a hypervisor source with its
	// provider, unchanged, and a source of another type without spec.hypervisor.
	for _, spec := range []string{`{"type":"hypervisor","hypervisor":{"provider":"vc1"}}`, `{"type":"declared"}`} {
		doc := miJSON(t, `{"kind":"MachineSource","spec":`+spec+`}`)
		if errs := crdRules(doc, []map[string]any{doc}); len(errs) != 0 {
			t.Errorf("crdRules of %s = %v, want none", spec, errs)
		}
	}
	for _, c := range celRules {
		if !hit[c.message] {
			t.Errorf("no case refuses by the rule %q", c.message)
		}
	}
}

func TestIntentPutIfMatchEveryRegion(t *testing.T) {
	path := miBase + "maintenancewindows/catalyst-infra/nightly"
	longer := strings.Replace(miWindow, `"2h"`, `"3h"`, 1)

	// An add (If-Match absent) whose name a region folder holds already.
	w := fleet(t, "")
	w.Put(FleetRepo, mopsFile("beta", "maintenancewindows", "nightly"), miWindowFile("nightly"))
	rec := miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodPut, path, miWindow, owner, map[string]string{"If-Match": gitwrite.AbsentSHA})
	if rec.Code != http.StatusConflict || errCode(t, rec) != "conflict" || len(w.Commits()) != 0 {
		t.Errorf("an add of a name beta holds = %d %s, want 409 conflict and no commit", rec.Code, rec.Body)
	}

	// An edit of a version committed and not yet applied: the change-id the
	// editor read is the one before the last commit.
	w = fleet(t, "")
	in := &Intent{Deps: depsOf(w), Live: emptyLive}
	rec = miServe(t, in, http.MethodPut, path, miWindow, owner, map[string]string{"If-Match": gitwrite.AbsentSHA})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("add = %d %s", rec.Code, rec.Body)
	}
	read := miBody(t, rec)["changeId"].(string)
	rec = miServe(t, in, http.MethodPut, path, longer, owner, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("second PUT = %d %s", rec.Code, rec.Body)
	}
	last := miBody(t, rec)["changeId"].(string)
	rec = miServe(t, in, http.MethodPut, path, miWindow, owner, map[string]string{"If-Match": `"` + read + `"`})
	if rec.Code != http.StatusConflict || errCode(t, rec) != "conflict" || len(w.Commits()) != 2 {
		t.Fatalf("an edit of the version before the unapplied commit = %d %s, want 409 conflict", rec.Code, rec.Body)
	}
	rec = miServe(t, in, http.MethodPut, path, miWindow, owner, map[string]string{"If-Match": `"` + last + `"`})
	if rec.Code != http.StatusAccepted || len(w.Commits()) != 3 {
		t.Fatalf("an edit of the last committed version = %d %s, want 202", rec.Code, rec.Body)
	}

	// A region folder added since: the edit of alpha's copy writes beta too.
	w = fleet(t, "")
	w.Put(FleetRepo, mopsFile("alpha", "maintenancewindows", "nightly"), miWindowFile("nightly"))
	_, sha, err := w.Read(context.Background(), gitwrite.Catalog(), FleetRepo, mopsFile("alpha", "maintenancewindows", "nightly"))
	if err != nil {
		t.Fatal(err)
	}
	rec = miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodPut, path, longer, owner, map[string]string{"If-Match": `"` + sha + `"`})
	if rec.Code != http.StatusAccepted || miDoc(t, w, mopsFile("beta", "maintenancewindows", "nightly")) == nil {
		t.Errorf("an edit with a region added since = %d %s, want 202 and beta written", rec.Code, rec.Body)
	}
}

func TestIntentPutReferenceMissingInARegion(t *testing.T) {
	w := fleet(t, "")
	w.Put(FleetRepo, mopsFile("alpha", "maintenancewindows", "nightly"), miWindowFile("nightly"))
	rec := miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodPut, miBase+"patchpolicies/catalyst-infra/p", miPatch, owner, nil)
	got, _ := json.Marshal(miBody(t, rec)["regions"])
	if rec.Code != http.StatusUnprocessableEntity || errCode(t, rec) != "reference-missing" || string(got) != `["beta"]` || len(w.Commits()) != 0 {
		t.Errorf("PUT naming a window beta lacks = %d %s, want 422 reference-missing for beta", rec.Code, rec.Body)
	}
	w.Put(FleetRepo, mopsFile("beta", "maintenancewindows", "nightly"), miWindowFile("nightly"))
	rec = miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodPut, miBase+"patchpolicies/catalyst-infra/p", miPatch, owner, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("PUT naming a window both regions hold = %d %s", rec.Code, rec.Body)
	}
	paths := w.Commits()[0].Paths
	sort.Strings(paths)
	want := []string{mopsFile("alpha", "maintenancewindows", "nightly"), mopsFile("alpha", "patchpolicies", "p"), mopsFile("beta", "maintenancewindows", "nightly"), mopsFile("beta", "patchpolicies", "p")}
	if !slices.Equal(paths, want) {
		t.Errorf("commit paths %v, want the policy and the window it names in each region", paths)
	}
}

// raceGit is the fake whose next commit first runs before: another request
// that commits between this request's reads and its commit.
type raceGit struct {
	*fake.Writer
	before func()
}

func (g *raceGit) Commit(ctx context.Context, ch gitwrite.Change) (gitwrite.Result, error) {
	if f := g.before; f != nil {
		g.before = nil
		f()
	}
	return g.Writer.Commit(ctx, ch)
}

func TestIntentReferenceRace(t *testing.T) {
	window := miBase + "maintenancewindows/catalyst-infra/nightly"
	policy := miBase + "patchpolicies/catalyst-infra/p"
	seed := func(t *testing.T) *fake.Writer {
		w := fleet(t, "")
		for _, region := range []string{"alpha", "beta"} {
			w.Put(FleetRepo, mopsFile(region, "maintenancewindows", "nightly"), miWindowFile("nightly"))
		}
		return w
	}
	t.Run("a policy set while the window is removed", func(t *testing.T) {
		w := seed(t)
		g := &raceGit{Writer: w, before: func() {
			if rec := miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodPut, policy, miPatch, owner, nil); rec.Code != http.StatusAccepted {
				t.Errorf("racing PUT = %d %s", rec.Code, rec.Body)
			}
		}}
		rec := miServe(t, &Intent{Deps: depsOf(g), Live: emptyLive}, http.MethodDelete, window, "", owner, nil)
		if rec.Code != http.StatusConflict || errCode(t, rec) != "conflict" || len(w.Commits()) != 1 {
			t.Fatalf("DELETE = %d %s with %d commits, want 409 conflict after the PUT's commit", rec.Code, rec.Body, len(w.Commits()))
		}
		for _, region := range []string{"alpha", "beta"} {
			if miDoc(t, w, mopsFile(region, "maintenancewindows", "nightly")) == nil {
				t.Errorf("%s lost the window a policy names", region)
			}
		}
	})
	t.Run("the window removed while a policy is set", func(t *testing.T) {
		w := seed(t)
		g := &raceGit{Writer: w, before: func() {
			if rec := miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodDelete, window, "", owner, nil); rec.Code != http.StatusAccepted {
				t.Errorf("racing DELETE = %d %s", rec.Code, rec.Body)
			}
		}}
		rec := miServe(t, &Intent{Deps: depsOf(g), Live: emptyLive}, http.MethodPut, policy, miPatch, owner, nil)
		if rec.Code != http.StatusConflict || errCode(t, rec) != "conflict" || len(w.Commits()) != 1 {
			t.Fatalf("PUT = %d %s with %d commits, want 409 conflict after the DELETE's commit", rec.Code, rec.Body, len(w.Commits()))
		}
		if miDoc(t, w, mopsFile("alpha", "patchpolicies", "p")) != nil {
			t.Error("a policy naming a removed window was committed")
		}
	})
}

func TestIntentDeleteIfMatchOfNothing(t *testing.T) {
	w := fleet(t, "")
	rec := miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodDelete, miBase+"scanpolicies/catalyst-infra/weekly", "", owner, map[string]string{"If-Match": `"0123456789abcdef0123456789abcdef01234567"`})
	if rec.Code != http.StatusNotFound || errCode(t, rec) != "not-found" || len(w.Commits()) != 0 {
		t.Errorf("DELETE with If-Match of an object no region holds = %d %s, want 404 not-found", rec.Code, rec.Body)
	}
}

// miSourceFile is a source's file of the type typ, as a region folder holds it.
func miSourceFile(name, typ string) []byte {
	spec := "  type: " + typ + "\n"
	if typ == "cloud-account" {
		spec += "  provider: huawei\n  cloudRegion: me-east-215-a\n"
	}
	return []byte("apiVersion: machines.openova.io/v1alpha1\nkind: MachineSource\nmetadata:\n  name: " + name + "\n  namespace: catalyst-infra\nspec:\n" + spec)
}

const miCloudSource = `{"type":"cloud-account","provider":"huawei","cloudRegion":"me-east-215-a"}`

// holding is the cache of the two clusters with the objects of items.
func holding(items map[string][]*unstructured.Unstructured) func() counter {
	return func() counter { return liveStub{clusters: miClusters, items: items} }
}

// TestIntentAddWhileARegionStillRemoves: a name whose file left every region
// folder is not free while a region cluster still holds the object, since the
// add would reach that cluster as a change of an immutable field and fail the
// dry-run of the whole region Kustomization.
func TestIntentAddWhileARegionStillRemoves(t *testing.T) {
	path := miBase + "machinesources/catalyst-infra/lab"
	w := fleet(t, "")
	for _, region := range []string{"alpha", "beta"} {
		w.Put(FleetRepo, mopsFile(region, "machinesources", "lab"), miSourceFile("lab", "declared"))
	}
	// Whatever the region folders hold: with a folder's copy as well, the add
	// of an object that exists is If-Match's 409 conflict, before the rule
	// against the live object of the other type.
	applied := holding(map[string][]*unstructured.Unstructured{"t1-alpha": {liveSource("lab", "declared")}, "t1-beta": {liveSource("lab", "declared")}})
	if rec := miServe(t, &Intent{Deps: depsOf(w), Live: applied}, http.MethodPut, path, miCloudSource, owner, map[string]string{"If-Match": gitwrite.AbsentSHA}); rec.Code != http.StatusConflict || errCode(t, rec) != "conflict" || len(w.Commits()) != 0 {
		t.Fatalf("PUT If-Match absent of a source the folders and clusters hold = %d %s with %d commits, want 409 conflict and no commit", rec.Code, rec.Body, len(w.Commits()))
	}
	if rec := miServe(t, &Intent{Deps: depsOf(w), Live: emptyLive}, http.MethodDelete, path, "", owner, nil); rec.Code != http.StatusAccepted || len(w.Commits()) != 1 {
		t.Fatalf("DELETE = %d %s with %d commits, want 202 and one commit", rec.Code, rec.Body, len(w.Commits()))
	}
	removing := holding(map[string][]*unstructured.Unstructured{"t1-beta": {liveSource("lab", "declared")}})
	for _, header := range []map[string]string{{"If-Match": gitwrite.AbsentSHA}, nil} {
		rec := miServe(t, &Intent{Deps: depsOf(w), Live: removing}, http.MethodPut, path, miCloudSource, owner, header)
		body := miBody(t, rec)
		detail, _ := body["detail"].(string)
		if rec.Code != http.StatusConflict || body["error"] != "still-removing" || body["region"] != "t1-beta" ||
			detail != "the earlier MachineSource catalyst-infra/lab of this name is still being removed in region t1-beta; try again when it is gone" {
			t.Fatalf("PUT with %v while t1-beta still holds the source = %d %s, want 409 still-removing naming t1-beta", header, rec.Code, rec.Body)
		}
		if n := len(w.Commits()); n != 1 {
			t.Fatalf("%d commits, want only the DELETE's", n)
		}
		for _, region := range []string{"alpha", "beta"} {
			if miDoc(t, w, mopsFile(region, "machinesources", "lab")) != nil {
				t.Errorf("the refused add wrote the source in %s", region)
			}
		}
	}
	// Once every region dropped it, what the clusters still hold under another
	// name, or under this name in another namespace, leaves the name free.
	elsewhere := liveSource("lab", "declared")
	elsewhere.SetNamespace("catalyst-lab")
	dropped := holding(map[string][]*unstructured.Unstructured{"t1-alpha": {liveSource("rack-7", "declared")}, "t1-beta": {elsewhere}})
	rec := miServe(t, &Intent{Deps: depsOf(w), Live: dropped}, http.MethodPut, path, miCloudSource, owner, map[string]string{"If-Match": gitwrite.AbsentSHA})
	if rec.Code != http.StatusAccepted || len(w.Commits()) != 2 {
		t.Fatalf("PUT once every region dropped the source = %d %s with %d commits, want 202 and a second commit", rec.Code, rec.Body, len(w.Commits()))
	}
	for _, region := range []string{"alpha", "beta"} {
		if typ, _, _ := unstructured.NestedString(miDoc(t, w, mopsFile(region, "machinesources", "lab")), "spec", "type"); typ != "cloud-account" {
			t.Errorf("%s holds a source of type %q, want cloud-account", region, typ)
		}
	}
}

// TestIntentEditTransitionAgainstTheLiveObject: the transition rules of the
// CRD take the object a region cluster holds as oldSelf, as its API server
// does, not only the copy of the region folders.
func TestIntentEditTransitionAgainstTheLiveObject(t *testing.T) {
	path := miBase + "machinesources/catalyst-infra/lab"
	edit := `{"type":"cloud-account","provider":"huawei","cloudRegion":"me-east-215-a","suspended":true}`
	w := fleet(t, "")
	for _, region := range []string{"alpha", "beta"} {
		w.Put(FleetRepo, mopsFile(region, "machinesources", "lab"), miSourceFile("lab", "cloud-account"))
	}
	stale := holding(map[string][]*unstructured.Unstructured{"t1-alpha": {liveSource("lab", "cloud-account")}, "t1-beta": {liveSource("lab", "declared")}})
	rec := miServe(t, &Intent{Deps: depsOf(w), Live: stale}, http.MethodPut, path, edit, owner, nil)
	if rec.Code != http.StatusUnprocessableEntity || errCode(t, rec) != "schema-invalid" || !strings.Contains(rec.Body.String(), "spec.type is immutable") || len(w.Commits()) != 0 {
		t.Fatalf("PUT against a live source of another type = %d %s with %d commits, want 422 spec.type is immutable and no commit", rec.Code, rec.Body, len(w.Commits()))
	}
	applied := holding(map[string][]*unstructured.Unstructured{"t1-alpha": {liveSource("lab", "cloud-account")}, "t1-beta": {liveSource("lab", "cloud-account")}})
	rec = miServe(t, &Intent{Deps: depsOf(w), Live: applied}, http.MethodPut, path, edit, owner, nil)
	if rec.Code != http.StatusAccepted || len(w.Commits()) != 1 {
		t.Fatalf("PUT against live sources of the same type = %d %s with %d commits, want 202 and one commit", rec.Code, rec.Body, len(w.Commits()))
	}
}

// TestIntentRegionNotRead: a read of the region clusters that does not cover
// every region folder is no answer that the name is free.
func TestIntentRegionNotRead(t *testing.T) {
	stub := func(s liveStub) func() counter { return func() counter { return s } }
	cases := []struct {
		name string
		live func() counter
	}{
		{"no cache", nil},
		{"a cache that is not running", func() counter { return nil }},
		{"a kind not synced on one cluster", stub(liveStub{clusters: miClusters, unsynced: map[string]string{"t1-beta": "machinesource"}})},
		{"one cluster for two region folders", stub(liveStub{clusters: miClusters[:1]})},
		{"a list that fails on one cluster", stub(liveStub{clusters: miClusters, listErr: map[string]error{"t1-beta": errors.New("connection refused")}})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := fleet(t, "")
			for _, region := range []string{"alpha", "beta"} {
				w.Put(FleetRepo, mopsFile(region, "machinesources", "lab"), miSourceFile("lab", "declared"))
			}
			for _, put := range []struct{ what, path, body string }{
				{"an add", miBase + "machinesources/catalyst-infra/rack-7", miSource},
				{"an edit of a kind with a transition rule", miBase + "machinesources/catalyst-infra/lab", `{"type":"declared","suspended":true}`},
			} {
				rec := miServe(t, &Intent{Deps: depsOf(w), Live: c.live}, http.MethodPut, put.path, put.body, owner, nil)
				if rec.Code != http.StatusServiceUnavailable || errCode(t, rec) != "region-not-read" || rec.Header().Get("Retry-After") != "5" {
					t.Errorf("%s = %d %s Retry-After %q, want 503 region-not-read with Retry-After 5", put.what, rec.Code, rec.Body, rec.Header().Get("Retry-After"))
				}
			}
			if n := len(w.Commits()); n != 0 {
				t.Errorf("%d commits without a read of every region", n)
			}
		})
	}
	// An edit of a kind without a transition rule does not read the clusters.
	w := fleet(t, "")
	for _, region := range []string{"alpha", "beta"} {
		w.Put(FleetRepo, mopsFile(region, "maintenancewindows", "nightly"), miWindowFile("nightly"))
	}
	longer := strings.Replace(miWindow, `"2h"`, `"3h"`, 1)
	if rec := miServe(t, &Intent{Deps: depsOf(w)}, http.MethodPut, miBase+"maintenancewindows/catalyst-infra/nightly", longer, owner, nil); rec.Code != http.StatusAccepted || len(w.Commits()) != 1 {
		t.Errorf("an edit of a window without a cache = %d %s, want 202 and one commit", rec.Code, rec.Body)
	}
}

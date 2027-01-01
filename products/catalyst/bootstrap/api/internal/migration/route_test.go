package migration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
)

const (
	testFQDN    = "sov.example.test"
	testCluster = "c1"
	testEmail   = "jane@example.org"
	// repoRoot is the repository root, from this package's folder.
	repoRoot = "../../../../../.."
	// examplesFile holds the worked example of the vm-migration API.
	examplesFile = "products/vm-migration/api/v1alpha1/testdata/examples.yaml"
	// waveExampleFile holds the worked example of a MigrationWave.
	waveExampleFile = "products/vm-migration/api/v1alpha1/testdata/migrationwave.yaml"
	offered         = "example.xlarge.8"
)

var (
	adminSession  = &auth.Claims{Email: testEmail, Tier: "admin"}
	ownerSession  = &auth.Claims{Email: "omar@example.org", Tier: "owner"}
	viewerSession = &auth.Claims{Email: "vera@example.org", Tier: "viewer"}
)

// liveCache is an in-memory informer cache, keyed by the lower-case kind.
type liveCache struct {
	mu       sync.Mutex
	objects  map[string]*unstructured.Unstructured
	watchers map[string][]chan intent.CacheEvent
}

func newLiveCache() *liveCache {
	return &liveCache{objects: map[string]*unstructured.Unstructured{}, watchers: map[string][]chan intent.CacheEvent{}}
}

func liveKey(cluster, kind, ns, name string) string {
	return cluster + "|" + kind + "|" + ns + "|" + name
}

func (c *liveCache) Get(clusterID, kind, namespace, name string) *unstructured.Unstructured {
	c.mu.Lock()
	defer c.mu.Unlock()
	if o, ok := c.objects[liveKey(clusterID, kind, namespace, name)]; ok {
		return o.DeepCopy()
	}
	return nil
}

func (c *liveCache) Watch(clusterID, kind string) (<-chan intent.CacheEvent, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan intent.CacheEvent, 16)
	k := clusterID + "|" + kind
	c.watchers[k] = append(c.watchers[k], ch)
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			list := c.watchers[k]
			for i, w := range list {
				if w == ch {
					c.watchers[k] = append(list[:i], list[i+1:]...)
					break
				}
			}
			close(ch)
		})
	}
}

// set puts obj in the cache and sends its event.
func (c *liveCache) set(obj *unstructured.Unstructured) {
	c.mu.Lock()
	defer c.mu.Unlock()
	kind := strings.ToLower(obj.GetKind())
	c.objects[liveKey(testCluster, kind, obj.GetNamespace(), obj.GetName())] = obj.DeepCopy()
	for _, ch := range c.watchers[testCluster+"|"+kind] {
		select {
		case ch <- intent.CacheEvent{Type: "MODIFIED", Object: obj.DeepCopy()}:
		default:
		}
	}
}

// fakeVault is an in-memory OpenBao that stores each path once.
type fakeVault struct {
	mu     sync.Mutex
	stored map[string]map[string]string
	err    error
}

func (v *fakeVault) Store(_ context.Context, p string, data map[string]string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.err != nil {
		return v.err
	}
	if _, ok := v.stored[p]; ok {
		return modelkeys.ErrExists
	}
	v.stored[p] = data
	return nil
}

func (v *fakeVault) Erase(_ context.Context, p string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.stored, p)
	return nil
}

// env is a Route on a fake Git, a fake cache and a fake OpenBao.
type env struct {
	git     *fake.Writer
	cache   *liveCache
	vault   *fakeVault
	logs    *bytes.Buffer
	flavors func(context.Context) ([]string, error)
	rt      *Route
	mux     chi.Router
}

func newEnv(t *testing.T) *env {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	e := &env{
		git:   w,
		cache: newLiveCache(),
		vault: &fakeVault{stored: map[string]map[string]string{}},
		logs:  &bytes.Buffer{},
		flavors: func(context.Context) ([]string, error) {
			return []string{"example.large.4", offered}, nil
		},
	}
	e.rt = &Route{
		Log:   slog.New(slog.NewTextHandler(e.logs, nil)),
		Deps:  func() (intent.Deps, error) { return e.deps(), nil },
		Vault: e.vault,
	}
	e.mux = chi.NewRouter()
	e.rt.Register(e.mux)
	return e
}

func (e *env) deps() intent.Deps {
	return intent.Deps{Git: e.git, Cache: e.cache, ClusterID: testCluster, FQDN: testFQDN, SyncWait: time.Millisecond, MachineFlavors: e.flavors}
}

// answer is a route's answer.
type answer struct {
	code   int
	header http.Header
	raw    string
	body   map[string]any
}

func (a answer) errCode() string {
	s, _ := a.body["error"].(string)
	return s
}

// call sends method target with body (nil, a string or a value sent as
// JSON) for session c (nil: none) and the header pairs hdr.
func (e *env) call(t *testing.T, c *auth.Claims, method, target string, body any, hdr ...string) answer {
	t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		j, err := json.Marshal(b)
		if err != nil {
			t.Fatalf("marshal the body: %v", err)
		}
		rd = bytes.NewReader(j)
	}
	req := httptest.NewRequest(method, target, rd)
	if c != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, c))
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	a := answer{code: rec.Code, header: rec.Header(), raw: rec.Body.String()}
	if strings.HasPrefix(strings.TrimSpace(a.raw), "{") {
		if err := json.Unmarshal(rec.Body.Bytes(), &a.body); err != nil {
			t.Fatalf("%s %s answered a body that is not JSON: %v: %s", method, target, err, a.raw)
		}
	}
	return a
}

// want fails the test unless a has code and error errCode ("" for none).
func want(t *testing.T, a answer, code int, errCode string) {
	t.Helper()
	if a.code != code || a.errCode() != errCode {
		t.Fatalf("answer %d %q, want %d %q: %s", a.code, a.errCode(), code, errCode, a.raw)
	}
}

// example returns a copy of the object of kind of the worked example.
func example(t *testing.T, kind string) map[string]any {
	t.Helper()
	file := examplesFile
	if kind == migrationWave.Name {
		file = waveExampleFile
	}
	raw, err := fs.ReadFile(os.DirFS(repoRoot), file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var o map[string]any
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		if o["kind"] == kind {
			return o
		}
	}
	t.Fatalf("%s holds no %s", file, kind)
	return nil
}

// spec returns the spec of the example of kind.
func spec(t *testing.T, kind string) map[string]any {
	t.Helper()
	s, _ := example(t, kind)["spec"].(map[string]any)
	return s
}

// file reads the object at the path of name of kind k from Git.
func (e *env) file(t *testing.T, k Kind, name string) (*unstructured.Unstructured, string) {
	t.Helper()
	raw, sha, err := e.git.Read(context.Background(), gitwrite.FleetIntent(testFQDN), intent.OfferRepo, Path(testFQDN, k, name))
	if err != nil {
		t.Fatalf("read %s %s from Git: %v", k.Name, name, err)
	}
	obj := map[string]any{}
	if err := yaml.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("parse %s %s: %v", k.Name, name, err)
	}
	return &unstructured.Unstructured{Object: obj}, sha
}

// absent fails the test unless Git holds no file of name of kind k.
func (e *env) absent(t *testing.T, k Kind, name string) {
	t.Helper()
	_, _, err := e.git.Read(context.Background(), gitwrite.FleetIntent(testFQDN), intent.OfferRepo, Path(testFQDN, k, name))
	if !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("Git holds %s %s (read: %v), want none", k.Name, name, err)
	}
}

// put creates the object of the example of kind through the route.
func (e *env) put(t *testing.T, urlKind, name, kind string) answer {
	t.Helper()
	a := e.call(t, adminSession, http.MethodPut, "/api/v1/migration/"+urlKind+"/"+name, spec(t, kind))
	want(t, a, http.StatusAccepted, "")
	return a
}

// seed creates the source, the maps and the plan of the worked example.
func (e *env) seed(t *testing.T) {
	t.Helper()
	e.put(t, "source-providers", "dc1", "SourceProvider")
	e.put(t, "network-maps", "dc1-prod", "NetworkMap")
	e.put(t, "storage-maps", "dc1-default", "StorageMap")
	e.put(t, "plans", "app-tier-1", "MigrationPlan")
}

// allRoutes is one request of each route.
var allRoutes = []struct{ method, target string }{
	{http.MethodPut, "/api/v1/migration/source-providers/dc1/credentials"},
	{http.MethodGet, "/api/v1/migration/source-providers/dc1/machines"},
	{http.MethodPost, "/api/v1/migration/plans/app-tier-1/migrations"},
	{http.MethodPost, "/api/v1/migration/migrations/run1/cutover"},
	{http.MethodPost, "/api/v1/migration/migrations/run1/accept"},
	{http.MethodPost, "/api/v1/migration/migrations/run1/rollback"},
	{http.MethodPost, "/api/v1/migration/migrations/run1/cancel"},
	{http.MethodPut, "/api/v1/migration/source-providers/dc1"},
	{http.MethodDelete, "/api/v1/migration/source-providers/dc1"},
}

func TestRegisterAddsTheRoutes(t *testing.T) {
	e := newEnv(t)
	var got []string
	if err := chi.Walk(e.mux, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		got = append(got, method+" "+route)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	wantRoutes := []string{
		"DELETE /api/v1/migration/{kind}/{name}",
		"GET /api/v1/migration/source-providers/{name}/machines",
		"POST /api/v1/migration/migrations/{name}/accept",
		"POST /api/v1/migration/migrations/{name}/cancel",
		"POST /api/v1/migration/migrations/{name}/cutover",
		"POST /api/v1/migration/migrations/{name}/rollback",
		"POST /api/v1/migration/plans/{name}/migrations",
		"PUT /api/v1/migration/source-providers/{name}/credentials",
		"PUT /api/v1/migration/{kind}/{name}",
	}
	if !reflect.DeepEqual(got, wantRoutes) {
		t.Fatalf("routes %q, want %q", got, wantRoutes)
	}
}

func TestEveryRouteNeedsASovereignAdmin(t *testing.T) {
	e := newEnv(t)
	for _, r := range allRoutes {
		want(t, e.call(t, nil, r.method, r.target, "{}"), http.StatusUnauthorized, "unauthorized")
		want(t, e.call(t, &auth.Claims{Tier: "admin"}, r.method, r.target, "{}"), http.StatusUnauthorized, "unauthorized")
		want(t, e.call(t, viewerSession, r.method, r.target, "{}"), http.StatusForbidden, "forbidden")
		// An Organization admin and an agent are confined to an Organization,
		// whatever the tier their session names.
		want(t, e.call(t, &auth.Claims{Email: testEmail, Tier: auth.OrgScopedTier, Org: "acme"}, r.method, r.target, "{}"), http.StatusForbidden, "forbidden")
		want(t, e.call(t, &auth.Claims{Email: testEmail, Tier: "admin", Typ: "agent", Agent: "helper"}, r.method, r.target, "{}"), http.StatusForbidden, "forbidden")
	}
	if n := len(e.git.Commits()); n != 0 {
		t.Fatalf("%d commits, want none", n)
	}
	if n := len(e.vault.stored); n != 0 {
		t.Fatalf("%d credentials stored, want none", n)
	}
}

func TestEveryCommittingRouteNeedsItsDependencies(t *testing.T) {
	e := newEnv(t)
	requests := []struct {
		method, target string
		body           any
	}{
		{http.MethodPut, "/api/v1/migration/source-providers/dc1", spec(t, "SourceProvider")},
		{http.MethodDelete, "/api/v1/migration/source-providers/dc1", nil},
		{http.MethodPost, "/api/v1/migration/plans/app-tier-1/migrations", map[string]any{"name": "run1"}},
		{http.MethodPost, "/api/v1/migration/migrations/run1/cutover", map[string]any{"at": nil}},
		{http.MethodPost, "/api/v1/migration/migrations/run1/accept", nil},
		{http.MethodPost, "/api/v1/migration/migrations/run1/rollback", map[string]any{"reason": "slow"}},
		{http.MethodPost, "/api/v1/migration/migrations/run1/cancel", map[string]any{"vms": []string{"vm-4711"}}},
	}
	cases := []struct {
		name    string
		deps    func() (intent.Deps, error)
		code    int
		errCode string
	}{
		{"no deps", nil, http.StatusServiceUnavailable, "git-not-configured"},
		{"not configured", func() (intent.Deps, error) { return intent.Deps{}, intent.ErrNotConfigured }, http.StatusServiceUnavailable, "git-not-configured"},
		{"not ready", func() (intent.Deps, error) { return intent.Deps{}, intent.ErrNotReady }, http.StatusServiceUnavailable, "intent-not-ready"},
		{"broken", func() (intent.Deps, error) { return intent.Deps{}, errors.New("informer down") }, http.StatusServiceUnavailable, "intent-unavailable"},
		{"no fqdn", func() (intent.Deps, error) { d := e.deps(); d.FQDN = ""; return d, nil }, http.StatusServiceUnavailable, "git-not-configured"},
		{"no cache", func() (intent.Deps, error) { d := e.deps(); d.Cache = nil; return d, nil }, http.StatusServiceUnavailable, "git-not-configured"},
		{"no git", func() (intent.Deps, error) { d := e.deps(); d.Git = nil; return d, nil }, http.StatusServiceUnavailable, "git-not-configured"},
	}
	for _, tc := range cases {
		e.rt.Deps = tc.deps
		for _, r := range requests {
			a := e.call(t, adminSession, r.method, r.target, r.body)
			if a.code != tc.code || a.errCode() != tc.errCode {
				t.Fatalf("%s: %s %s answered %d %q, want %d %q", tc.name, r.method, r.target, a.code, a.errCode(), tc.code, tc.errCode)
			}
		}
	}

	// A region that does not serve the migration kinds (bp-vm-migration not
	// installed) gets no file: Flux's dry-run of the whole intent folder
	// would fail on it and apply no other change.
	e.rt.Deps = func() (intent.Deps, error) { return e.deps(), nil }
	served := []struct {
		name    string
		err     error
		code    int
		errCode string
		retry   string
	}{
		{"not installed", fmt.Errorf("%w (the API server has no %s)", ErrNotInstalled, APIVersion), http.StatusNotFound, "migration-not-installed", ""},
		{"discovery down", errors.New("discovery timed out"), http.StatusServiceUnavailable, "intent-unavailable", "5"},
	}
	for _, tc := range served {
		var asked []string
		e.rt.Served = func(clusterID string) error { asked = append(asked, clusterID); return tc.err }
		for _, r := range requests {
			a := e.call(t, adminSession, r.method, r.target, r.body)
			if a.code != tc.code || a.errCode() != tc.errCode || a.header.Get("Retry-After") != tc.retry {
				t.Fatalf("%s: %s %s answered %d %q (Retry-After %q), want %d %q (%q)", tc.name, r.method, r.target, a.code, a.errCode(), a.header.Get("Retry-After"), tc.code, tc.errCode, tc.retry)
			}
		}
		if len(asked) != len(requests) || asked[0] != testCluster {
			t.Fatalf("%s: Served asked for %q, want %s once per request", tc.name, asked, testCluster)
		}
	}
	if n := len(e.git.Commits()); n != 0 {
		t.Fatalf("%d commits, want none", n)
	}
	e.rt.Served = func(string) error { return nil }
	want(t, e.call(t, adminSession, http.MethodPut, "/api/v1/migration/source-providers/dc1", spec(t, "SourceProvider")), http.StatusAccepted, "")
	if n := len(e.git.Commits()); n != 1 {
		t.Fatalf("%d commits, want the one of the put on a region that serves the kinds", n)
	}
}

func TestPutCommitsEachKind(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		urlKind, name, kind string
		k                   Kind
		field               []string
		value               string
	}{
		{"source-providers", "dc1", "SourceProvider", sourceProvider, []string{"spec", "url"}, "https://vcenter.example.test/sdk"},
		{"network-maps", "dc1-prod", "NetworkMap", networkMap, []string{"spec", "provider"}, "dc1"},
		{"storage-maps", "dc1-default", "StorageMap", storageMap, []string{"spec", "provider"}, "dc1"},
		{"plans", "app-tier-1", "MigrationPlan", migrationPlan, []string{"spec", "map", "storage"}, "dc1-default"},
		{"waves", "vlan210-wave2", "MigrationWave", migrationWave, []string{"spec", "window", "notAfter"}, "2026-12-06T02:00:00Z"},
	}
	for i, tc := range cases {
		a := e.put(t, tc.urlKind, tc.name, tc.kind)
		p := Path(testFQDN, tc.k, tc.name)
		if p != "clusters/sov.example.test/intent/migration/"+tc.k.Plural+"/"+tc.name+".yaml" {
			t.Fatalf("path %s", p)
		}
		targets, _ := a.body["targets"].([]any)
		if len(targets) != 1 || targets[0].(map[string]any)["path"] != p || a.body["changeId"] == "" {
			t.Fatalf("%s: answer %s, want one target at %s", tc.kind, a.raw, p)
		}
		commits := e.git.Commits()
		if len(commits) != i+1 {
			t.Fatalf("%d commits after %d puts", len(commits), i+1)
		}
		last := commits[len(commits)-1]
		if !reflect.DeepEqual(last.Paths, []string{p}) || last.Author.Email != testEmail {
			t.Fatalf("%s: commit paths %q by %q, want [%s] by %s", tc.kind, last.Paths, last.Author.Email, p, testEmail)
		}
		obj, _ := e.file(t, tc.k, tc.name)
		if obj.GetAPIVersion() != APIVersion || obj.GetKind() != tc.kind || obj.GetNamespace() != Namespace || obj.GetName() != tc.name {
			t.Fatalf("%s: file is %s %s %s/%s", tc.kind, obj.GetAPIVersion(), obj.GetKind(), obj.GetNamespace(), obj.GetName())
		}
		if got := obj.GetAnnotations()[RequestedBy]; got != testEmail {
			t.Fatalf("%s: annotation %s is %q, want %s", tc.kind, RequestedBy, got, testEmail)
		}
		if got, _, _ := unstructured.NestedString(obj.Object, tc.field...); got != tc.value {
			t.Fatalf("%s: %s is %q, want %q", tc.kind, strings.Join(tc.field, "."), got, tc.value)
		}
	}
}

func TestPutRefuses(t *testing.T) {
	e := newEnv(t)
	source := "/api/v1/migration/source-providers/dc1"
	plan := "/api/v1/migration/plans/app-tier-1"

	want(t, e.call(t, adminSession, http.MethodPut, "/api/v1/migration/migrations/run1", map[string]any{"plan": "app-tier-1"}), http.StatusNotFound, "unknown-kind")
	want(t, e.call(t, adminSession, http.MethodPut, "/api/v1/migration/source-providers/DC_1", spec(t, "SourceProvider")), http.StatusUnprocessableEntity, "invalid-name")
	want(t, e.call(t, adminSession, http.MethodPut, source, "not json"), http.StatusBadRequest, "invalid-body")
	want(t, e.call(t, adminSession, http.MethodPut, source, strings.Repeat(" ", maxBody+1)), http.StatusRequestEntityTooLarge, "body-too-large")

	noType := spec(t, "SourceProvider")
	delete(noType, "type")
	a := e.call(t, adminSession, http.MethodPut, source, noType)
	want(t, a, http.StatusUnprocessableEntity, "schema-invalid")

	other := spec(t, "SourceProvider")
	other["credentials"] = map[string]any{"name": "dc2", "epoch": 1}
	want(t, e.call(t, adminSession, http.MethodPut, source, other), http.StatusUnprocessableEntity, "credentials-name")

	// The x-kubernetes-validations rules and the list types of the CRDs: the
	// API server would refuse the file, and Flux every other change with it.
	noURL := spec(t, "SourceProvider")
	delete(noURL, "url")
	everything := spec(t, "SourceProvider")
	everything["networkCIDRs"] = []any{"0.0.0.0/0"}
	loopback := spec(t, "SourceProvider")
	loopback["networkCIDRs"] = []any{"192.0.2.10/32", "127.0.0.1/32"}
	imageURL := map[string]any{"type": "image", "url": "https://vcenter.example.test/sdk"}
	twice := spec(t, "NetworkMap")
	entries, _ := twice["map"].([]any)
	twice["map"] = append(entries, entries[0])
	sameVM := spec(t, "MigrationPlan")
	planned, _ := sameVM["vms"].([]any)
	sameVM["vms"] = append(planned, planned[0])
	wave := "/api/v1/migration/waves/vlan210-wave2"
	backwards := spec(t, "MigrationWave")
	asMap(backwards["window"])["notAfter"] = "2026-12-05T19:00:00Z"
	empty := spec(t, "MigrationWave")
	asMap(empty["window"])["notAfter"] = "2026-12-05T20:00:00Z"
	orderTwice := spec(t, "MigrationWave")
	orderTwice["order"] = []any{"db-tier-run1", "app-tier-1-run1", "db-tier-run1"}
	schema := []struct {
		target string
		body   map[string]any
		field  string
	}{
		{source, noURL, "spec"},
		{source, everything, "spec.networkCIDRs[0]"},
		{source, loopback, "spec.networkCIDRs[1]"},
		{source, imageURL, "spec"},
		{"/api/v1/migration/network-maps/dc1-prod", twice, "spec.map"},
		{plan, sameVM, "spec.vms[" + fmt.Sprint(len(planned)) + "]"},
		{wave, backwards, "spec.window"},
		{wave, empty, "spec.window"},
		{wave, orderTwice, "spec.order[2]"},
	}
	for _, tc := range schema {
		a := e.call(t, adminSession, http.MethodPut, tc.target, tc.body)
		want(t, a, http.StatusUnprocessableEntity, "schema-invalid")
		if !strings.Contains(a.raw, tc.field) {
			t.Fatalf("PUT %s: the refusal names no %s: %s", tc.target, tc.field, a.raw)
		}
	}

	unknown := spec(t, "MigrationPlan")
	vms, _ := unknown["vms"].([]any)
	vms[1].(map[string]any)["flavor"] = "example.huge.64"
	a = e.call(t, adminSession, http.MethodPut, plan, unknown)
	want(t, a, http.StatusUnprocessableEntity, "flavor-unknown")
	if !reflect.DeepEqual(a.body["unknown"], []any{"example.huge.64"}) || !reflect.DeepEqual(a.body["flavors"], []any{"example.large.4", offered}) {
		t.Fatalf("flavor-unknown answer %s", a.raw)
	}

	e.flavors = nil
	want(t, e.call(t, adminSession, http.MethodPut, plan, spec(t, "MigrationPlan")), http.StatusServiceUnavailable, "intent-not-configured")
	e.flavors = func(context.Context) ([]string, error) { return nil, errors.New("profile unreadable") }
	want(t, e.call(t, adminSession, http.MethodPut, plan, spec(t, "MigrationPlan")), http.StatusServiceUnavailable, "cloud-profile-unreadable")

	if n := len(e.git.Commits()); n != 0 {
		t.Fatalf("%d commits after refusals, want none", n)
	}

	first := e.put(t, "source-providers", "dc1", "SourceProvider")
	etag := first.header.Get("ETag")
	if etag == "" {
		t.Fatalf("a put answered no ETag: %v", first.header)
	}
	changed := spec(t, "SourceProvider")
	changed["url"] = "https://vcenter2.example.test/sdk"
	want(t, e.call(t, adminSession, http.MethodPut, source, changed, "If-Match", `"0000000000000000000000000000000000000000"`), http.StatusConflict, "conflict")
	want(t, e.call(t, adminSession, http.MethodPut, source, changed, "If-Match", etag), http.StatusAccepted, "")
	obj, _ := e.file(t, sourceProvider, "dc1")
	if got, _, _ := unstructured.NestedString(obj.Object, "spec", "url"); got != "https://vcenter2.example.test/sdk" {
		t.Fatalf("spec.url is %q after the put on the ETag", got)
	}

	// An image source has no credentials: the name is checked only when
	// spec.credentials is there.
	want(t, e.call(t, adminSession, http.MethodPut, "/api/v1/migration/source-providers/img1", map[string]any{"type": "image"}), http.StatusAccepted, "")
	img, _ := e.file(t, sourceProvider, "img1")
	if _, found, _ := unstructured.NestedMap(img.Object, "spec", "credentials"); found || img.GetName() != "img1" {
		t.Fatalf("image source %s holds spec.credentials (%v)", img.GetName(), found)
	}
}

func TestDeleteRefusesAnObjectInUse(t *testing.T) {
	e := newEnv(t)
	want(t, e.call(t, adminSession, http.MethodDelete, "/api/v1/migration/source-providers/dc1", nil), http.StatusNotFound, "not-found")
	want(t, e.call(t, adminSession, http.MethodDelete, "/api/v1/migration/migrations/run1", nil), http.StatusNotFound, "unknown-kind")
	e.seed(t)
	e.put(t, "waves", "vlan210-wave2", "MigrationWave")
	want(t, e.call(t, adminSession, http.MethodPost, "/api/v1/migration/plans/app-tier-1/migrations", map[string]any{"name": "run1", "wave": "vlan210-wave2"}), http.StatusAccepted, "")
	commits := len(e.git.Commits())

	cases := []struct {
		target string
		by     []any
	}{
		{"/api/v1/migration/source-providers/dc1", []any{
			map[string]any{"kind": "NetworkMap", "name": "dc1-prod"},
			map[string]any{"kind": "StorageMap", "name": "dc1-default"},
			map[string]any{"kind": "MigrationPlan", "name": "app-tier-1"},
		}},
		{"/api/v1/migration/network-maps/dc1-prod", []any{map[string]any{"kind": "MigrationPlan", "name": "app-tier-1"}}},
		{"/api/v1/migration/storage-maps/dc1-default", []any{map[string]any{"kind": "MigrationPlan", "name": "app-tier-1"}}},
		{"/api/v1/migration/plans/app-tier-1", []any{map[string]any{"kind": "Migration", "name": "run1"}}},
		{"/api/v1/migration/waves/vlan210-wave2", []any{map[string]any{"kind": "Migration", "name": "run1"}}},
	}
	for _, tc := range cases {
		a := e.call(t, adminSession, http.MethodDelete, tc.target, nil)
		want(t, a, http.StatusConflict, "in-use")
		if !reflect.DeepEqual(a.body["by"], tc.by) {
			t.Fatalf("DELETE %s named by %v, want %v", tc.target, a.body["by"], tc.by)
		}
	}
	if n := len(e.git.Commits()); n != commits {
		t.Fatalf("%d commits after refused deletes, want %d", n, commits)
	}
}

func TestDeleteCommitsTheRemoval(t *testing.T) {
	e := newEnv(t)
	e.put(t, "source-providers", "dc1", "SourceProvider")
	_, sha := e.file(t, sourceProvider, "dc1")
	target := "/api/v1/migration/source-providers/dc1"
	want(t, e.call(t, adminSession, http.MethodDelete, target, nil, "If-Match", `"0000000000000000000000000000000000000000"`), http.StatusConflict, "conflict")
	e.file(t, sourceProvider, "dc1")

	a := e.call(t, ownerSession, http.MethodDelete, target, nil, "If-Match", `"`+sha+`"`)
	want(t, a, http.StatusAccepted, "")
	e.absent(t, sourceProvider, "dc1")
	commits := e.git.Commits()
	last := commits[len(commits)-1]
	p := Path(testFQDN, sourceProvider, "dc1")
	if !reflect.DeepEqual(last.Paths, []string{p}) || last.Author.Email != ownerSession.Email {
		t.Fatalf("delete commit paths %q by %q, want [%s] by %s", last.Paths, last.Author.Email, p, ownerSession.Email)
	}
	targets, _ := a.body["targets"].([]any)
	if len(targets) != 1 || targets[0].(map[string]any)["path"] != p {
		t.Fatalf("delete answer %s, want one target at %s", a.raw, p)
	}
}

func TestGoneHidesAnObjectBeingDeleted(t *testing.T) {
	c := newLiveCache()
	o := &unstructured.Unstructured{}
	o.SetKind("SourceProvider")
	o.SetNamespace(Namespace)
	o.SetName("dc1")
	c.set(o)
	if (gone{c}).Get(testCluster, "sourceprovider", Namespace, "dc1") == nil {
		t.Fatal("gone hides an object that is not being deleted")
	}
	now := metav1.Now()
	o.SetDeletionTimestamp(&now)
	c.set(o)
	if (gone{c}).Get(testCluster, "sourceprovider", Namespace, "dc1") != nil {
		t.Fatal("gone shows an object with a deletion timestamp")
	}

	// Through the route: the delete of a source its controller holds by a
	// finalizer answers as soon as the cache shows its deletion timestamp,
	// not after the whole wait of the sync. The body says committed either
	// way (intent.Answer), so the time taken is what tells them apart.
	e := newEnv(t)
	e.put(t, "source-providers", "dc1", "SourceProvider")
	o.SetAPIVersion(APIVersion)
	e.cache.set(o)
	e.rt.Deps = func() (intent.Deps, error) { d := e.deps(); d.SyncWait = 5 * time.Second; return d, nil }
	began := time.Now()
	a := e.call(t, adminSession, http.MethodDelete, "/api/v1/migration/source-providers/dc1", nil)
	took := time.Since(began)
	want(t, a, http.StatusAccepted, "")
	if took > 2*time.Second {
		t.Fatalf("the delete answered %s after %s, want the answer well within the wait of 5s", a.raw, took)
	}
	e.absent(t, sourceProvider, "dc1")
}

// TestCRDRulesAreTheGoRules holds celRules and listRules to the
// x-kubernetes-validations and x-kubernetes-list-type of the migration kinds'
// CRDs, both ways: a rule the CRDs add and the routes do not run would let a
// commit through that Flux then refuses with every other change of the region.
func TestCRDRulesAreTheGoRules(t *testing.T) {
	var gotCEL, gotList []string
	var walk func(kind, p string, node map[string]any)
	walk = func(kind, p string, node map[string]any) {
		if p == "status" || strings.HasPrefix(p, "status.") {
			return // the routes write no status
		}
		under := p == "" || p == "spec" || strings.HasPrefix(p, "spec.")
		for _, v := range asList(node["x-kubernetes-validations"]) {
			m := asMap(v)
			if !under {
				t.Errorf("%s: the rule %v at %q is outside the object and its spec, which the routes check", kind, m["rule"], p)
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
	version := strings.TrimPrefix(APIVersion, "migration.openova.io/")
	for _, k := range []Kind{sourceProvider, networkMap, storageMap, migrationPlan, migrationRun, migrationWave} {
		f := "platform/vm-migration-kinds/chart/crds/migration.openova.io_" + k.Plural + ".yaml"
		raw, err := fs.ReadFile(os.DirFS(repoRoot), f)
		if err != nil {
			t.Fatalf("read the CRD of %s: %v", k.Name, err)
		}
		crd := map[string]any{}
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		found := false
		for _, v := range asList(asMap(crd["spec"])["versions"]) {
			if asMap(v)["name"] == version {
				found = true
				walk(k.Name, "", asMap(asMap(asMap(v)["schema"])["openAPIV3Schema"]))
			}
		}
		if !found {
			t.Errorf("%s holds no version %s", f, version)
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

// TestCRDRulesRunEachRule: each rule refuses the value it names and holds
// for the worked example; a transition rule runs only against an old object.
func TestCRDRulesRunEachRule(t *testing.T) {
	for _, kind := range []string{"SourceProvider", "NetworkMap", "StorageMap", "MigrationPlan", "Migration", "MigrationWave"} {
		if errs := crdRules(example(t, kind), nil); len(errs) != 0 {
			t.Errorf("the example %s breaks the rules: %v", kind, errs)
		}
	}
	for notAfter, ok := range map[string]bool{
		"2026-12-06T02:00:00Z": true, "2026-12-05T20:00:01Z": true, "2026-12-06T01:00:00+01:00": true,
		"2026-12-05T20:00:00Z": false, "2026-12-05T19:00:00Z": false, "2026-12-05T21:00:00+02:00": false, "tomorrow": false,
	} {
		wave := example(t, "MigrationWave")
		asMap(asMap(wave["spec"])["window"])["notAfter"] = notAfter
		errs := crdRules(wave, nil)
		if ok && len(errs) != 0 {
			t.Errorf("a window to %s: %v, want no finding", notAfter, errs)
		}
		if !ok && (len(errs) != 1 || errs[0].Field != "spec.window") {
			t.Errorf("a window to %s: %v, want one finding at spec.window", notAfter, errs)
		}
	}
	run := example(t, "Migration")
	moved := example(t, "Migration")
	asMap(moved["spec"])["plan"] = "app-tier-2"
	if errs := crdRules(moved, nil); len(errs) != 0 {
		t.Fatalf("a new Migration broke a transition rule: %v", errs)
	}
	if errs := crdRules(moved, []map[string]any{run}); len(errs) != 1 || errs[0].Field != "spec.plan" {
		t.Fatalf("a Migration that changes spec.plan: %v, want one finding at spec.plan", errs)
	}
	renamed := example(t, "StorageMap")
	asMap(renamed["metadata"])["name"] = "Dc1"
	if errs := crdRules(renamed, nil); len(errs) != 1 || errs[0].Field != "metadata.name" {
		t.Fatalf("a StorageMap named Dc1: %v, want one finding at metadata.name", errs)
	}
	noReason := example(t, "Migration")
	asMap(noReason["spec"])["rollback"] = map[string]any{"requested": true}
	if errs := crdRules(noReason, nil); len(errs) != 1 || errs[0].Field != "spec.rollback" {
		t.Fatalf("a rollback with no reason: %v, want one finding at spec.rollback", errs)
	}
	for v, ok := range map[string]bool{
		"192.0.2.0/24": true, "10.0.0.0/8": true, "2001:db8::/32": true,
		"0.0.0.0/0": false, "::/0": false, "10.0.0.0/7": false, "127.0.0.1/32": false, "169.254.1.0/24": false,
		"fe80::1/128": false, "::1/128": false, "::ffff:192.0.2.1/128": false, "192.0.2.1": false,
	} {
		if usableRange(v) != ok {
			t.Errorf("usableRange(%q) is %v, want %v", v, !ok, ok)
		}
	}
}

// TestDiscoverReadsTheGroupVersion: the region serves the migration kinds
// only when its API server serves all six plurals of APIVersion.
func TestDiscoverReadsTheGroupVersion(t *testing.T) {
	core := k8sfake.NewSimpleClientset()
	disc := core.Discovery().(*fakediscovery.FakeDiscovery)
	served := Discover(func(clusterID string) kubernetes.Interface {
		if clusterID != testCluster {
			return nil
		}
		return core
	}, time.Second)

	if err := served(testCluster); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("no %s: %v, want ErrNotInstalled", APIVersion, err)
	}
	all := []metav1.APIResource{{Name: "sourceproviders"}, {Name: "networkmaps"}, {Name: "storagemaps"}, {Name: "migrationplans"}, {Name: "migrations"}, {Name: "migrationwaves"}}
	disc.Resources = []*metav1.APIResourceList{{GroupVersion: APIVersion, APIResources: all[:3]}}
	if err := served(testCluster); !errors.Is(err, ErrNotInstalled) || !strings.Contains(err.Error(), "migrationplans, migrations, migrationwaves") {
		t.Fatalf("three of the six kinds: %v, want ErrNotInstalled naming migrationplans, migrations, migrationwaves", err)
	}
	disc.Resources = []*metav1.APIResourceList{{GroupVersion: APIVersion, APIResources: all[:5]}}
	if err := served(testCluster); !errors.Is(err, ErrNotInstalled) || !strings.Contains(err.Error(), "serves no migrationwaves)") {
		t.Fatalf("all kinds but the wave: %v, want ErrNotInstalled naming migrationwaves", err)
	}
	disc.Resources = []*metav1.APIResourceList{{GroupVersion: APIVersion, APIResources: all}}
	if err := served(testCluster); err != nil {
		t.Fatalf("all six kinds: %v, want nil", err)
	}
	if err := served("c2"); err == nil || errors.Is(err, ErrNotInstalled) {
		t.Fatalf("no client: %v, want an error that is not ErrNotInstalled", err)
	}
}

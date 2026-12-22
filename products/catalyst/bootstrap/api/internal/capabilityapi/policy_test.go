package capabilityapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const (
	testCluster = "sovereign-t01.omani.works"
	testFQDN    = "t01.omani.works"
)

var admin = &auth.Claims{Tier: "owner", Email: "admin@t01.omani.works"}

// objCache is the informer cache package intent waits on.
type objCache struct {
	mu       sync.Mutex
	objects  map[string]*unstructured.Unstructured
	watchers map[string][]chan intent.CacheEvent
}

func (c *objCache) Get(_, kind, ns, name string) *unstructured.Unstructured {
	c.mu.Lock()
	defer c.mu.Unlock()
	if o, ok := c.objects[kind+"|"+ns+"|"+name]; ok {
		return o.DeepCopy()
	}
	return nil
}

func (c *objCache) Watch(_, kind string) (<-chan intent.CacheEvent, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan intent.CacheEvent, 64)
	c.watchers[kind] = append(c.watchers[kind], ch)
	return ch, func() {}
}

func (c *objCache) set(o *unstructured.Unstructured) {
	c.mu.Lock()
	defer c.mu.Unlock()
	kind := strings.ToLower(o.GetKind())
	c.objects[kind+"|"+o.GetNamespace()+"|"+o.GetName()] = o.DeepCopy()
	for _, ch := range c.watchers[kind] {
		select {
		case ch <- intent.CacheEvent{Type: "MODIFIED", Object: o.DeepCopy()}:
		default:
		}
	}
}

// flux is the commit library of the tests; after a commit it plays Flux and
// applies each file to the informer cache, unless off. before runs once, just
// before the next commit: another writer.
type flux struct {
	*fake.Writer
	cache  *objCache
	off    atomic.Bool
	before func()
	wg     sync.WaitGroup
}

func (f *flux) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if f.before != nil {
		f.before()
		f.before = nil
	}
	res, err := f.Writer.Commit(ctx, c)
	if err != nil || !res.Committed || f.off.Load() {
		return res, err
	}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		time.Sleep(10 * time.Millisecond)
		for _, fc := range c.Files {
			m := map[string]interface{}{}
			if yaml.Unmarshal(fc.Content, &m) == nil {
				f.cache.set(&unstructured.Unstructured{Object: m})
			}
		}
	}()
	return res, nil
}

type policyEnv struct {
	rt    *Routes
	git   *flux
	cache *objCache
	list  *fakeCache
}

func newPolicyEnv(t *testing.T) *policyEnv {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	c := &objCache{objects: map[string]*unstructured.Unstructured{}, watchers: map[string][]chan intent.CacheEvent{}}
	f := &flux{Writer: w, cache: c}
	t.Cleanup(f.wg.Wait)
	l := syncedCache()
	rt := newRoutes(t, l)
	rt.avail = fixed(cloudOffers{})
	d := intent.Deps{Git: f, Cache: c, ClusterID: testCluster, FQDN: testFQDN, SyncWait: 3 * time.Second}
	rt.deps = func() (intent.Deps, error) { return d, nil }
	return &policyEnv{rt: rt, git: f, cache: c, list: l}
}

// do runs one request through a router that registers the routes as catalyst-api does.
func do(rt *Routes, method, path, body string, claims *auth.Claims) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Get("/api/v1/catalog/capabilities", rt.List)
	r.Get("/api/v1/catalog/capabilities/{name}", rt.Get)
	r.Get("/api/v1/catalog/policy", rt.Policy)
	r.Put("/api/v1/catalog/policy", rt.PutPolicy)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// sovereignWith is the Sovereign object of the cluster with a catalogue block.
func sovereignWith(choices ...map[string]interface{}) *unstructured.Unstructured {
	var caps []interface{}
	for _, c := range choices {
		caps = append(caps, c)
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "catalyst.openova.io/v1alpha1", "kind": "Sovereign",
		"metadata": map[string]interface{}{"name": SovereignName},
		"spec":     map[string]interface{}{"fqdn": testFQDN, "catalog": map[string]interface{}{"capabilities": caps}},
	}}
}

const fixedManaged = `{"name":"object-storage","offered":["bp-object-bucket","bp-object-bucket-managed"],"default":"bp-object-bucket-managed","organizationChoice":"fixed"}`

func TestPolicyReadsTheSovereignObject(t *testing.T) {
	e := newPolicyEnv(t)
	assertBody(t, do(e.rt, http.MethodGet, "/api/v1/catalog/policy", "", owner), http.StatusOK, `{"capabilities":[]}`)

	e.list.sovs = map[string][]*unstructured.Unstructured{testCluster: {sovereignWith(map[string]interface{}{
		"name": "object-storage", "offered": []interface{}{"bp-object-bucket", "bp-object-bucket-managed"}, "default": "bp-object-bucket-managed",
	})}}
	assertBody(t, do(e.rt, http.MethodGet, "/api/v1/catalog/policy", "", owner), http.StatusOK,
		`{"capabilities":[{"name":"object-storage","offered":["bp-object-bucket","bp-object-bucket-managed"],"default":"bp-object-bucket-managed","organizationChoice":"allowed"}]}`)
}

// The registry reads the choices from the Sovereign object: the default and
// the offered implementations of the List and Get answers follow the block.
func TestTheRegistryReadsTheBlock(t *testing.T) {
	e := newPolicyEnv(t)
	e.list.sovs = map[string][]*unstructured.Unstructured{testCluster: {sovereignWith(map[string]interface{}{
		"name": "object-storage", "offered": []interface{}{"bp-object-bucket-managed"}, "default": "bp-object-bucket-managed", "organizationChoice": "fixed",
	})}}
	rec := do(e.rt, http.MethodGet, "/api/v1/catalog/capabilities/object-storage", "", viewer)
	assertBody(t, rec, http.StatusOK,
		`{"name":"object-storage","title":"Object storage","contract":"v2","default":"bp-object-bucket-managed","organizationChoice":"fixed","implementations":[`+
			`{"blueprint":"bp-object-bucket-managed","title":"bp-object-bucket-managed","implementation":"cloud-native","lifecycle":"experimental","offered":true,"available":true,"unavailableReason":""}]}`)
}

// Without spec.catalog on the Sovereign object, or without the object, the
// record's default holds, an Organization may choose, and every implementation
// whose Blueprint is present is offered.
func TestTheRegistryWithoutABlockTakesTheRecordsDefault(t *testing.T) {
	bare := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "catalyst.openova.io/v1alpha1", "kind": "Sovereign",
		"metadata": map[string]interface{}{"name": SovereignName},
		"spec":     map[string]interface{}{"fqdn": testFQDN},
	}}
	for name, sovs := range map[string][]*unstructured.Unstructured{"no Sovereign object": nil, "no spec.catalog": {bare}} {
		t.Run(name, func(t *testing.T) {
			e := newPolicyEnv(t)
			e.list.sovs = map[string][]*unstructured.Unstructured{testCluster: sovs}
			rec := do(e.rt, http.MethodGet, "/api/v1/catalog/capabilities/object-storage", "", viewer)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
			}
			for _, want := range []string{`"default":"bp-object-bucket","organizationChoice":"allowed"`,
				`"blueprint":"bp-object-bucket",`, `"blueprint":"bp-object-bucket-managed",`} {
				if !strings.Contains(rec.Body.String(), want) {
					t.Errorf("the answer lacks %s: %s", want, rec.Body.String())
				}
			}
		})
	}
}

func TestPutPolicyCommitsAndAnswersOnceApplied(t *testing.T) {
	e := newPolicyEnv(t)
	rec := do(e.rt, http.MethodPut, "/api/v1/catalog/policy", `{"capabilities":[`+fixedManaged+`]}`, admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d; body %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Policy
		ChangeID string `json:"changeId"`
		Commit   string `json:"commit"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Capabilities) != 1 || got.Capabilities[0].Default != "bp-object-bucket-managed" || got.Capabilities[0].OrganizationChoice != "fixed" {
		t.Errorf("answer %s", rec.Body.String())
	}
	if got.ChangeID == "" || got.Commit == "" {
		t.Errorf("the answer names no change or commit: %s", rec.Body.String())
	}
	commits := e.git.Commits()
	if len(commits) != 1 || len(commits[0].Paths) != 1 || commits[0].Paths[0] != PolicyPath(testFQDN) {
		t.Fatalf("commits %+v", commits)
	}
	if commits[0].Repo.Name != intent.OfferRepo.Name || commits[0].Author.Email != admin.Email {
		t.Errorf("commit %+v", commits[0])
	}
	b, _, err := e.git.Read(context.Background(), gitwrite.FleetIntent(testFQDN), intent.OfferRepo, PolicyPath(testFQDN))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"kind: Sovereign", "name: sovereign-self", "fqdn: " + testFQDN, "organizationChoice: fixed", "kustomize.toolkit.fluxcd.io/prune: disabled"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("the committed file lacks %q:\n%s", want, b)
		}
	}

	// The same body again commits nothing and still answers 200.
	again := do(e.rt, http.MethodPut, "/api/v1/catalog/policy", `{"capabilities":[`+fixedManaged+`]}`, admin)
	if again.Code != http.StatusOK || len(e.git.Commits()) != 1 {
		t.Errorf("a repeated PUT: status %d, %d commits; body %s", again.Code, len(e.git.Commits()), again.Body.String())
	}
}

func TestPutPolicyAnswers202WhileFluxHasNotApplied(t *testing.T) {
	e := newPolicyEnv(t)
	e.git.off.Store(true)
	d, _ := e.rt.deps()
	d.SyncWait = 50 * time.Millisecond
	e.rt.deps = func() (intent.Deps, error) { return d, nil }
	rec := do(e.rt, http.MethodPut, "/api/v1/catalog/policy", `{"capabilities":[]}`, admin)
	if rec.Code != http.StatusAccepted || len(e.git.Commits()) != 1 {
		t.Fatalf("status %d, %d commits; body %s", rec.Code, len(e.git.Commits()), rec.Body.String())
	}
}

// Another writer changed the file between the read and the commit: 409, and
// the other writer's file stays.
func TestPutPolicyConflict(t *testing.T) {
	e := newPolicyEnv(t)
	e.git.before = func() { e.git.Put(intent.OfferRepo, PolicyPath(testFQDN), []byte("other: writer\n")) }
	rec := do(e.rt, http.MethodPut, "/api/v1/catalog/policy", `{"capabilities":[`+fixedManaged+`]}`, admin)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status %d; body %s", rec.Code, rec.Body.String())
	}
	b, _, _ := e.git.Read(context.Background(), gitwrite.FleetIntent(testFQDN), intent.OfferRepo, PolicyPath(testFQDN))
	if string(b) != "other: writer\n" {
		t.Errorf("the other writer's file was overwritten: %s", b)
	}
}

func TestPutPolicyRefusals(t *testing.T) {
	invalid := func(msg string) string {
		return `{"error":{"code":"invalid-policy","message":` + strings.ReplaceAll(jsonString(msg), `\u0026`, `&`) + `}}`
	}
	for _, c := range []struct {
		name, body string
		claims     *auth.Claims
		routes     func(*Routes)
		status     int
		want       string
	}{
		{"a caller that is no sovereign-admin", `{"capabilities":[]}`, viewer, nil, http.StatusForbidden,
			`{"error":{"code":"sovereign-admin-only","message":"only a sovereign-admin reads or sets the catalogue choices"}}`},
		{"not a Sovereign", `{"capabilities":[]}`, admin, func(rt *Routes) { rt.onSovereign = func() bool { return false } }, http.StatusNotFound,
			`{"error":{"code":"not-a-sovereign","message":"this catalyst-api does not run on a Sovereign"}}`},
		{"an unknown capability", `{"capabilities":[{"name":"nosuch","offered":["bp-object-bucket"],"default":"bp-object-bucket"}]}`, admin, nil,
			http.StatusUnprocessableEntity, invalid(`"nosuch" is not a capability of the catalogue`)},
		{"a capability twice", `{"capabilities":[` + fixedManaged + `,` + fixedManaged + `]}`, admin, nil,
			http.StatusUnprocessableEntity, invalid(`capability object-storage is named twice`)},
		{"nothing offered", `{"capabilities":[{"name":"object-storage","offered":[],"default":""}]}`, admin, nil,
			http.StatusUnprocessableEntity, invalid(`capability object-storage offers no implementation; offer at least one`)},
		{"a Blueprint that does not provide it", `{"capabilities":[{"name":"object-storage","offered":["bp-postgres"],"default":"bp-postgres"}]}`, admin, nil,
			http.StatusUnprocessableEntity, invalid(`capability object-storage: "bp-postgres" is not a Blueprint of this Sovereign that provides it`)},
		{"an implementation twice", `{"capabilities":[{"name":"object-storage","offered":["bp-object-bucket","bp-object-bucket"],"default":"bp-object-bucket"}]}`, admin, nil,
			http.StatusUnprocessableEntity, invalid(`capability object-storage offers bp-object-bucket twice`)},
		{"a default not offered", `{"capabilities":[{"name":"object-storage","offered":["bp-object-bucket"],"default":"bp-object-bucket-managed"}]}`, admin, nil,
			http.StatusConflict, `{"error":{"code":"default-not-offered","message":"capability object-storage: the default \"bp-object-bucket-managed\" is not one of the offered"}}`},
		{"a bad organizationChoice", `{"capabilities":[{"name":"object-storage","offered":["bp-object-bucket"],"default":"bp-object-bucket","organizationChoice":"maybe"}]}`, admin, nil,
			http.StatusUnprocessableEntity, invalid(`capability object-storage: organizationChoice is "maybe"; it is allowed or fixed`)},
		{"an unknown field", `{"capabilities":[],"extra":1}`, admin, nil, http.StatusBadRequest, ""},
		{"no commit library", `{"capabilities":[]}`, admin, func(rt *Routes) { rt.deps = nil }, http.StatusServiceUnavailable, ""},
		{"the commit library is not ready", `{"capabilities":[]}`, admin, func(rt *Routes) {
			rt.deps = func() (intent.Deps, error) { return intent.Deps{}, intent.ErrNotReady }
		}, http.StatusServiceUnavailable, ""},
		{"the Sovereign informer has not synced", `{"capabilities":[]}`, admin, func(rt *Routes) {
			rt.cache().(*fakeCache).synced[testCluster][SovereignKind] = false
		}, http.StatusServiceUnavailable,
			`{"error":{"code":"cache-not-synced","message":"the Sovereign informer of cluster sovereign-t01.omani.works has not finished its first list"}}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newPolicyEnv(t)
			if c.routes != nil {
				c.routes(e.rt)
			}
			rec := do(e.rt, http.MethodPut, "/api/v1/catalog/policy", c.body, c.claims)
			if c.want == "" {
				if rec.Code != c.status {
					t.Fatalf("status %d, want %d; body %s", rec.Code, c.status, rec.Body.String())
				}
			} else {
				assertBody(t, rec, c.status, c.want)
			}
			if n := len(e.git.Commits()); n != 0 {
				t.Errorf("a refused PUT made %d commits", n)
			}
		})
	}
}

// The GET refuses the same callers, and a Sovereign informer that has not
// synced is 503, never an empty list of choices.
func TestPolicyRefusals(t *testing.T) {
	e := newPolicyEnv(t)
	assertBody(t, do(e.rt, http.MethodGet, "/api/v1/catalog/policy", "", viewer), http.StatusForbidden,
		`{"error":{"code":"sovereign-admin-only","message":"only a sovereign-admin reads or sets the catalogue choices"}}`)
	e.list.synced[testCluster][SovereignKind] = false
	assertBody(t, do(e.rt, http.MethodGet, "/api/v1/catalog/policy", "", owner), http.StatusServiceUnavailable,
		`{"error":{"code":"cache-not-synced","message":"the Sovereign informer of cluster sovereign-t01.omani.works has not finished its first list"}}`)
	e.list.synced[testCluster][SovereignKind] = true
	e.list.err = errors.New("informer stopped")
	assertBody(t, do(e.rt, http.MethodGet, "/api/v1/catalog/policy", "", owner), http.StatusServiceUnavailable,
		`{"error":{"code":"cache-unavailable","message":"informer stopped"}}`)
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

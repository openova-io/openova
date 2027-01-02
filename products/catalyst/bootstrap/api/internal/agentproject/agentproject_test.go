package agentproject

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// The refusals of a real install and a real update stand in the tests of the
// handler package (agent_project_test.go). Here: what the gate alone decides,
// before a stand-in for the route.

const installPath = "/api/v1/org/applications"

type cache map[string]*unstructured.Unstructured

func (c cache) Get(_, kind, ns, name string) *unstructured.Unstructured {
	return c[kind+"/"+ns+"/"+name]
}

func (c cache) List(_, kind, ns string) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for at, obj := range c {
		if strings.HasPrefix(at, kind+"/") && (ns == "" || obj.GetNamespace() == ns) {
			out = append(out, obj)
		}
	}
	return out, nil
}

func (cache) Regions(string) []string { return nil }

func (c cache) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	return make(chan intent.CacheEvent), func() {}
}

type stream struct{ err error }

func (s stream) Publish(context.Context, audit.Event) error { return s.err }

// app is an Application of acme with the labels, of a Blueprint.
func app(name, blueprint string, labels map[string]string, parameters map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"spec": map[string]any{"blueprintRef": map[string]any{"name": blueprint, "version": "1.0.0"}, "parameters": parameters, "environmentRef": "acme-prod"},
	}}
	obj.SetName(name)
	obj.SetNamespace("acme")
	obj.SetLabels(labels)
	return obj
}

type rig struct {
	git      *fake.Writer
	live     cache
	as       func(cache) intent.ObjectCache // when set, what the gate gets of live
	depsErr  error
	catalog  Catalog
	registry Registry
	bus      *audit.Bus
	status   int               // the answer of the route behind the gate
	ask      map[string]string // headers of the request
	// What reached the route behind the gate.
	calls  int
	body   string
	header http.Header
	query  string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	w := fake.New()
	t.Cleanup(w.Close)
	// A Blueprint that an agent may install, whose one parameter it may set, in
	// an open schema, and of which an Organization may have several Applications.
	wordpress := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "bp-wordpress"}, "spec": map[string]any{
		"version": "1.0.0", "visibility": "listed", InstallableField: true, "multiInstance": map[string]any{"enabled": true}, "configSchema": map[string]any{
			"type": "object", "properties": map[string]any{"replicas": map[string]any{"type": "integer"}}}}}}
	return &rig{git: w, live: cache{"blueprint//bp-wordpress": wordpress}, bus: audit.NewBus(audit.BusConfig{Publisher: stream{}}),
		registry: func() (string, error) { return "registry.example.test", nil }, status: http.StatusOK}
}

// offer puts bp into the cluster at the version app gives, as if its chart were
// proven and an agent might install it: for a test of what comes after that.
func (r *rig) offer(bp *unstructured.Unstructured) {
	bp = bp.DeepCopy()
	for field, v := range map[string]any{"version": "1.0.0", "visibility": "listed", InstallableField: true} {
		_ = unstructured.SetNestedField(bp.Object, v, "spec", field)
	}
	r.live["blueprint//"+bp.GetName()] = bp
}

// put makes obj run in the cluster and stand in Git as file; a nil file is an
// Application without one.
func (r *rig) put(t *testing.T, live, file *unstructured.Unstructured) {
	t.Helper()
	r.live["application/acme/"+live.GetName()] = live
	if file == nil {
		return
	}
	b, err := intent.Serialize(file)
	if err != nil {
		t.Fatal(err)
	}
	r.git.Put(intent.TenantRepo("acme"), intent.ApplicationPath(live.GetName()), b)
}

func (r *rig) call(claims *auth.Claims, method, path, body string) (int, map[string]string) {
	var live intent.ObjectCache = r.live
	if r.as != nil {
		live = r.as(r.live)
	}
	gate := New(func(context.Context, string) (intent.Deps, error) {
		return intent.Deps{Git: r.git, Cache: live, ClusterID: "c"}, r.depsErr
	}, func(http.ResponseWriter, *http.Request) (string, string, bool) { return "acme", "dep", true }, r.catalog, r.registry, r.bus, func(*http.Request) string { return "dep" }, nil)
	next := func(w http.ResponseWriter, q *http.Request) {
		b, _ := io.ReadAll(q.Body)
		r.calls++
		r.body, r.header, r.query = string(b), q.Header, q.URL.RawQuery
		w.WriteHeader(r.status)
	}
	router := chi.NewRouter()
	router.Post(installPath, gate.Create(next))
	router.Put(installPath+"/{name}", gate.Update(next))
	router.Delete(installPath+"/{name}", gate.Remove(next))
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range r.ask {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims)))
	out := map[string]string{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func agentFor(project string) *auth.Claims {
	return &auth.Claims{Sub: "agent:acme/agenity", Typ: "agent", Tier: "developer", Org: "acme", Agent: "agenity",
		ActingPerson: &auth.ActingPerson{Email: "ana@acme.example", Tier: "admin"}, Project: auth.ProjectLimit{Set: true, Name: project}, Environment: "acme-prod"}
}

var shopMark = map[string]string{Label: "shop"}

// TestCreateRefusals: what a limited agent may not install; none of it
// reaches the route.
func TestCreateRefusals(t *testing.T) {
	const wp = `{"blueprintRef":{"name":"bp-wordpress","version":"1.0.0"},"name":"web"`
	noPerson := agentFor("shop")
	noPerson.ActingPerson = nil
	for _, c := range []struct {
		name   string
		claims *auth.Claims
		body   string
		status int
		code   string
	}{
		{"an empty limit", agentFor(""), wp + `}`, 403, "outside-project"},
		{"another case", agentFor("Shop"), wp + `}`, 403, "outside-project"},
		{"a letter that looks the same", agentFor("shоp"), wp + `}`, 403, "outside-project"}, // a Cyrillic o
		{"no acting person", noPerson, wp + `}`, 403, "outside-project"},
		{"a workspace", agentFor("shop"), `{"blueprintRef":{"name":"bp-agenity","version":"1.0.0"},"name":"web"}`, 403, "workspace-refused"},
		{"a workspace in another spelling", agentFor("shop"), `{"blueprintRef":{"name":" Agenity ","version":"1.0.0"},"name":"web"}`, 403, "workspace-refused"},
		{"a renamed release", agentFor("shop"), wp + `,"parameters":{"fullnameOverride":"wiki"}}`, 403, "parameter-refused"},
		{"an unknown Blueprint", agentFor("shop"), `{"blueprintRef":{"name":"bp-none","version":"1.0.0"},"name":"web"}`, 403, "blueprint-refused"},
		{"the short form of the body", agentFor("shop"), `{"blueprint":"bp-agenity","version":"1.0.0","name":"web"}`, 400, "invalid-body"},
		{"values beside parameters", agentFor("shop"), wp + `,"values":{"fullnameOverride":"wiki"}}`, 400, "invalid-body"},
		{"no JSON", agentFor("shop"), `name: web`, 400, "invalid-body"},
	} {
		r := newRig(t)
		code, out := r.call(c.claims, http.MethodPost, installPath, c.body)
		if code != c.status || out["error"] != c.code || out["detail"] == "" || r.calls != 0 {
			t.Errorf("%s: %d %v, the route ran %d times; want %d %s and no run", c.name, code, out, r.calls, c.status, c.code)
		}
	}
}

// TestUpdateRefusals: which Applications a limited agent may not change,
// whatever the cluster or Git alone says; none of it reaches the route.
func TestUpdateRefusals(t *testing.T) {
	platform := map[string]string{Label: "shop", intent.BootstrapOwnedLabel: "true"}
	for _, c := range []struct {
		name       string
		live, file *unstructured.Unstructured
		body       string
		code       string
	}{
		{"no mark", app("web", "bp-wordpress", nil, nil), app("web", "bp-wordpress", nil, nil), `{"version":"2.0.0"}`, "outside-project"},
		{"another project", app("web", "bp-wordpress", map[string]string{Label: "wiki"}, nil), app("web", "bp-wordpress", map[string]string{Label: "wiki"}, nil), `{"version":"2.0.0"}`, "outside-project"},
		{"another case of the mark", app("web", "bp-wordpress", map[string]string{Label: "Shop"}, nil), app("web", "bp-wordpress", map[string]string{Label: "Shop"}, nil), `{"version":"2.0.0"}`, "outside-project"},
		{"a mark in the cluster only", app("web", "bp-wordpress", shopMark, nil), app("web", "bp-wordpress", nil, nil), `{"version":"2.0.0"}`, "outside-project"},
		{"a mark in Git only", app("web", "bp-wordpress", nil, nil), app("web", "bp-wordpress", shopMark, nil), `{"version":"2.0.0"}`, "outside-project"},
		{"no file in Git", app("web", "bp-wordpress", shopMark, nil), nil, `{"version":"2.0.0"}`, "outside-project"},
		{"the platform's own", app("web", "bp-wordpress", platform, nil), app("web", "bp-wordpress", platform, nil), `{"version":"2.0.0"}`, "outside-project"},
		{"a workspace", app("web", "bp-agenity", shopMark, nil), app("web", "bp-agenity", shopMark, nil), `{"parameters":{"toolIdentity":{"project":""}}}`, "workspace-refused"},
		{"a new name", app("web", "bp-wordpress", shopMark, nil), app("web", "bp-wordpress", shopMark, map[string]any{"fullnameOverride": "web"}), `{"parameters":{"fullnameOverride":"wiki"}}`, "parameter-refused"},
	} {
		r := newRig(t)
		r.put(t, c.live, c.file)
		code, out := r.call(agentFor("shop"), http.MethodPut, installPath+"/web?namespace=acme", c.body)
		if code != http.StatusForbidden || out["error"] != c.code || r.calls != 0 {
			t.Errorf("%s: %d %v, the route ran %d times; want 403 %s and no run", c.name, code, out, r.calls, c.code)
		}
	}
}

// TestUpdateReachesTheRouteOnTheCheckedFile: an allowed change reaches the
// route with the body in one spelling, If-Match of the file that carried the
// mark, and no query but the namespace; a parameter the file already has and
// the agent may not set stays as it is.
func TestUpdateReachesTheRouteOnTheCheckedFile(t *testing.T) {
	r := newRig(t)
	marked := app("web", "bp-wordpress", shopMark, map[string]any{"fullnameOverride": "web"})
	r.put(t, marked, marked)
	d := intent.Deps{Git: r.git, Cache: r.live, ClusterID: "c"}
	_, blob, err := intent.ReadApplication(context.Background(), d, "acme", "web")
	if err != nil {
		t.Fatal(err)
	}
	code, out := r.call(agentFor("shop"), http.MethodPut, installPath+"/web?namespace=acme&force=true", `{"Parameters":{"fullnameOverride":"web","replicas":12345678901234567890}}`)
	if code != http.StatusOK || r.calls != 1 {
		t.Fatalf("%d %v, %d runs", code, out, r.calls)
	}
	if want := `{"parameters":{"fullnameOverride":"web","replicas":12345678901234567890}}`; r.body != want || r.query != "namespace=acme" || r.header.Get("If-Match") != `"`+blob+`"` {
		t.Errorf("body %s, query %s, If-Match %s; want %s, namespace=acme, %s", r.body, r.query, r.header.Get("If-Match"), want, blob)
	}
	marked = app("web", "bp-wordpress", shopMark, map[string]any{"replicas": int64(2)})
	r.put(t, marked, marked)
	if code, _ := r.call(agentFor("shop"), http.MethodPut, installPath+"/web?namespace=acme", `{"parameters":{}}`); code != http.StatusOK || r.body != `{"parameters":{}}` {
		t.Errorf("an empty tree of parameters: %d, the route got %s", code, r.body)
	}
}

// TestAChangeIsRecordedOrNotMade: when the audit stream does not take the
// event the route does not run; the result event says how the route answered.
func TestAChangeIsRecordedOrNotMade(t *testing.T) {
	const body = `{"blueprintRef":{"name":"bp-wordpress","version":"1.0.0"},"name":"web"}`
	r := newRig(t)
	r.bus = audit.NewBus(audit.BusConfig{Publisher: stream{errors.New("no stream")}})
	if code, out := r.call(agentFor("shop"), http.MethodPost, installPath, body); code != http.StatusServiceUnavailable || out["error"] != "audit-unavailable" || r.calls != 0 {
		t.Errorf("without a stream: %d %v, %d runs; want 503 and none", code, out, r.calls)
	}
	for status, want := range map[int]string{http.StatusCreated: "ok", http.StatusConflict: "error"} {
		r := newRig(t)
		r.status = status
		if code, _ := r.call(agentFor("shop"), http.MethodPost, installPath, body); code != status {
			t.Errorf("the route's %d is answered as %d", status, code)
		}
		events := r.bus.List("", nil, 0)
		if len(events) != 2 || events[0].Phase != audit.PhaseResult || events[0].Result != want || events[1].Phase != audit.PhaseIntent {
			t.Errorf("the route answered %d: events %+v; want an intent, then the result %s", status, events, want)
		}
	}
}

// TestIntentNotReady: without the Application cache or Git nothing is checked
// and nothing changes.
func TestIntentNotReady(t *testing.T) {
	r := newRig(t)
	r.depsErr = intent.ErrNotReady
	for method, call := range map[string][2]string{
		http.MethodPut:  {installPath + "/web?namespace=acme", `{"version":"2.0.0"}`},
		http.MethodPost: {installPath, `{"blueprintRef":{"name":"bp-wordpress","version":"1.0.0"},"name":"web"}`},
		// The route behind is not asked either.
		http.MethodDelete: {installPath + "/web?namespace=acme", ""},
	} {
		if code, _ := r.call(agentFor("shop"), method, call[0], call[1]); code != http.StatusServiceUnavailable || r.calls != 0 {
			t.Errorf("%s: %d, %d runs; want 503 and none", method, code, r.calls)
		}
	}
}

// TestStampAndForged: only a limited agent's create sets the mark, and it
// replaces one that is there; a proposal is forged when it names a project
// that main does not.
func TestStampAndForged(t *testing.T) {
	with := func(c *auth.Claims) context.Context {
		return context.WithValue(context.Background(), auth.ClaimsKey, c)
	}
	person := &auth.Claims{Sub: "ana", Org: "acme", Project: auth.ProjectLimit{Set: true, Name: "shop"}}
	free := agentFor("")
	free.Project = auth.ProjectLimit{}
	for _, c := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"no session", context.Background(), ""}, {"a person", with(person), ""}, {"an unlimited agent", with(free), ""}, {"a limited agent", with(agentFor("shop")), "shop"},
	} {
		if got := Of(Stamp(c.ctx, app("web", "bp-wordpress", nil, nil))); got != c.want {
			t.Errorf("%s: project %q, want %q", c.name, got, c.want)
		}
	}
	if got := Of(Stamp(with(agentFor("shop")), app("web", "bp-wordpress", map[string]string{Label: "wiki"}, nil))); got != "shop" {
		t.Errorf("a mark that was there stays: %q", got)
	}
	// Gate.Create read from the Blueprint of this name that it is one of stagings.
	stages := func(c *auth.Claims) context.Context {
		return context.WithValue(with(c), stagingKey{}, stageBlueprint)
	}
	stamped := Stamp(stages(agentFor("shop")), staging("web", "agent:acme/agenity/wiki", nil))
	if got := stamped.GetAnnotations()[StagedBy]; got != byShop {
		t.Errorf("a staging is stamped %q, want %q", got, byShop)
	}
	other := app("web", "bp-wordpress", nil, nil)
	other.SetAnnotations(map[string]string{StagedBy: byShop, "note": "kept"})
	if _, set := Stamp(with(agentFor("shop")), staging("web", byShop, nil)).GetAnnotations()[StagedBy]; set {
		t.Error("an Application is stamped as a staging though nobody read its Blueprint")
	}
	if got := Stamp(stages(agentFor("shop")), other).GetAnnotations(); len(got) != 1 || got["note"] != "kept" {
		t.Errorf("another Blueprint's Application keeps %v, want the note alone", got)
	}
	for name, c := range map[string]*auth.Claims{"a person": person, "an unlimited agent": free} {
		if _, set := Stamp(stages(c), staging("web", "", nil)).GetAnnotations()[StagedBy]; set {
			t.Errorf("%s stages an Application", name)
		}
	}
	bare, mine, theirs := staging("web", "", nil), staging("web", byShop, nil), staging("web", "agent:acme/agenity/wiki", nil)
	plain, shop, wiki := app("web", "x", nil, nil), app("web", "x", shopMark, nil), app("web", "x", map[string]string{Label: "wiki"}, nil)
	for _, c := range []struct {
		name           string
		proposed, main *unstructured.Unstructured
		want           bool
	}{
		{"new without a mark", plain, nil, false}, {"new with a mark", shop, nil, true}, {"a mark on one without", shop, plain, true},
		{"the same mark", shop, shop, false}, {"another mark", wiki, shop, true}, {"the mark left out", plain, shop, false},
		{"new and staged", mine, nil, true}, {"staged where main is not", mine, bare, true}, {"the same staging", mine, mine, false},
		{"another's staging", theirs, mine, true}, {"the staging left out", bare, mine, false},
	} {
		if got := Forged(c.proposed, c.main); got != c.want {
			t.Errorf("%s: forged=%v, want %v", c.name, got, c.want)
		}
	}
}

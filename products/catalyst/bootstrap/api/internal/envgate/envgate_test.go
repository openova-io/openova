package envgate

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
)

type cache map[string]*unstructured.Unstructured

func (c cache) Get(_, kind, ns, name string) *unstructured.Unstructured {
	return c[kind+"/"+ns+"/"+name]
}

func (c cache) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	return make(chan intent.CacheEvent), func() {}
}

func app(environment string, labels map[string]string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"spec": map[string]any{"environmentRef": environment}}}
	obj.SetName("shop")
	obj.SetNamespace("acme")
	obj.SetLabels(labels)
	return obj
}

type rig struct {
	git   *fake.Writer
	live  cache
	calls int
	body  string
	match string
	// while runs when the route behind the gate does.
	while func(context.Context)
}

func newRig(t *testing.T) *rig {
	w := fake.New()
	t.Cleanup(w.Close)
	return &rig{git: w, live: cache{}}
}

func (r *rig) put(t *testing.T, live, file *unstructured.Unstructured) {
	t.Helper()
	if live != nil {
		r.live["application/acme/shop"] = live
	}
	if file != nil {
		b, err := intent.Serialize(file)
		if err != nil {
			t.Fatal(err)
		}
		r.git.Put(intent.TenantRepo("acme"), intent.ApplicationPath("shop"), b)
	}
}

// call sends a request of a person whom the record of acme gives role and
// environments through the record's own admission and the gate.
func (r *rig) call(t *testing.T, role string, environments []any, method, path, body, match string) (int, map[string]string) {
	t.Helper()
	gate := New(func(context.Context, string) (intent.Deps, error) {
		return intent.Deps{Git: r.git, Cache: r.live, ClusterID: "c"}, nil
	}, func(http.ResponseWriter, *http.Request) (string, string, bool) { return "acme", "c", true }, nil)
	next := func(w http.ResponseWriter, q *http.Request) {
		b, _ := io.ReadAll(q.Body)
		r.calls++
		r.body, r.match = string(b), q.Header.Get("If-Match")
		if r.while != nil {
			r.while(q.Context())
		}
		w.WriteHeader(http.StatusOK)
	}
	router := chi.NewRouter()
	router.Post(orgaccess.ApplicationsPath, gate.Create(next))
	router.Post(orgaccess.InstancesPath, gate.Instance(next))
	router.Put(orgaccess.ApplicationsPath+"/{name}", gate.Change(next))
	router.Delete(orgaccess.ApplicationsPath+"/{name}", gate.Change(next))

	entry := map[string]any{"email": "dev@acme.example", "role": role}
	if environments != nil {
		entry["environments"] = environments
	}
	acme := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "orgs.openova.io/v1", "kind": "Organization",
		"metadata": map[string]any{"name": "acme"}, "spec": map[string]any{"owners": []any{entry}}}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{orgroster.Resource: "OrganizationList"}, acme)
	records := orgaccess.Records{Cluster: func() (dynamic.Interface, error) { return dyn, nil }, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	req := httptest.NewRequest(method, path+"?namespace=acme", strings.NewReader(body))
	if match != "" {
		req.Header.Set("If-Match", match)
	}
	req, status, code, detail := records.Admit(req, orgaccess.Scope{Org: "acme"}, "dev@acme.example")
	if status != 0 {
		return status, map[string]string{"error": code, "detail": detail}
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	out := map[string]string{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

var one, two = []any{"acme-dev"}, []any{"acme-dev", "acme-test"}

const shop = orgaccess.ApplicationsPath + "/shop"

func TestCreate(t *testing.T) {
	for name, c := range map[string]struct {
		role   string
		has    []any
		body   string
		status int
		code   string
		into   string // the Environment that reaches the route
	}{
		"his Environment":               {"developer", one, `{"name":"shop","environmentRef":"acme-dev"}`, 200, "", "acme-dev"},
		"the second of two":             {"developer", two, `{"environmentRef":" acme-test "}`, 200, "", "acme-test"},
		"none named, he has one":        {"developer", one, `{"name":"shop"}`, 200, "", "acme-dev"},
		"none named, he has two":        {"developer", two, `{"name":"shop","environmentRef":""}`, 400, "environment-required", ""},
		"another one":                   {"developer", one, `{"environmentRef":"acme-prod"}`, 403, "outside-environment", ""},
		"another one in another case":   {"developer", one, `{"ENVIRONMENTREF":"acme-prod"}`, 403, "outside-environment", ""},
		"his and another one":           {"developer", one, `{"environmentRef":"acme-dev","environmentref":"acme-prod"}`, 403, "outside-environment", ""},
		"both of his at once":           {"developer", two, `{"environmentRef":"acme-dev","environmentref":"acme-test"}`, 403, "outside-environment", ""},
		"a prefix of his":               {"developer", one, `{"environmentRef":"acme-de"}`, 403, "outside-environment", ""},
		"a list":                        {"developer", one, `{"environmentRef":["acme-dev"]}`, 400, "invalid-body", ""},
		"no object":                     {"developer", one, `null`, 400, "invalid-body", ""},
		"an empty body":                 {"developer", one, ``, 400, "invalid-body", ""},
		"a developer without any":       {"developer", nil, `{"environmentRef":"acme-dev"}`, 403, "org-admin-required", ""},
		"a developer with an empty one": {"developer", []any{""}, `{"environmentRef":""}`, 403, "org-admin-required", ""},
		"a viewer with a list":          {"viewer", one, `{"environmentRef":"acme-dev"}`, 403, "org-admin-required", ""},
		"an admin, any":                 {"admin", nil, `{"environmentRef":"acme-prod"}`, 200, "", "acme-prod"},
		"an admin with a list":          {"admin", one, `{"environmentRef":"acme-prod"}`, 200, "", "acme-prod"},
	} {
		r := newRig(t)
		status, out := r.call(t, c.role, c.has, http.MethodPost, orgaccess.ApplicationsPath, c.body, "")
		if status != c.status || out["error"] != c.code || (r.calls == 1) != (c.status == 200) {
			t.Errorf("%s: %d %v, the route ran %d times; want %d %s", name, status, out, r.calls, c.status, c.code)
			continue
		}
		if c.into == "" {
			continue
		}
		got := map[string]any{}
		if err := json.Unmarshal([]byte(r.body), &got); err != nil || got["environmentRef"] != c.into || strings.Contains(c.body, `"name"`) && got["name"] != "shop" {
			t.Errorf("%s: the route got %s", name, r.body)
		}
	}
}

// TestInstance: the dialog's route names the Environment in another field, and
// an Application that the new one reuses has to be of the person's too.
func TestInstance(t *testing.T) {
	his, other := app("acme-dev", nil), app("acme-prod", nil)
	for name, c := range map[string]struct {
		role   string
		live   *unstructured.Unstructured
		body   string
		status int
		code   string
	}{
		"his Environment":                {"developer", nil, `{"name":"web","environment":"acme-dev"}`, 200, ""},
		"none named":                     {"developer", nil, `{"name":"web"}`, 200, ""},
		"another one":                    {"developer", nil, `{"environment":"acme-prod"}`, 403, "outside-environment"},
		"another one in another case":    {"developer", nil, `{"environment":"acme-dev","Environment":"acme-prod"}`, 403, "outside-environment"},
		"reuses his":                     {"developer", his, `{"backing":[{"mode":"reuse","instance":"shop"}]}`, 200, ""},
		"reuses another's":               {"developer", other, `{"backing":[{"mode":"reuse","instance":"shop"}]}`, 403, "outside-environment"},
		"reuses another's, second":       {"developer", other, `{"backing":[{"mode":"create"},{"mode":" REUSE ","instance":" shop "}]}`, 403, "outside-environment"},
		"reuses another's, another case": {"developer", other, `{"Backing":[{"Mode":"reuse","INSTANCE":"shop"}]}`, 403, "outside-environment"},
		"reuses the platform's":          {"developer", app("acme-dev", map[string]string{intent.BootstrapOwnedLabel: "true"}), `{"backing":[{"instance":"shop"}]}`, 403, "outside-environment"},
		"reuses none that runs":          {"developer", nil, `{"backing":[{"instance":"shop"}]}`, 404, "application-not-found"},
		"a body of another shape":        {"developer", nil, `{"backing":"shop"}`, 400, "invalid-body"},
		"an admin reuses any":            {"admin", other, `{"environment":"acme-prod","backing":[{"mode":"reuse","instance":"shop"}]}`, 200, ""},
		"a viewer":                       {"viewer", his, `{"environment":"acme-dev"}`, 403, "org-admin-required"},
	} {
		r := newRig(t)
		r.put(t, c.live, nil)
		status, out := r.call(t, c.role, one, http.MethodPost, orgaccess.InstancesPath, c.body, "")
		if status != c.status || out["error"] != c.code || (r.calls == 1) != (c.status == 200) {
			t.Errorf("%s: %d %v, the route ran %d times; want %d %s", name, status, out, r.calls, c.status, c.code)
		}
		if c.role == "developer" && r.calls == 1 && !strings.Contains(r.body, `"environment":"acme-dev"`) {
			t.Errorf("%s: the route got %s", name, r.body)
		}
	}
}

func TestChange(t *testing.T) {
	his, other := app("acme-dev", nil), app("acme-prod", nil)
	for name, c := range map[string]struct {
		role       string
		has        []any
		live, file *unstructured.Unstructured
		match      string
		status     int
		code       string
	}{
		"his":                     {"developer", one, his, his, "", 200, ""},
		"of another Environment":  {"developer", one, other, other, "", 403, "outside-environment"},
		"his in the cluster only": {"developer", one, his, other, "", 403, "outside-environment"},
		"his in Git only":         {"developer", one, other, his, "", 403, "outside-environment"},
		"of no Environment":       {"developer", one, app("", nil), app("", nil), "", 403, "outside-environment"},
		"the platform's in it":    {"developer", one, app("acme-dev", map[string]string{intent.BootstrapOwnedLabel: "true"}), his, "", 403, "outside-environment"},
		"not running":             {"developer", one, nil, his, "", 404, "application-not-found"},
		"without any Environment": {"developer", nil, his, his, "", 403, "org-admin-required"},
		"a viewer with a list":    {"viewer", one, his, his, "", 403, "org-admin-required"},
		"an admin, anywhere":      {"admin", nil, other, other, "", 200, ""},
	} {
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			r := newRig(t)
			r.put(t, c.live, c.file)
			status, out := r.call(t, c.role, c.has, method, shop, `{"version":"2.0.0"}`, c.match)
			if status != c.status || out["error"] != c.code || (r.calls == 1) != (c.status == 200) {
				t.Errorf("%s, %s: %d %v, the route ran %d times; want %d %s", method, name, status, out, r.calls, c.status, c.code)
			}
		}
	}
}

// TestChangeLandsOnTheFileThatWasJudged: an update carries the blob of the file
// the gate read, a caller with an older one is a conflict, and while the route
// runs nobody else commits an Application of the Organization.
func TestChangeLandsOnTheFileThatWasJudged(t *testing.T) {
	r := newRig(t)
	r.put(t, app("acme-dev", nil), app("acme-dev", nil))
	_, blob, err := intent.ReadApplication(t.Context(), intent.Deps{Git: r.git}, "acme", "shop")
	if err != nil {
		t.Fatal(err)
	}
	held := false
	r.while = func(context.Context) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := intent.Exclusive(ctx, "acme", "other")
		held = err != nil
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		held = false
		if status, out := r.call(t, "developer", one, method, shop, `{}`, ""); status != 200 || !held {
			t.Fatalf("%s: %d %v, the files are held: %v", method, status, out, held)
		}
	}
	if status, _ := r.call(t, "developer", one, http.MethodPut, shop, `{}`, ""); status != 200 || r.match != `"`+blob+`"` {
		t.Fatalf("%d, If-Match %q, want the blob %q", status, r.match, blob)
	}
	n := r.calls
	if status, out := r.call(t, "developer", one, http.MethodPut, shop, `{}`, `"older"`); status != http.StatusConflict || r.calls != n {
		t.Fatalf("an older file: %d %v", status, out)
	}
	if ctx, release, err := intent.Exclusive(t.Context(), "acme", "other"); err != nil || ctx == nil {
		t.Fatalf("the files are still held: %v", err)
	} else {
		release()
	}
}

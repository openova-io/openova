package compliance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// frameworkObject is the sample model of testdata with the frameworks given.
func frameworkObject(t *testing.T, frameworks ...map[string]any) *Model {
	t.Helper()
	obj := loadObject(t, "model-sample.yaml")
	if frameworks != nil {
		list := []any{}
		for _, f := range frameworks {
			list = append(list, f)
		}
		obj.Object["spec"].(map[string]any)["frameworks"] = list
	}
	m, err := LoadModel(obj)
	if err != nil {
		t.Fatalf("LoadModel: %v", err)
	}
	return m
}

// mappedFramework is a valid mapped framework on the checks of model-sample.yaml.
func mappedFramework() map[string]any {
	return map[string]any{"id": "fw-a", "title": "A", "type": "mapped", "status": "draft", "source": "s", "reviewedBy": "", "reviewedOn": "",
		"controlCount": 7, "controls": []any{
			map[string]any{"id": "X-1", "title": "One", "checks": []any{"probes-present", "multi-replica-drainability"}},
			map[string]any{"id": "X-2", "title": "Two", "checks": []any{"forbid-nodeport-service"}}}}
}

func nativeFramework() map[string]any {
	return map[string]any{"id": "fw-n", "title": "N", "type": "native", "status": "reviewed", "source": "s", "reviewedBy": "R", "reviewedOn": "2026-12-02",
		"nativeReport": "bench-1", "notAssessed": []any{map[string]any{"prefix": "1.", "reason": "Node files the distribution does not have."}}}
}

func TestLoadFrameworks(t *testing.T) {
	if m := frameworkObject(t); len(m.Frameworks) != 0 {
		t.Fatalf("a model with no frameworks (a policy chart before CMP-121) has none, got %+v", m.Frameworks)
	}
	m := frameworkObject(t, mappedFramework(), nativeFramework())
	want := []Framework{
		{ID: "fw-a", Title: "A", Type: FrameworkMapped, Status: FrameworkDraft, ControlCount: 7, Controls: []FrameworkControl{
			{ID: "X-1", Title: "One", Checks: []string{"probes-present", "multi-replica-drainability"}},
			{ID: "X-2", Title: "Two", Checks: []string{"forbid-nodeport-service"}}}},
		{ID: "fw-n", Title: "N", Type: FrameworkNative, Status: FrameworkReviewed, NativeReport: "bench-1", NotAssessed: []string{"1."}},
	}
	if !reflect.DeepEqual(m.Frameworks, want) {
		t.Fatalf("frameworks %+v, want %+v", m.Frameworks, want)
	}
}

func TestLoadFrameworksRules(t *testing.T) {
	edit := func(f map[string]any, key string, v any) map[string]any {
		if v == nil {
			delete(f, key)
		} else {
			f[key] = v
		}
		return f
	}
	cases := []struct {
		name       string
		frameworks []map[string]any
		want       string
	}{
		{"a control names a check the model does not have",
			[]map[string]any{edit(mappedFramework(), "controls", []any{map[string]any{"id": "X-1", "title": "One", "checks": []any{"gone"}}})},
			`frameworks[0].controls[0].checks: "gone" is not a check of the model`},
		{"a control with no check", []map[string]any{edit(mappedFramework(), "controls", []any{map[string]any{"id": "X-1", "title": "One"}})},
			"frameworks[0].controls[0].checks: required"},
		{"two controls with one id", []map[string]any{edit(mappedFramework(), "controls", []any{
			map[string]any{"id": "X-1", "title": "One", "checks": []any{"probes-present"}}, map[string]any{"id": "X-1", "title": "Two", "checks": []any{"probes-present"}}})},
			`frameworks[0].controls[1].id: "X-1" is not unique in the framework`},
		{"two frameworks with one id", []map[string]any{mappedFramework(), mappedFramework()}, `frameworks[1].id: "fw-a" is not unique`},
		{"a mapped framework with fewer controls in its edition than it lists", []map[string]any{edit(mappedFramework(), "controlCount", 1)},
			"frameworks[0].controlCount: 1 is outside 2..5000"},
		{"a mapped framework with no controlCount", []map[string]any{edit(mappedFramework(), "controlCount", nil)}, "frameworks[0].controlCount: required"},
		{"a mapped framework with a report", []map[string]any{edit(mappedFramework(), "nativeReport", "bench-1")},
			"frameworks[0]: a mapped framework has no nativeReport and no notAssessed"},
		{"a native framework with no report", []map[string]any{edit(nativeFramework(), "nativeReport", nil)}, "frameworks[0].nativeReport: required"},
		{"a native framework with controls", []map[string]any{edit(nativeFramework(), "controls", mappedFramework()["controls"])},
			"frameworks[0]: a native framework has no controls and no controlCount"},
		{"an empty prefix", []map[string]any{edit(nativeFramework(), "notAssessed", []any{map[string]any{"prefix": ""}})}, "frameworks[0].notAssessed[0].prefix: required"},
		{"a type that is not mapped or native", []map[string]any{edit(mappedFramework(), "type", "other")}, `frameworks[0].type: "other" is not mapped or native`},
		{"a status that is not draft or reviewed", []map[string]any{edit(mappedFramework(), "status", "final")}, `frameworks[0].status: "final" is not draft or reviewed`},
		{"no title", []map[string]any{edit(mappedFramework(), "title", nil)}, "frameworks[0].title: required"},
		{"an id that is no identifier", []map[string]any{edit(mappedFramework(), "id", "Fw A")}, `frameworks[0].id: "Fw A" is not a lower-case identifier`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := loadObject(t, "model-sample.yaml")
			list := []any{}
			for _, f := range tc.frameworks {
				list = append(list, f)
			}
			obj.Object["spec"].(map[string]any)["frameworks"] = list
			if _, err := LoadModel(obj); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadModel: %v, want an error with %q", err, tc.want)
			}
		})
	}
}

// frameworkFixture is postureFixture (route R2 counts replicas 1 pass 1 fail,
// probes 2 pass, requests 1 pass, hpa nothing in the denominator, nodeport 1
// pass 1 fail) with four frameworks.
func frameworkFixture(t *testing.T) *ReadModel {
	t.Helper()
	rm := postureFixture(t, true)
	m := testModel()
	m.Frameworks = []Framework{
		{ID: "fw", Title: "Mapped", Type: FrameworkMapped, Status: FrameworkReviewed, ControlCount: 10, Controls: []FrameworkControl{
			{ID: "C-1", Title: "Replicas", Checks: []string{"replicas"}},         // a fail: fail
			{ID: "C-2", Title: "Probes", Checks: []string{"probes", "requests"}}, // pass in both: pass
			{ID: "C-3", Title: "Scaling", Checks: []string{"requests", "hpa"}},   // hpa has no denominator: not-measured
			{ID: "C-4", Title: "Health", Checks: []string{"probes"}},             // pass
		}},
		{ID: "dr", Title: "Draft", Type: FrameworkMapped, Status: FrameworkDraft, ControlCount: 3, Controls: []FrameworkControl{
			{ID: "D-1", Title: "Ports", Checks: []string{"nodeport"}}}},
		{ID: "nat", Title: "Native", Type: FrameworkNative, Status: FrameworkReviewed, NativeReport: "bench", NotAssessed: []string{"1."}},
		{ID: "gone", Title: "Missing report", Type: FrameworkNative, Status: FrameworkReviewed, NativeReport: "absent"},
	}
	rm.models["c"] = m
	return rm
}

var benchReports = []NativeReport{
	{Name: "bench", Measured: true, Controls: []NativeControl{
		{ID: "1.1.1", Title: "Node file", Result: Pass},     // under the prefix 1.: not assessed
		{ID: "5.1.1", Title: "Roles", Result: Pass},         // pass
		{ID: "5.2.1", Title: "Privileged", Result: Fail},    // fail
		{ID: "5.4.1", Title: "Manual", Result: NotMeasured}, // no automated check: not assessed
		{ID: "5.7.1", Title: "Namespaces", Result: Pass},    // pass
		{ID: "10.1", Title: "Not under 1.", Result: Pass},   // pass: the prefix 1. does not start 10.
	}},
	{Name: "unread", Measured: false},
}

// serveFrameworks answers one GET of route R15 with the session given (nil: none)
// and the benchmark reader given to the read model (nil: none).
func serveFrameworks(t *testing.T, rm *ReadModel, bench func(string) ([]NativeReport, error), claims *auth.Claims, path string) (int, map[string]any) {
	t.Helper()
	rm.BenchmarksFrom(bench)
	r := chi.NewRouter()
	Register(r, Deps{Target: func(*http.Request) (Target, bool) {
		return Target{Cluster: "c", Model: rm, Stream: NewStream(4)}, true
	}})
	req := httptest.NewRequest(http.MethodGet, strings.Replace(BaseSovereign, "{id}", "s1", 1)+path, nil)
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("GET %s: HTTP %d, body %q is not a JSON object: %v", path, rec.Code, rec.Body.String(), err)
	}
	return rec.Code, body
}

var (
	owner    = &auth.Claims{Email: "o@example.org", Tier: "owner"}
	orgAdmin = &auth.Claims{Email: "a@example.org", Tier: auth.OrgScopedTier}
	viewer   = &auth.Claims{Email: "v@example.org", Tier: "viewer"}
	admin    = &auth.Claims{Email: "s@example.org", Tier: "admin"}
	realm    = &auth.Claims{Email: "r@example.org", Tier: "viewer", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-admin"}}}
)

func bench(cluster string) ([]NativeReport, error) {
	if cluster != "c" {
		return nil, errors.New("not this cluster")
	}
	return benchReports, nil
}

const frameworkFields = "id|type|draft|score|coverage|controls.pass|controls.fail|controls.notMeasured|notAssessed|reason"

func TestFrameworksRouteScores(t *testing.T) {
	fields := strings.Split(frameworkFields, "|")
	code, body := serveFrameworks(t, frameworkFixture(t), bench, owner, "/frameworks")
	if code != http.StatusOK {
		t.Fatalf("R15: HTTP %d %v", code, body)
	}
	// fw: C-1 fail, C-2 pass, C-3 not-measured, C-4 pass: score floor(100*2/3) = 66,
	// coverage floor(100*3/4) = 75, 10-4 = 6 not assessed. nat: 5.1.1, 5.7.1 and 10.1
	// pass, 5.2.1 fails: 75, coverage 100; 1.1.1 (prefix) and 5.4.1 (no check) not
	// assessed. gone: no report, no score. The draft dr is not listed.
	want := []string{
		"fw|mapped|false|66|75|2|1|1|6|null",
		"nat|native|false|75|100|3|1|0|2|null",
		"gone|native|false|null|null|0|0|0|0|The scanner has written no benchmark report absent in this cluster",
	}
	if got := pick(body["items"], fields...); !reflect.DeepEqual(got, want) {
		t.Errorf("R15 %q, want %q", got, want)
	}
	_, body = serveFrameworks(t, frameworkFixture(t), bench, owner, "/frameworks?drafts=true")
	if got := pick(body["items"], "id", "draft", "score", "notAssessed"); !reflect.DeepEqual(got, []string{"fw|false|66|6", "dr|true|0|2", "nat|false|75|2", "gone|false|null|0"}) {
		t.Errorf("R15 with drafts %q, want the draft dr marked draft; its one control D-1 fails (nodeport 1 fail): score 0", got)
	}
}

func TestFrameworksRouteDraftsAndScope(t *testing.T) {
	rm := frameworkFixture(t)
	for _, tc := range []struct {
		name   string
		claims *auth.Claims
		path   string
		code   int
		want   string // the error code, or the ids listed
	}{
		{"an Organization session asks for drafts", orgAdmin, "/frameworks?drafts=true", http.StatusForbidden, "forbidden"},
		{"no session asks for drafts", nil, "/frameworks?drafts=true", http.StatusForbidden, "forbidden"},
		{"a viewer asks for drafts", viewer, "/frameworks?drafts=true", http.StatusForbidden, "forbidden"},
		{"a viewer asks for a draft", viewer, "/frameworks/dr?drafts=true", http.StatusForbidden, "forbidden"},
		{"a viewer without drafts", viewer, "/frameworks", http.StatusOK, "fw,nat,gone"},
		{"an admin asks for drafts", admin, "/frameworks?drafts=true", http.StatusOK, "fw,dr,nat,gone"},
		{"the realm role catalyst-admin asks for drafts", realm, "/frameworks?drafts=true", http.StatusOK, "fw,dr,nat,gone"},
		{"drafts is not a boolean", owner, "/frameworks?drafts=yes", http.StatusBadRequest, "invalid-parameter"},
		{"an Organization session without drafts", orgAdmin, "/frameworks", http.StatusOK, "fw,nat,gone"},
		{"the scope of an Organization leaves out the native frameworks", owner, "/frameworks?drafts=true&scope=organization&scopeId=acme", http.StatusOK, "fw,dr"},
		{"a draft without drafts is not found", owner, "/frameworks/dr", http.StatusNotFound, "framework-not-found"},
		{"an unknown framework is not found", owner, "/frameworks/nope", http.StatusNotFound, "framework-not-found"},
		{"a native framework at the scope of an Organization", owner, "/frameworks/nat?scope=organization&scopeId=acme", http.StatusBadRequest, "invalid-parameter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, body := serveFrameworks(t, rm, bench, tc.claims, tc.path)
			got, _ := body["error"].(string)
			if code == http.StatusOK {
				got = strings.Join(pick(body["items"], "id"), ",")
			}
			if code != tc.code || got != tc.want {
				t.Fatalf("GET %s: HTTP %d %q, want %d %q (%v)", tc.path, code, got, tc.code, tc.want, body)
			}
		})
	}
}

// TestFrameworksDraftsAsTheScreenAsks reads R15 as screen S9 does (CMP-123): an
// Organization user's session asks without drafts, a sovereign-admin's with
// drafts=true. The server hides the draft dr from the first, in the list and as
// one framework, and returns it to the second marked draft. A page that asked
// for the drafts in an Organization user's session would be refused, also when
// the session holds the realm role catalyst-admin.
func TestFrameworksDraftsAsTheScreenAsks(t *testing.T) {
	rm := frameworkFixture(t)
	orgRealm := &auth.Claims{Email: "a@example.org", Tier: auth.OrgScopedTier, RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-admin"}}}
	for _, tc := range []struct {
		name      string
		claims    *auth.Claims
		list, one string
		listed    string // id|draft of every framework listed
		code      int    // of the framework dr
		dr        string // its draft field, or the error code
		asked     int    // the answer to /frameworks?drafts=true
	}{
		{"an Organization user's session", orgAdmin, "/frameworks", "/frameworks/dr", "fw|false,nat|false,gone|false", http.StatusNotFound, "framework-not-found", http.StatusForbidden},
		{"an Organization user's session with the realm role catalyst-admin", orgRealm, "/frameworks", "/frameworks/dr", "fw|false,nat|false,gone|false", http.StatusNotFound, "framework-not-found", http.StatusForbidden},
		{"a sovereign-admin's session", admin, "/frameworks?drafts=true", "/frameworks/dr?drafts=true", "fw|false,dr|true,nat|false,gone|false", http.StatusOK, "true", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, body := serveFrameworks(t, rm, bench, tc.claims, tc.list)
			if got := strings.Join(pick(body["items"], "id", "draft"), ","); code != http.StatusOK || got != tc.listed {
				t.Fatalf("GET %s: HTTP %d %q, want 200 %q", tc.list, code, got, tc.listed)
			}
			code, body = serveFrameworks(t, rm, bench, tc.claims, tc.one)
			got, _ := body["error"].(string)
			if code == http.StatusOK {
				got = pick([]any{body["framework"]}, "draft")[0]
			}
			if code != tc.code || got != tc.dr {
				t.Fatalf("GET %s: HTTP %d %q, want %d %q (%v)", tc.one, code, got, tc.code, tc.dr, body)
			}
			if code, body = serveFrameworks(t, rm, bench, tc.claims, "/frameworks?drafts=true"); code != tc.asked {
				t.Fatalf("GET /frameworks?drafts=true: HTTP %d, want %d (%v)", code, tc.asked, body)
			}
		})
	}
}

func TestFrameworkRouteControls(t *testing.T) {
	code, body := serveFrameworks(t, frameworkFixture(t), bench, owner, "/frameworks/fw")
	if code != http.StatusOK {
		t.Fatalf("R15 fw: HTTP %d %v", code, body)
	}
	if got := pick([]any{body["framework"]}, strings.Split(frameworkFields, "|")...); !reflect.DeepEqual(got, []string{"fw|mapped|false|66|75|2|1|1|6|null"}) {
		t.Errorf("R15 fw framework %q", got)
	}
	var controls []struct {
		ID, Status string
		Checks     []frameworkCheckRow
	}
	b, _ := json.Marshal(body["controls"])
	_ = json.Unmarshal(b, &controls)
	want := `[{C-1 fail [{replicas 1 1 1}]} {C-2 pass [{probes 0 2 0} {requests 0 1 2}]} {C-3 not-measured [{requests 0 1 2} {hpa 0 0 3}]} {C-4 pass [{probes 0 2 0}]}]`
	if got := fmt.Sprint(controls); got != want {
		t.Errorf("R15 fw controls %s, want %s", got, want)
	}
	_, body = serveFrameworks(t, frameworkFixture(t), bench, owner, "/frameworks/nat")
	if got := pick(body["controls"], "id", "status", "checks"); !reflect.DeepEqual(got, []string{"5.1.1|pass|[]", "5.2.1|fail|[]", "5.7.1|pass|[]", "10.1|pass|[]"}) {
		t.Errorf("R15 nat controls %q, want the four assessed controls of the report", got)
	}
	if code, body = serveFrameworks(t, frameworkFixture(t), bench, owner, "/frameworks/dr?drafts=true"); code != http.StatusOK || pick([]any{body["framework"]}, "draft")[0] != "true" {
		t.Errorf("R15 dr with drafts: HTTP %d %v, want the draft marked draft", code, body)
	}
}

func TestFrameworksNativeWithoutResults(t *testing.T) {
	rm := frameworkFixture(t)
	m := rm.models["c"]
	m.Frameworks = append(m.Frameworks, Framework{ID: "unread", Title: "U", Type: FrameworkNative, Status: FrameworkReviewed, NativeReport: "unread"})
	for _, tc := range []struct {
		name  string
		bench func(string) ([]NativeReport, error)
		id    string
		want  string
	}{
		{"a report with no summary", bench, "unread", "unread|null|null|0|0|0|0|The benchmark report unread has no results yet"},
		{"reports that cannot be read", func(string) ([]NativeReport, error) { return nil, errors.New("kind not registered") }, "nat",
			"nat|null|null|0|0|0|0|The benchmark report bench cannot be read: kind not registered"},
		{"no reader wired", nil, "nat", "nat|null|null|0|0|0|0|The benchmark report bench cannot be read: the API has no reader of them"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, body := serveFrameworks(t, rm, tc.bench, owner, "/frameworks/"+tc.id)
			got := pick([]any{body["framework"]}, "id", "score", "coverage", "controls.pass", "controls.fail", "controls.notMeasured", "notAssessed", "reason")
			if code != http.StatusOK || got[0] != tc.want || len(body["controls"].([]any)) != 0 {
				t.Fatalf("R15 %s: HTTP %d %q controls %v, want %q and no control", tc.id, code, got, body["controls"], tc.want)
			}
		})
	}
}

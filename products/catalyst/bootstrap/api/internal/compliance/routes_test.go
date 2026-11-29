package compliance

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// factsResolver answers the facts of the subjects it lists; any other subject
// has none.
type factsResolver map[SubjectKey]Subject

func (factsResolver) TopOwner(cluster, namespace, kind, name string) SubjectKey {
	return SubjectKey{Cluster: cluster, Namespace: namespace, Kind: kind, Name: name}
}

func (r factsResolver) Subject(k SubjectKey) Subject {
	if s, ok := r[k]; ok {
		return s
	}
	return Subject{Key: k, Exposure: "other"}
}

func (factsResolver) Now() time.Time { return time.Time{} }

func wl(ns, name string) SubjectKey {
	return SubjectKey{Cluster: "c", Namespace: ns, Kind: "Deployment", Name: name}
}

// postureFixture is cluster c scored with testModel: web and db of the
// Organization acme (Environment acme-prod, of type prod), coredns in
// kube-system (exempt from every check), prom in monitoring (exempt from probes).
func postureFixture(t *testing.T, withModel bool) *ReadModel {
	t.Helper()
	web, db, dns, prom := wl("acme", "web"), wl("acme", "db"), wl("kube-system", "coredns"), wl("monitoring", "prom")
	org := func(k SubjectKey, app string) Subject {
		return Subject{Key: k, Organization: "acme", Environment: "acme-prod", EnvironmentType: "prod", Application: app, Exposure: "production"}
	}
	res := factsResolver{web: org(web, "web"), db: org(db, "db")}
	at := time.Date(2026, 11, 20, 9, 0, 4, 0, time.UTC)
	f := func(k SubjectKey, check string, r Result) Finding {
		return Finding{Check: check, Source: SourceKyverno, Subject: k, Result: r, Message: check + " " + string(r), ObservedAt: at,
			Evidence: ObjectRef{APIVersion: "wgpolicyk8s.io/v1alpha2", Kind: "PolicyReport", Namespace: k.Namespace, Name: "r"}}
	}
	by := map[string][]Finding{"r": {
		f(web, "replicas", Fail), f(web, "probes", Pass), f(web, "requests", Pass), f(web, "nodeport", Pass),
		f(db, "nodeport", Fail), f(db, "probes", Pass),
		f(dns, "replicas", Pass),
		f(prom, "replicas", Pass), f(prom, "probes", Fail),
	}}
	rm := NewReadModel(nil, res, fakeAdapter{by: by})
	if withModel {
		rm.models["c"] = testModel()
	}
	rm.Apply(report("r", k8scache.EventAdded))
	return rm
}

// serve answers one GET of the routes registered for the read model.
func serve(t *testing.T, rm *ReadModel, path string) (int, map[string]any) {
	t.Helper()
	r := chi.NewRouter()
	Register(r, Deps{Target: func(*http.Request) (Target, bool) {
		return Target{Cluster: "c", Model: rm, Stream: NewStream(4), Modes: func() map[string]string { return map[string]string{"replicas": "enforce"} }}, rm != nil
	}})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, strings.Replace(BaseSovereign, "{id}", "s1", 1)+path, nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("GET %s: HTTP %d, body %q is not a JSON object: %v", path, rec.Code, rec.Body.String(), err)
	}
	return rec.Code, body
}

// pick returns the values of the fields of every item of a list, as "a|b|..." lines.
func pick(items any, fields ...string) []string {
	out := []string{}
	for _, it := range items.([]any) {
		var vals []string
		for _, f := range fields {
			v := it
			for _, p := range strings.Split(f, ".") {
				m, _ := v.(map[string]any) // a null object has null fields
				v = m[p]
			}
			b, _ := json.Marshal(v)
			vals = append(vals, strings.Trim(string(b), `"`))
		}
		out = append(out, strings.Join(vals, "|"))
	}
	return out
}

func TestSubjectRouteOneRowPerCheck(t *testing.T) {
	rm := postureFixture(t, true)
	code, body := serve(t, rm, "/subjects/c/acme/deployment/web")
	if code != http.StatusOK {
		t.Fatalf("R5 web: HTTP %d %v", code, body)
	}
	// replicas fails (2 of 18 lost), probes, requests and nodeport pass, hpa
	// has no finding: floor(100 * 16 / 18) = 88, level L4.
	rows := pick(body["findings"], "check", "result", "reportedResult", "evidence.kind", "observedAt")
	want := []string{"replicas|fail|fail|PolicyReport|2026-11-20T09:00:04Z", "probes|pass|pass|PolicyReport|2026-11-20T09:00:04Z",
		"requests|pass|pass|PolicyReport|2026-11-20T09:00:04Z", "hpa|not-measured|not-measured|null|null", "nodeport|pass|pass|PolicyReport|2026-11-20T09:00:04Z"}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("R5 web findings %q, want %q", rows, want)
	}
	if s := pick([]any{body["subject"]}, "score", "level", "capped", "organization", "application", "counts.pass", "counts.notMeasured"); s[0] != "88|L4|false|acme|web|3|1" {
		t.Errorf("R5 web subject %q, want 88|L4|false|acme|web|3|1", s[0])
	}
	if d, ok := body["decisions"].([]any); !ok || len(d) != 0 {
		t.Errorf("R5 decisions %v, want an empty list", body["decisions"])
	}
	// The exempt namespace: what the producer said, and exempt in effect; no score.
	_, body = serve(t, rm, "/subjects/c/kube-system/Deployment/coredns")
	if rows := pick(body["findings"], "result", "reportedResult"); !reflect.DeepEqual(rows, []string{"exempt|pass", "exempt|not-measured", "exempt|not-measured", "exempt|not-measured", "exempt|not-measured"}) {
		t.Errorf("R5 coredns findings %q, want every check exempt, replicas reported pass", rows)
	}
	if s := pick([]any{body["subject"]}, "score", "level", "counts.exempt"); s[0] != "null||5" {
		t.Errorf("R5 coredns subject %q, want null||5", s[0])
	}
	for _, path := range []string{"/subjects/c/acme/Deployment/nope", "/subjects/other/acme/Deployment/web", "/subjects/c/_/Namespace/acme"} {
		if code, body := serve(t, rm, path); code != http.StatusNotFound || body["error"] != "scope-not-found" {
			t.Errorf("GET %s: HTTP %d %v, want 404 scope-not-found", path, code, body)
		}
	}
}

func TestPostureRouteOverallFromItsAxes(t *testing.T) {
	rm := postureFixture(t, true)
	for _, c := range []struct {
		query, want string // overall|level|partial|capped, then each axis value
	}{
		// reliability 10/12 = 83, capacity 4/4 = 100, exposure 8/16 = 50: round(((83 + 100) / 2 + 50) / 2) = 71.
		{"", "71|L3|false|false 83 100 50 null"},
		// web and db: reliability 8/10 = 80: round((90 + 50) / 2) = 70.
		{"?scope=organization&scopeId=acme", "70|L3|false|false 80 100 50 null"},
		// web alone: run (66 + 100) / 2 = 83, security 100: round(91.5) = 92.
		{"?scope=application&scopeId=acme/web", "92|L5|false|false 66 100 100 null"},
		// db alone: run 100, security 0, overall 50, under the cap of 74: capped.
		{"?scope=workload&scopeId=c/acme/deployment/db", "50|L2|false|true 100 null 0 null"},
		// every check exempt: no axis has a value.
		{"?scope=namespace&scopeId=c/kube-system", "null||true|false null null null null"},
	} {
		code, body := serve(t, rm, "/posture"+c.query)
		if code != http.StatusOK {
			t.Fatalf("R1 %s: HTTP %d %v", c.query, code, body)
		}
		got := pick([]any{body}, "overall", "level", "partial", "capped")[0] + " " + strings.Join(pick(body["axes"], "value"), " ")
		if got != c.want {
			t.Errorf("R1 %s: %q, want %q", c.query, got, c.want)
		}
		if cmp, _ := json.Marshal(body["comparison"]); string(cmp) != `{"capacity":100,"exposure":50,"reliability":83,"runtime":null}` {
			t.Errorf("R1 %s comparison %s, want the Sovereign's axis values", c.query, cmp)
		}
	}
}

func TestReadRoutesRefuseWhatTheyCannotAnswer(t *testing.T) {
	rm := postureFixture(t, true)
	for path, want := range map[string]string{
		"/posture?scope=tenant":                           "400 invalid-parameter scope",
		"/posture?scope=organization":                     "400 invalid-parameter scopeId",
		"/posture?scopeId=acme":                           "400 invalid-parameter scopeId",
		"/posture?scope=namespace&scopeId=acme":           "400 invalid-parameter scopeId",
		"/posture?region=b":                               "400 invalid-parameter region",
		"/posture?scope=organization&scopeId=nope":        "404 scope-not-found ",
		"/checks?axis=nope":                               "400 invalid-parameter axis",
		"/findings?check=nope":                            "400 invalid-parameter check",
		"/findings?result=failed":                         "400 invalid-parameter result",
		"/findings?limit=501":                             "400 invalid-parameter limit",
		"/findings?limit=0":                               "400 invalid-parameter limit",
		"/findings?cursor=%25%25":                         "400 invalid-parameter cursor",
		"/subjects?sort=age":                              "400 invalid-parameter sort",
		"/subjects?cursor=" + encodeKey(tagFindings, "x"): "400 invalid-parameter cursor",
	} {
		code, body := serve(t, rm, path)
		if got := strings.TrimSpace(fmt.Sprintf("%d %s %s", code, str(body["error"]), str(body["parameter"]))); got != strings.TrimSpace(want) {
			t.Errorf("GET %s: %q (%v), want %q", path, got, body, want)
		}
	}
	if code, body := serve(t, postureFixture(t, false), "/checks"); code != http.StatusServiceUnavailable || body["error"] != "model-not-loaded" {
		t.Errorf("a cluster with no model: HTTP %d %v, want 503 model-not-loaded", code, body)
	}
	if code, body := serve(t, nil, "/posture"); code != http.StatusServiceUnavailable || body["error"] != "not-wired" {
		t.Errorf("no aggregator: HTTP %d %v, want 503 not-wired", code, body)
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// encodeKey is a cursor as the routes write it: the base64 of a sort key.
func encodeKey(parts ...string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(keyOf(parts...)))
}

func TestChecksRouteCountsAndModes(t *testing.T) {
	code, body := serve(t, postureFixture(t, true), "/checks")
	if code != http.StatusOK {
		t.Fatalf("R2: HTTP %d %v", code, body)
	}
	got := pick(body["items"], "id", "mode", "weight", "mandatory", "counts.pass", "counts.fail", "counts.exempt", "counts.notMeasured", "passRate")
	want := []string{"replicas|enforce|2|false|1|1|1|1|50", "probes|null|4|false|2|0|2|0|100", "requests|null|4|false|1|0|1|2|100",
		"hpa|null|0|false|0|0|1|3|null", "nodeport|null|8|true|1|1|1|1|50"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("R2 %q, want %q", got, want)
	}
	if _, body = serve(t, postureFixture(t, true), "/checks?axis=exposure&scope=organization&scopeId=acme"); !reflect.DeepEqual(pick(body["items"], "id", "counts.pass", "counts.fail"), []string{"nodeport|1|1"}) {
		t.Errorf("R2 of axis exposure in acme: %v, want nodeport with one pass and one fail", body["items"])
	}
}

// pages reads every page of a listing with the limit and returns the rows.
func pages(t *testing.T, rm *ReadModel, path string, limit int, fields ...string) []string {
	t.Helper()
	var rows []string
	cursor := ""
	for n := 0; n < 50; n++ {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		code, body := serve(t, rm, path+sep+"limit="+strconv.Itoa(limit)+"&cursor="+cursor)
		if code != http.StatusOK {
			t.Fatalf("GET %s page %d: HTTP %d %v", path, n, code, body)
		}
		rows = append(rows, pick(body["items"], fields...)...)
		if cursor = str(body["nextCursor"]); cursor == "" {
			return rows
		}
	}
	t.Fatalf("GET %s: more than 50 pages", path)
	return nil
}

func TestFindingsRouteSortedAndPaged(t *testing.T) {
	rm := postureFixture(t, true)
	_, body := serve(t, rm, "/findings?limit=500")
	all := pick(body["items"], "subject.name", "check", "result")
	if len(all) != 20 || all[0] != "db|nodeport|fail" || all[1] != "web|replicas|fail" || all[2] != "db|hpa|not-measured" || all[19] != "prom|probes|exempt" {
		t.Fatalf("R3: %d rows %q; want 20 (4 subjects by 5 checks), the failures first, the exempt ones last", len(all), all)
	}
	if got := pages(t, rm, "/findings", 3, "subject.name", "check", "result"); !reflect.DeepEqual(got, all) {
		t.Errorf("R3 in pages of 3: %q, want the one-page listing %q", got, all)
	}
	got := pick(serveItems(t, rm, "/findings?result=exempt"), "subject.namespace", "check")
	want := []string{"kube-system|hpa", "kube-system|nodeport", "kube-system|probes", "kube-system|replicas", "kube-system|requests", "monitoring|probes"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("R3 exempt: %q, want %q", got, want)
	}
	if got := pick(serveItems(t, rm, "/findings?check=nodeport&scope=organization&scopeId=acme"), "subject.name", "result"); !reflect.DeepEqual(got, []string{"db|fail", "web|pass"}) {
		t.Errorf("R3 nodeport in acme: %q", got)
	}
}

func serveItems(t *testing.T, rm *ReadModel, path string) any {
	t.Helper()
	_, body := serve(t, rm, path)
	return body["items"]
}

func TestSubjectsRouteSortsAndPages(t *testing.T) {
	rm := postureFixture(t, true)
	for query, want := range map[string][]string{
		"":                       {"db|33|true|1", "web|88|false|0", "prom|100|false|0", "coredns|null|false|0"},
		"?sort=name":             {"db|33|true|1", "web|88|false|0", "coredns|null|false|0", "prom|100|false|0"},
		"?sort=fail":             {"db|33|true|1", "web|88|false|0", "coredns|null|false|0", "prom|100|false|0"},
		"?result=exempt":         {"prom|100|false|0", "coredns|null|false|0"},
		"?sort=name&result=fail": {"db|33|true|1", "web|88|false|0"},
	} {
		got := pick(serveItems(t, rm, "/subjects"+query), "subject.name", "score", "capped", "mandatoryFailing")
		if !reflect.DeepEqual(got, want) {
			t.Errorf("R4 %s: %q, want %q", query, got, want)
		}
		if paged := pages(t, rm, "/subjects"+query, 1, "subject.name", "score", "capped", "mandatoryFailing"); !reflect.DeepEqual(paged, want) {
			t.Errorf("R4 %s in pages of 1: %q, want %q", query, paged, want)
		}
	}
}

func TestACursorSurvivesARowThatLeaves(t *testing.T) {
	rm := postureFixture(t, true)
	_, body := serve(t, rm, "/subjects?sort=name&limit=1")
	cursor := str(body["nextCursor"])
	rm.Apply(report("r", k8scache.EventDeleted)) // every subject leaves, the one the cursor names too
	code, body := serve(t, rm, "/subjects?sort=name&limit=1&cursor="+cursor)
	if code != http.StatusOK || len(body["items"].([]any)) != 0 || str(body["nextCursor"]) != "" {
		t.Errorf("a cursor whose row left: HTTP %d %v, want 200, no item and no next cursor", code, body)
	}
}

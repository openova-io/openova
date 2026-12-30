package compliance

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache/evaluators"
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

// R1 names each axis with the title and group of the model, and counts the
// subjects of the scope and those with a check whose effective result is fail:
// web fails replicas and db fails nodeport; prom fails probes in an exempt
// namespace and coredns is exempt from every check.
func TestPostureRouteNamesAxesAndCountsSubjects(t *testing.T) {
	rm := postureFixture(t, true)
	rm.models["c"].Axes[0].Title, rm.models["c"].Axes[2].Title = "Reliability", "Exposure"
	for query, want := range map[string]string{
		"":                                      "4|2",
		"?scope=organization&scopeId=acme":      "2|2",
		"?scope=application&scopeId=acme/web":   "1|1",
		"?scope=namespace&scopeId=c/monitoring": "1|0",
	} {
		code, body := serve(t, rm, "/posture"+query)
		if code != http.StatusOK {
			t.Fatalf("R1 %s: HTTP %d %v", query, code, body)
		}
		if got := pick([]any{body}, "subjects", "subjectsFailing")[0]; got != want {
			t.Errorf("R1 %s subjects|subjectsFailing %q, want %q", query, got, want)
		}
		axes := pick(body["axes"], "id", "title", "group")
		if wantAxes := []string{"reliability|Reliability|run", "capacity||run", "exposure|Exposure|security", "runtime||security"}; !reflect.DeepEqual(axes, wantAxes) {
			t.Errorf("R1 %s axes %q, want %q", query, axes, wantAxes)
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
		"?sort=fail":             {"coredns|null|false|0", "prom|100|false|0", "db|33|true|1", "web|88|false|0"},
		"?sort=-fail":            {"db|33|true|1", "web|88|false|0", "coredns|null|false|0", "prom|100|false|0"},
		"?sort=-score":           {"prom|100|false|0", "web|88|false|0", "db|33|true|1", "coredns|null|false|0"},
		"?sort=-name":            {"prom|100|false|0", "coredns|null|false|0", "web|88|false|0", "db|33|true|1"},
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

// manyFixture is cluster c scored with testModel and the two checks of rule V
// (so that the read model keeps their findings): n workloads w000, w001, …
// in nine namespaces and two kinds, of four Organizations and seven
// Applications (one workload in four has neither), of three exposures (one
// in three has none), each failing another set of checks. Four workloads in
// five are scanned, each with its own critical, high and fixable counts (0
// among them); the fifth has no scan, so no value in those columns.
func manyFixture(t *testing.T, n int) *ReadModel {
	t.Helper()
	res, by := factsResolver{}, map[string][]Finding{}
	for i := 0; i < n; i++ {
		k := SubjectKey{Cluster: "c", Namespace: fmt.Sprintf("ns-%d", i%9), Kind: []string{"Deployment", "StatefulSet"}[i%2], Name: fmt.Sprintf("w%03d", i)}
		s := Subject{Key: k, Exposure: []string{"production", "internal", ""}[i%3]}
		if i%4 != 3 {
			s.Organization, s.Application = fmt.Sprintf("org-%d", i%4), fmt.Sprintf("app-%d", i%7)
		}
		res[k] = s
		for c, check := range []string{"replicas", "probes", "requests", "nodeport"} {
			r := Pass
			if i%(c+2) == 0 {
				r = Fail
			}
			by["r"] = append(by["r"], Finding{Check: check, Source: SourceKyverno, Subject: k, Result: r, Message: check,
				Evidence: ObjectRef{APIVersion: "wgpolicyk8s.io/v1alpha2", Kind: "PolicyReport", Namespace: k.Namespace, Name: "r"}})
		}
		for c, check := range []string{CheckVulnerabilityCritical, CheckVulnerabilityHigh} {
			if i%5 == 4 {
				break
			}
			total := i * (2*c + 3) % (4*c + 7)
			r := Pass
			if total > 0 {
				r = Fail
			}
			by["r"] = append(by["r"], Finding{Check: check, Source: SourceTrivyVulnerability, Subject: k, Result: r,
				Properties: map[string]string{"total": fmt.Sprint(total), "overdue": "0", "fixable": fmt.Sprint(total / (1 + i%3))}})
		}
	}
	rm := NewReadModel(nil, res, fakeAdapter{by: by})
	m := testModel()
	m.Checks = append(m.Checks, Check{ID: CheckVulnerabilityCritical, Source: SourceTrivyVulnerability, Axis: "exposure", Severity: "critical", Weight: 8},
		Check{ID: CheckVulnerabilityHigh, Source: SourceTrivyVulnerability, Axis: "exposure", Severity: "high", Weight: 4})
	rm.models["c"] = m
	rm.Apply(report("r", k8scache.EventAdded))
	return rm
}

// subjectLess orders two lines "cluster|kind|namespace|name|scanned|value" of
// route R4 in a column, as the route must: no value last in either order,
// then the name ascending; a vulnerability count of a subject not scanned is
// no value.
func subjectLess(a, b, column string, desc bool) bool {
	pa, pb := strings.Split(a, "|"), strings.Split(b, "|")
	na, nb := strings.Join(pa[:4], "\x00"), strings.Join(pb[:4], "\x00")
	if column == "name" {
		return na != nb && (na < nb) != desc
	}
	none := func(p []string) bool {
		return p[5] == "null" || p[5] == "" || p[4] == "false" && strings.Contains("critical high fixable", column)
	}
	switch {
	case none(pa) || none(pb):
		if none(pa) != none(pb) {
			return none(pb)
		}
		return na < nb
	case pa[5] == pb[5]:
		return na < nb
	}
	va, errA := strconv.Atoi(pa[5])
	vb, errB := strconv.Atoi(pb[5])
	if errA == nil && errB == nil {
		return (va < vb) != desc
	}
	return (pa[5] < pb[5]) != desc
}

func TestSubjectsRouteSortsEveryColumnBothWaysAcrossPages(t *testing.T) {
	rm := manyFixture(t, 130)
	field := map[string]string{"score": "score", "name": "subject.name", "fail": "counts.fail", "mandatory": "mandatoryFailing",
		"critical": "vulnerabilities.critical", "high": "vulnerabilities.high", "fixable": "vulnerabilities.fixable", "exposure": "exposure",
		"organization": "organization", "application": "application", "region": "subject.cluster"}
	for _, column := range []string{"score", "name", "fail", "mandatory", "critical", "high", "fixable", "exposure", "organization", "application", "region"} {
		fields := []string{"subject.cluster", "subject.kind", "subject.namespace", "subject.name", "vulnerabilities.scanned", field[column]}
		rows := pick(serveItems(t, rm, "/subjects?limit=500"), fields...)
		if len(rows) != 130 {
			t.Fatalf("R4: %d subjects, want 130", len(rows))
		}
		seen := map[string]bool{}
		for _, r := range rows {
			seen[strings.Join(strings.Split(r, "|")[4:], "|")] = true
		}
		if strings.Contains("critical high fixable", column) && (!seen["false|0"] || !seen["true|0"] || len(seen) < 5) {
			t.Fatalf("R4 %s: values %v; want subjects not scanned, scanned with 0 and several other counts", column, seen)
		}
		for _, sortBy := range []string{column, "-" + column} {
			want := append([]string(nil), rows...)
			sort.SliceStable(want, func(a, b int) bool { return subjectLess(want[a], want[b], column, sortBy != column) })
			if got := pages(t, rm, "/subjects?sort="+sortBy, 100, fields...); !reflect.DeepEqual(got, want) {
				t.Errorf("R4 sort=%s in pages of 100: %q, want %q", sortBy, got, want)
			}
		}
	}
	top, scores := pick(serveItems(t, rm, "/subjects?sort=-score&limit=100"), "score")[0], pick(serveItems(t, rm, "/subjects?sort=name&limit=500"), "score")
	for _, s := range scores {
		if n, _ := strconv.Atoi(s); s != "null" && n > mustAtoi(t, top) {
			t.Fatalf("R4 sort=-score: the first row scores %s, while a subject of a later page scores %s", top, s)
		}
	}
	if code, body := serve(t, rm, "/subjects?sort=-score&cursor="+encodeKey("subjects-score", "0")); code != http.StatusBadRequest || str(body["parameter"]) != "cursor" {
		t.Errorf("a cursor of the ascending order in the descending one: HTTP %d %v, want 400 invalid-parameter cursor", code, body)
	}
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("%q is not a number", s)
	}
	return n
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

// resilienceModel is rigModel with the two checks of rule B (CMP-111) and
// the check of rule C (CMP-113).
var resilienceModel = strings.Replace(rigModel, "  exemptions: []\n", `    - {id: backup-schedule-declared, title: d, source: evaluator, axis: all, severity: high, ownerSide: organization, description: d, remediation: Fix the thing the check names.}
    - {id: backup-recent, title: r, source: evaluator, axis: all, severity: critical, mandatory: true, ownerSide: organization, description: r, remediation: Fix the thing the check names.}
    - {id: continuity-healthy, title: c, source: evaluator, axis: all, severity: high, ownerSide: organization, description: c, remediation: Fix the thing the check names.}
  exemptions: []
`, 1)

func kobj(apiVersion, kind, ns, name string, labels map[string]any, spec, status map[string]any) *unstructured.Unstructured {
	meta := map[string]any{"namespace": ns, "name": name}
	if labels != nil {
		meta["labels"] = labels
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta, "spec": spec, "status": status}}
}

func claimDeployment(ns, name string, claim bool) *unstructured.Unstructured {
	vols := []any{}
	if claim {
		vols = append(vols, map[string]any{"name": "data", "persistentVolumeClaim": map[string]any{"claimName": "data"}})
	}
	return kobj("apps/v1", "Deployment", ns, name, nil, map[string]any{"template": map[string]any{"spec": map[string]any{"volumes": vols}}}, nil)
}

// resilienceFixture: StatefulSets acme/db and shop/cache, Deployments
// acme/files (with a claim) and acme/web (none); the Velero schedule daily
// of namespace acme, its run daily-1 completed 10 hours before vulnNow, and
// two storage locations; the Continuums of continuityStore. The findings of
// rule B are given as reported, and the one of rule C on the Application
// acme/site; the StatefulSet shop/cache is of the Application cache.
func resilienceFixture(t *testing.T, store Lister) *ReadModel {
	t.Helper()
	db, cache := SubjectKey{Cluster: "c", Namespace: "acme", Kind: "StatefulSet", Name: "db"}, SubjectKey{Cluster: "c", Namespace: "shop", Kind: "StatefulSet", Name: "cache"}
	files, web := wl("acme", "files"), wl("acme", "web")
	site := SubjectKey{Cluster: "c", Namespace: "acme", Kind: "Application", Name: "site"}
	d, r := evaluators.CheckBackupDeclared, evaluators.CheckBackupRecent
	by := map[string][]Finding{"r": {finding(db, d, SourceEvaluator, Pass), finding(db, r, SourceEvaluator, Pass),
		finding(files, d, SourceEvaluator, Pass), finding(files, r, SourceEvaluator, Fail),
		finding(cache, d, SourceEvaluator, Fail), finding(cache, r, SourceEvaluator, NA),
		finding(web, d, SourceEvaluator, NA), finding(web, r, SourceEvaluator, NA),
		finding(site, evaluators.CheckContinuityHealthy, SourceEvaluator, Warn)}}
	facts := factsResolver{cache: {Key: cache, Organization: "shop", Application: "cache", Exposure: "other"}}
	rm := NewReadModel(nil, clockResolver{facts}, fakeAdapter{by: by})
	if store != nil {
		rm = rm.ReadModelsFrom(store)
	}
	if _, err := rm.ApplyModel(modelEvent(t, "c", k8scache.EventAdded, resilienceModel)); err != nil {
		t.Fatal(err)
	}
	rm.Apply(report("r", k8scache.EventAdded))
	return rm
}

func backupStore() kindStore {
	finished := vulnNow.Add(-10 * time.Hour)
	return kindStore{
		"statefulset":            {kobj("apps/v1", "StatefulSet", "acme", "db", nil, map[string]any{}, nil), kobj("apps/v1", "StatefulSet", "shop", "cache", nil, map[string]any{}, nil)},
		"deployment":             {claimDeployment("acme", "files", true), claimDeployment("acme", "web", false)},
		k8scache.KindCNPGCluster: {},
		k8scache.KindVeleroSchedule: {kobj("velero.io/v1", "Schedule", "velero", "daily", nil,
			map[string]any{"schedule": "0 2 * * *", "template": map[string]any{"includedNamespaces": []any{"acme"}}}, nil)},
		k8scache.KindVeleroBackup: {kobj("velero.io/v1", "Backup", "velero", "daily-1", map[string]any{evaluators.VeleroScheduleLabel: "daily"}, map[string]any{},
			map[string]any{"phase": "Completed", "startTimestamp": finished.Add(-5 * time.Minute).Format(time.RFC3339), "completionTimestamp": finished.Format(time.RFC3339)})},
		k8scache.KindCNPGScheduledBackup: {},
		k8scache.KindCNPGBackup:          {},
		k8scache.KindVeleroBackupStorageLocation: {
			kobj("velero.io/v1", "BackupStorageLocation", "velero", "secondary", nil, map[string]any{"provider": "aws", "objectStorage": map[string]any{"bucket": "b2"}}, map[string]any{"phase": "Unavailable"}),
			kobj("velero.io/v1", "BackupStorageLocation", "velero", "default", nil, map[string]any{"provider": "aws", "default": true, "objectStorage": map[string]any{"bucket": "b1"}},
				map[string]any{"phase": "Available", "lastValidationTime": "2026-11-29T23:00:00Z"}),
		},
		"continuum": continuityStore(),
	}
}

// continuum is a Continuum of the Application ref, across the regions r1 and
// r2 with the desired Primary; status nil states nothing yet.
func continuum(ns, name, ref, desired string, status map[string]any) *unstructured.Unstructured {
	return kobj("dr.openova.io/v1", "Continuum", ns, name, nil,
		map[string]any{"applicationRef": ref, "regions": []any{"r1", "r2"}, "desiredPrimaryRegion": desired}, status)
}

// continuityStore: eight Continuums in five groups, listed out of order. The
// status states the desired Primary the controller computes converged
// against; the spec may ask for another one.
//   - acme/site: site-db (Healthy, converged: pass), listed after and sorted
//     before site-files (bare ref, moving from r1 to r2: Transitioning, warn)
//     — the warn replaces the pass and the group warns;
//   - shop/cache: cache-a pass (its spec asks for r1, its status states r2
//     and it is converged on r2), cache-b Degraded (fail), cache-c Pending
//     with no desired Primary in its status (warn, the spec's r2 shown) — the
//     group fails;
//   - acme/db-c of an Application db no subject is of, while the StatefulSet
//     acme/db is a subject: status.converged true but no desired Primary in
//     the status, so not converged (warn);
//   - ops/cache-ops (pass) of the Application ops/cache, its ref with spaces
//     around it;
//   - other/orphan, whose ref names no Application, with no spec.regions and
//     no status (warn).
func continuityStore() []*unstructured.Unstructured {
	healthy := func(group, primary string) map[string]any {
		return map[string]any{"phase": "Healthy", "converged": true, "primaryRegion": primary, "desiredPrimaryRegion": primary,
			"transition": map[string]any{"group": group, "outcome": "Converged", "message": "every region file names " + primary}}
	}
	unstated := healthy("", "r1")
	delete(unstated, "desiredPrimaryRegion")
	return []*unstructured.Unstructured{
		continuum("shop", "cache-c", "shop/cache", "r2", map[string]any{"phase": "Pending", "transition": map[string]any{"group": "shop/cache", "outcome": "Pending"}}),
		continuum("acme", "site-db", "acme/site", "r2", healthy("acme/site", "r2")),
		kobj("dr.openova.io/v1", "Continuum", "other", "orphan", nil, map[string]any{"applicationRef": "other/", "desiredPrimaryRegion": "r1"}, nil),
		continuum("shop", "cache-b", "shop/cache", "r2", map[string]any{"phase": "Degraded", "converged": false, "primaryRegion": "r2", "desiredPrimaryRegion": "r2",
			"transition": map[string]any{"group": "shop/cache", "outcome": "Blocked", "message": "the replica in r1 lags"}}),
		continuum("acme", "site-files", "site", "r2", map[string]any{"phase": "Transitioning", "converged": false, "primaryRegion": "r1",
			"desiredPrimaryRegion": "r2", "leaseHolder": "r1",
			"transition": map[string]any{"group": "acme/site", "id": "t-1", "from": "r1", "to": "r2", "startedAt": "2026-11-30T09:00:00Z",
				"lossMode": true, "outcome": "Transitioning", "message": "moving the Primary"}}),
		continuum("shop", "cache-a", "shop/cache", "r1", healthy("shop/cache", "r2")),
		continuum("acme", "db-c", "acme/db", "r1", unstated),
		continuum("ops", "cache-ops", " ops/cache ", "r1", healthy("", "r1")),
	}
}

func TestResilienceRoute(t *testing.T) {
	rm := resilienceFixture(t, backupStore())
	summary := func(body map[string]any) string {
		return pick([]any{body["summary"]}, "subjects", "declared", "recent", "schedules", "schedulesFailing", "locations", "locationsAvailable", "unread")[0]
	}
	code, body := serve(t, rm, "/resilience")
	if code != http.StatusOK {
		t.Fatalf("R14: HTTP %d %v", code, body)
	}
	// db, files and cache are judged (web's declared result is na); db and
	// files are declared, db alone is recent; one schedule, which passes.
	if got := summary(body); got != "3|2|1|1|0|2|1|[]" {
		t.Errorf("summary %s, want subjects 3, declared 2, recent 1, schedules 1, failing 0, locations 2, available 1, unread []", got)
	}
	// The run finished Sunday 14:00, the next fire time is Monday 02:00 and
	// the gap before it 24 hours: recent until Monday 14:00 (BackupDeadline).
	deadline := "2026-11-30T14:00:00Z"
	want := []string{"velero|velero|daily|0 2 * * *|86400|pass|daily-1|daily-1|" + deadline + "|2"}
	if got := pick(body["items"], "engine", "namespace", "name", "expression", "intervalSeconds", "result", "lastSuccess.name", "newestRun.name", "deadline", "subjects"); !reflect.DeepEqual(got, want) {
		t.Errorf("schedules %v, want %v", got, want)
	}
	code, body = serve(t, rm, "/resilience?view=locations")
	want = []string{"default|aws|b1|true|Available|2026-11-29T23:00:00Z", "secondary|aws|b2|false|Unavailable|null"}
	if got := pick(body["items"], "name", "provider", "bucket", "default", "phase", "lastValidated"); code != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Errorf("locations: HTTP %d, %v, want %v", code, got, want)
	}
	// The namespace shop: cache is judged and not declared, and no schedule covers it.
	code, body = serve(t, rm, "/resilience?scope=namespace&scopeId=c%2Fshop")
	if got := summary(body); code != http.StatusOK || len(body["items"].([]any)) != 0 || got != "1|0|0|0|0|2|1|[]" {
		t.Errorf("scope shop: HTTP %d, %d items, summary %s; want no schedule and subjects 1, declared 0", code, len(body["items"].([]any)), got)
	}
	code, body = serve(t, rm, "/resilience?view=regions")
	if code != http.StatusBadRequest || body["parameter"] != "view" || body["detail"] != "one of locations, schedules, continuity" {
		t.Errorf("view regions: HTTP %d %v, want 400 on the parameter view naming the view continuity", code, body)
	}
}

// TestResilienceRouteContinuity: the view continuity lists each Continuum of
// the scope with what its spec declares and its controller wrote, judged by
// rule C, and the summary counts their groups by their worst member.
func TestResilienceRouteContinuity(t *testing.T) {
	rm := resilienceFixture(t, backupStore())
	fields := []string{"namespace", "name", "application", "group", "regions", "primaryRegion", "desiredPrimaryRegion", "phase", "converged", "leaseHolder", "result"}
	groups := func(body map[string]any) string {
		return pick([]any{body["summary"]}, "continuums", "groups", "groupsHealthy", "groupsFailing", "continuityUnread", "unread")[0]
	}
	code, body := serve(t, rm, "/resilience?view=continuity")
	want := []string{
		`acme|db-c|acme/db|acme/db-c|["r1","r2"]|r1|r1|Healthy|false||warn`,
		`acme|site-db|acme/site|acme/site|["r1","r2"]|r2|r2|Healthy|true||pass`,
		`acme|site-files|acme/site|acme/site|["r1","r2"]|r1|r2|Transitioning|false|r1|warn`,
		`ops|cache-ops|ops/cache|ops/cache-ops|["r1","r2"]|r1|r1|Healthy|true||pass`,
		`other|orphan||other/orphan|[]||r1||false||warn`,
		`shop|cache-a|shop/cache|shop/cache|["r1","r2"]|r2|r2|Healthy|true||pass`,
		`shop|cache-b|shop/cache|shop/cache|["r1","r2"]|r2|r2|Degraded|false||fail`,
		`shop|cache-c|shop/cache|shop/cache|["r1","r2"]||r2|Pending|false||warn`,
	}
	if got := pick(body["items"], fields...); code != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Fatalf("continuity of the Sovereign: HTTP %d\n got %q\nwant %q", code, got, want)
	}
	// Five groups: ops/cache-ops passes, acme/db-c (converged true in a status
	// that names no desired Primary), acme/site (pass, then warn members) and
	// other/orphan warn, shop/cache fails (pass, fail and warn members).
	if got := groups(body); got != "8|5|1|1|[]|[]" {
		t.Errorf("continuity summary %s, want 8 Continuums, 5 groups, 1 healthy, 1 failing, no kind unread", got)
	}
	items := body["items"].([]any)
	// The controller writes status.transition.lossMode as a boolean: the route
	// answers it as one (a read as a string drops it), and false where the
	// status holds none.
	moving := pick(items[1:3], "transition.id", "transition.from", "transition.to", "transition.startedAt", "transition.lossMode", "transition.outcome", "message")
	if want := []string{"null|null|null|null|false|Converged|the Continuum acme/site-db is Healthy and converged on the Primary r2",
		"t-1|r1|r2|2026-11-30T09:00:00Z|true|Transitioning|the Continuum acme/site-files is Transitioning: moving the Primary"}; !reflect.DeepEqual(moving, want) {
		t.Errorf("the transitions of acme/site:\n got %q\nwant %q", moving, want)
	}
	said := append(pick(items[:1], "message"), pick(items[4:], "message")...)
	if want := []string{"the Continuum acme/db-c is Healthy but not converged: the committed Primary is r1, and the status names no desired Primary (the spec asks for r1)",
		"the Continuum other/orphan states no phase: the continuum controller has not reported on it",
		"the Continuum shop/cache-a is Healthy and converged on the Primary r2",
		"the Continuum shop/cache-b is Degraded: the replica in r1 lags", "the Continuum shop/cache-c is Pending"}; !reflect.DeepEqual(said, want) {
		t.Errorf("messages %q, want %q", said, want)
	}
	// The namespace acme: the Application subject acme/site keeps its two
	// Continuums; acme/db-c governs an Application db that is no subject (the
	// StatefulSet acme/db is of none).
	code, body = serve(t, rm, "/resilience?view=continuity&scope=namespace&scopeId=c%2Facme")
	if got := pick(body["items"], "name"); code != http.StatusOK || !reflect.DeepEqual(got, []string{"site-db", "site-files"}) || groups(body) != "2|1|0|0|[]|[]" {
		t.Errorf("continuity of the namespace acme: HTTP %d %v, summary %s; want site-db and site-files, one group neither healthy nor failing", code, got, groups(body))
	}
	// The namespace shop: the StatefulSet cache is of the Application cache,
	// which keeps the three Continuums of shop/cache and not ops/cache-ops.
	code, body = serve(t, rm, "/resilience?view=continuity&scope=namespace&scopeId=c%2Fshop")
	if got := pick(body["items"], "name"); code != http.StatusOK || !reflect.DeepEqual(got, []string{"cache-a", "cache-b", "cache-c"}) || groups(body) != "3|1|0|1|[]|[]" {
		t.Errorf("continuity of the namespace shop: HTTP %d %v, summary %s; want cache-a, cache-b and cache-c, one failing group", code, got, groups(body))
	}
	// The other views carry the same summary and no Continuum row.
	code, body = serve(t, rm, "/resilience?view=locations")
	if code != http.StatusOK || groups(body) != "8|5|1|1|[]|[]" || len(pick(body["items"], "group")) != 2 || pick(body["items"], "group")[0] != "null" {
		t.Errorf("view locations: HTTP %d, summary %s, items %v; want the continuity summary and the two locations only", code, groups(body), body["items"])
	}
	// A cache without the kind continuum names it in continuityUnread, and
	// lists no row; unread, which the backup tile of the overview reads,
	// still names only kinds of the backup tool.
	store := backupStore()
	delete(store, "continuum")
	code, body = serve(t, resilienceFixture(t, store), "/resilience?view=continuity")
	if code != http.StatusOK || len(body["items"].([]any)) != 0 || groups(body) != `0|0|0|0|["continuum"]|[]` {
		t.Errorf("a cache without the kind continuum: HTTP %d, items %v, summary %s; want 200, no row, the kind named in continuityUnread and unread empty", code, body["items"], groups(body))
	}
}

// TestResilienceRouteContinuityGroupIsItsWorstMember: a group counts as its
// worst member whatever the order of its members. In the namespace z, the
// group z/g lists its passing member first and its warning one second, z/h
// its failing member first and its warning one second, z/k its warning
// member first and its passing one second. Mutants caught: a warn that never
// replaces a pass (`case !seen, row.Result == fail:`) makes z/g healthy; a
// warn that replaces a fail makes z/h not failing; any later member replacing
// the earlier one makes z/h warn and z/k healthy.
func TestResilienceRouteContinuityGroupIsItsWorstMember(t *testing.T) {
	pass := map[string]any{"phase": "Healthy", "converged": true, "primaryRegion": "r1", "desiredPrimaryRegion": "r1"}
	warn := map[string]any{"phase": "Pending"}
	fail := map[string]any{"phase": "Degraded", "converged": false, "primaryRegion": "r1", "desiredPrimaryRegion": "r1"}
	member := func(name, group string, status map[string]any) *unstructured.Unstructured {
		st := map[string]any{"transition": map[string]any{"group": group}}
		for k, v := range status {
			st[k] = v
		}
		return continuum("z", name, "z/app", "r1", st)
	}
	store := backupStore()
	store["continuum"] = []*unstructured.Unstructured{
		member("k-b", "z/k", pass), member("h-b", "z/h", warn), member("g-b", "z/g", warn),
		member("k-a", "z/k", warn), member("h-a", "z/h", fail), member("g-a", "z/g", pass),
	}
	code, body := serve(t, resilienceFixture(t, store), "/resilience?view=continuity")
	if got, want := pick(body["items"], "name", "result"), []string{"g-a|pass", "g-b|warn", "h-a|fail", "h-b|warn", "k-a|warn", "k-b|pass"}; code != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Fatalf("members: HTTP %d %v, want %v", code, got, want)
	}
	if got := pick([]any{body["summary"]}, "continuums", "groups", "groupsHealthy", "groupsFailing")[0]; got != "6|3|0|1" {
		t.Errorf("summary %s, want 6 Continuums, 3 groups, none healthy (z/g and z/k warn), 1 failing (z/h)", got)
	}
}

func TestResilienceRouteNamesWhatTheCacheDoesNotHold(t *testing.T) {
	store := backupStore()
	delete(store, k8scache.KindVeleroSchedule)
	delete(store, k8scache.KindCNPGScheduledBackup)
	delete(store, k8scache.KindVeleroBackupStorageLocation)
	code, body := serve(t, resilienceFixture(t, store), "/resilience")
	unread := pick([]any{body["summary"]}, "unread")[0]
	if code != http.StatusOK || len(body["items"].([]any)) != 0 || unread != `["veleroschedule","cnpgscheduledbackup","velerobackupstoragelocation"]` {
		t.Errorf("a cache without the backup kinds: HTTP %d, items %v, unread %s; want 200, no item and the three kinds named", code, body["items"], unread)
	}
	// The run kinds not held: they are named, and the schedule is not
	// judged (not-measured), not failing for want of a run.
	store = backupStore()
	delete(store, k8scache.KindVeleroBackup)
	delete(store, k8scache.KindCNPGBackup)
	code, body = serve(t, resilienceFixture(t, store), "/resilience")
	sum := pick([]any{body["summary"]}, "schedules", "schedulesFailing", "unread")[0]
	got := pick(body["items"], "name", "result", "message")
	if code != http.StatusOK || sum != `1|0|["velerobackup","cnpgbackup"]` || len(got) != 1 || !strings.HasPrefix(got[0], "daily|not-measured|the runs of velero schedule velero/daily could not be read") {
		t.Errorf("a cache without the run kinds: HTTP %d, summary %s, items %v; want one schedule not-measured, none failing, the two run kinds named", code, sum, got)
	}
	if code, body := serve(t, resilienceFixture(t, nil), "/resilience"); code != http.StatusServiceUnavailable || body["error"] != "not-wired" {
		t.Errorf("a read model with no cache: HTTP %d %v, want 503 not-wired", code, body)
	}
}

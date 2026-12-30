package compliance

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/santhosh-tekuri/jsonschema/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

var updateOSCAL = flag.Bool("update", false, "rewrite the OSCAL documents of testdata/oscal")

// oscalSchemas are the schemas of NIST's OSCAL release pinned in scripts/oscal,
// by document.
var oscalSchemas = map[string]string{
	docComponent: "../../../../../../scripts/oscal/oscal_component_schema.json",
	docResults:   "../../../../../../scripts/oscal/oscal_assessment-results_schema.json",
}

// oscalRig is the snapshot rig over the framework fixture, its benchmark reports read.
func oscalRig(t *testing.T) *snapRig {
	t.Helper()
	r := newSnapRig(t, true)
	r.rm = frameworkFixture(t)
	r.rm.BenchmarksFrom(bench)
	return r
}

// get answers one GET of the routes with the session claims (nil: none): the
// status and the body as written.
func (r *snapRig) get(t *testing.T, path string, claims *auth.Claims) (int, []byte) {
	t.Helper()
	rt := chi.NewRouter()
	var snaps *Snapshots
	if r.snaps != nil {
		snaps = r.snaps
	}
	Register(rt, Deps{Snapshots: snaps, Target: func(*http.Request) (Target, bool) { return r.target(), r.wired }})
	req := httptest.NewRequest(http.MethodGet, strings.Replace(BaseSovereign, "{id}", "s1", 1)+path, nil)
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// refSiblings moves, in every object of v, a $ref that has an $id beside it
// into allOf. NIST writes each definition of the OSCAL schemas as {"$id":
// "#name", "$ref": ...}, and draft-07 ignores every sibling of $ref, the
// anchor $id too, so a validator that keeps to draft-07 resolves none of the
// "#name" references; under allOf the $ref validates the same.
func refSiblings(v any) {
	switch x := v.(type) {
	case map[string]any:
		if ref, ok := x["$ref"]; ok && x["$id"] != nil {
			delete(x, "$ref")
			x["allOf"] = []any{map[string]any{"$ref": ref}}
		}
		for _, e := range x {
			refSiblings(e)
		}
	case []any:
		for _, e := range x {
			refSiblings(e)
		}
	}
}

// validOSCAL fails t unless b is a document of kind valid against its pinned
// schema, and returns it decoded.
func validOSCAL(t *testing.T, kind string, b []byte) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(oscalSchemas[kind])
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("the pinned schema of %s: %v", kind, err)
	}
	refSiblings(schema)
	raw, _ = json.Marshal(schema)
	id, _ := schema["$id"].(string)
	c := jsonschema.NewCompiler()
	c.AssertFormat = true
	if err := c.AddResource(id, bytes.NewReader(raw)); err != nil {
		t.Fatalf("the pinned schema of %s: %v", kind, err)
	}
	s, err := c.Compile(id)
	if err != nil {
		t.Fatalf("the pinned schema of %s: %v", kind, err)
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("the %s is not JSON: %v\n%s", kind, err, b)
	}
	if err := s.Validate(v); err != nil {
		t.Fatalf("the %s is not valid against the OSCAL %s schema: %#v\n%s", kind, oscalVersion, err, b)
	}
	doc, _ := v.(map[string]any)[kind].(map[string]any)
	if doc == nil {
		t.Fatalf("the body holds no %s: %s", kind, b)
	}
	return doc
}

// golden compares b with the file of testdata/oscal, or writes it with -update.
func golden(t *testing.T, name string, b []byte) {
	t.Helper()
	path := filepath.Clean(filepath.Join("testdata", "oscal", name))
	if *updateOSCAL {
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v: write it with go test -run OSCAL -args -update", err)
	}
	if !bytes.Equal(b, want) {
		t.Errorf("the export differs from %s: rewrite it with -update and review the difference\n%s", path, b)
	}
}

// walk calls f with every object of v.
func walk(v any, f func(map[string]any)) {
	switch x := v.(type) {
	case map[string]any:
		f(x)
		for _, e := range x {
			walk(e, f)
		}
	case []any:
		for _, e := range x {
			walk(e, f)
		}
	}
}

// oscalUUIDs fails t when two objects of doc have the same uuid or a related
// observation names no observation of doc.
func oscalUUIDs(t *testing.T, doc map[string]any) {
	t.Helper()
	seen, observed := map[string]bool{}, map[string]bool{}
	walk(doc, func(o map[string]any) {
		if id, ok := o["uuid"].(string); ok {
			if seen[id] {
				t.Errorf("the uuid %s is given twice", id)
			}
			seen[id] = true
			if _, ok := o["collected"]; ok {
				observed[id] = true
			}
		}
	})
	walk(doc, func(o map[string]any) {
		if id, ok := o["observation-uuid"].(string); ok && !observed[id] {
			t.Errorf("a finding relates the observation %s, which the document does not hold", id)
		}
	})
}

// result is the one result of an assessment-results document.
func result(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	rs, _ := doc["results"].([]any)
	if len(rs) != 1 {
		t.Fatalf("%d results, want 1", len(rs))
	}
	return rs[0].(map[string]any)
}

// propOf is the value of the prop name of o, "" when o has none.
func propOf(o map[string]any, name string) string {
	ps, _ := o["props"].([]any)
	for _, p := range ps {
		if p := p.(map[string]any); p["name"] == name {
			return p["value"].(string)
		}
	}
	return ""
}

// findingStates counts the findings of res by the state of their target.
func findingStates(res map[string]any) map[string]int {
	out := map[string]int{}
	fs, _ := res["findings"].([]any)
	for _, f := range fs {
		st := f.(map[string]any)["target"].(map[string]any)["status"].(map[string]any)
		out[st["state"].(string)]++
	}
	return out
}

func TestOSCALExportDocuments(t *testing.T) {
	for _, tc := range []struct {
		golden, kind, path string
	}{
		{"component-definition.json", docComponent, "/export/oscal?document=component-definition"},
		{"assessment-results-fw.json", docResults, "/export/oscal?document=assessment-results&framework=fw"},
		{"assessment-results-nat.json", docResults, "/export/oscal?document=assessment-results&framework=nat"},
		{"assessment-results-acme.json", docResults, "/export/oscal?document=assessment-results&framework=fw&scope=organization&scopeId=acme"},
	} {
		t.Run(tc.golden, func(t *testing.T) {
			r := oscalRig(t)
			code, b := r.get(t, tc.path, owner)
			if code != http.StatusOK {
				t.Fatalf("GET %s: HTTP %d %s", tc.path, code, b)
			}
			oscalUUIDs(t, validOSCAL(t, tc.kind, b))
			golden(t, tc.golden, b)
		})
	}
}

// TestOSCALExportCountsEqualTheFrameworkRoute is gate CMP-G25: the findings of
// the assessment-results of a framework are its controls route R15 judges,
// satisfied as many as pass and not-satisfied as many as fail, at every scope.
func TestOSCALExportCountsEqualTheFrameworkRoute(t *testing.T) {
	for _, tc := range []struct {
		name, id, query string
		listed          int // the controls the result reviews
	}{
		{"a mapped framework", "fw", "", 4},
		{"a native framework", "nat", "", 4},
		{"a native framework whose report is absent", "gone", "", 0},
		{"a draft, asked with drafts", "dr", "drafts=true", 1},
		{"a mapped framework at the scope of an Organization", "fw", "scope=organization&scopeId=acme", 4},
		{"a mapped framework in the region c", "fw", "region=c", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := oscalRig(t)
			status, body := r.do(t, http.MethodGet, "/frameworks/"+tc.id+"?"+tc.query, owner)
			if status != http.StatusOK {
				t.Fatalf("R15: HTTP %d %v", status, body)
			}
			counts := body["framework"].(map[string]any)["controls"].(map[string]any)
			code, b := r.get(t, "/export/oscal?document=assessment-results&framework="+tc.id+"&"+tc.query, owner)
			if code != http.StatusOK {
				t.Fatalf("R17: HTTP %d %s", code, b)
			}
			res := result(t, validOSCAL(t, docResults, b))
			states := findingStates(res)
			want := map[string]int{}
			for state, n := range map[string]float64{"satisfied": counts["pass"].(float64), "not-satisfied": counts["fail"].(float64)} {
				if n > 0 {
					want[state] = int(n)
				}
			}
			if !reflect.DeepEqual(states, want) {
				t.Errorf("findings %v, want %v as route R15 counts %v", states, want, counts)
			}
			for prop, field := range map[string]string{"controls-pass": "pass", "controls-fail": "fail", "controls-not-measured": "notMeasured"} {
				if got := propOf(res, prop); got != strconv.Itoa(int(counts[field].(float64))) {
					t.Errorf("the prop %s is %q, route R15 counts %v", prop, got, counts[field])
				}
			}
			sel := res["reviewed-controls"].(map[string]any)["control-selections"].([]any)[0].(map[string]any)
			include, _ := sel["include-controls"].([]any)
			if len(include) != tc.listed || tc.listed == 0 && sel["description"] == nil {
				t.Errorf("the result reviews %d controls (%v), want %d", len(include), sel, tc.listed)
			}
		})
	}
}

// TestOSCALExportDeterministic: the same state at the same instant is the
// same bytes; another instant is another document.
func TestOSCALExportDeterministic(t *testing.T) {
	for _, path := range []string{
		"/export/oscal?document=component-definition",
		"/export/oscal?document=assessment-results&framework=fw",
	} {
		r := oscalRig(t)
		_, a := r.get(t, path, owner)
		_, b := r.get(t, path, owner)
		if !bytes.Equal(a, b) {
			t.Errorf("GET %s twice at one instant gave two documents", path)
		}
		r.now = r.now.Add(90 * time.Minute)
		_, c := r.get(t, path, owner)
		if bytes.Equal(a, c) || bytes.Equal(a[:120], c[:120]) {
			t.Errorf("GET %s at another instant gave the same document or the same uuid", path)
		}
		r.now = r.now.Add(-90*time.Minute + 400*time.Millisecond)
		if _, d := r.get(t, path, owner); !bytes.Equal(a, d) {
			t.Errorf("GET %s within the same second gave another document", path)
		}
	}
}

// TestOSCALExportComponentWithDrafts: a sovereign-admin's export with drafts
// holds the draft, marked draft; the component-definition of one framework
// holds that one only.
func TestOSCALExportComponentWithDrafts(t *testing.T) {
	r := oscalRig(t)
	for _, tc := range []struct {
		path string
		want []string // framework|framework-status of each control implementation
	}{
		{"/export/oscal?document=component-definition", []string{"fw|reviewed"}},
		{"/export/oscal?document=component-definition&drafts=true", []string{"fw|reviewed", "dr|draft"}},
		{"/export/oscal?document=component-definition&framework=dr&drafts=true", []string{"dr|draft"}},
	} {
		code, b := r.get(t, tc.path, admin)
		if code != http.StatusOK {
			t.Fatalf("GET %s: HTTP %d %s", tc.path, code, b)
		}
		comp := validOSCAL(t, docComponent, b)["components"].([]any)[0].(map[string]any)
		var got []string
		cis, _ := comp["control-implementations"].([]any)
		for _, ci := range cis {
			got = append(got, propOf(ci.(map[string]any), "framework")+"|"+propOf(ci.(map[string]any), "framework-status"))
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("GET %s: control implementations %q, want %q", tc.path, got, tc.want)
		}
	}
}

// putFrameworks commits, as another writer, the snapshot of date with the
// frameworks given (nil: not read, for the reason why).
func putFrameworks(r *snapRig, date string, frameworks []snapshotFramework, why string) {
	at, _ := time.Parse(time.DateOnly, date)
	doc := snapshotDoc{Schema: SnapshotSchema, Sovereign: snapFQDN, Date: date, CapturedAt: captureTime(at), ModelVersion: "m-1",
		Frameworks: frameworks, FrameworksReason: why}
	b, _ := json.Marshal(doc)
	path := SnapshotDir(snapFQDN) + "/" + date[:4] + "/" + date + ".json"
	r.puts[path]++
	r.git.Put(FleetRepo, path, b)
}

// TestOSCALExportDated: the export of a day is the framework as the snapshot
// of that day holds it, its counts the ones route R15 gave when it was taken.
func TestOSCALExportDated(t *testing.T) {
	r := oscalRig(t)
	if status, body := r.do(t, http.MethodPost, "/snapshot", owner); status != http.StatusAccepted {
		t.Fatalf("R20: HTTP %d %v", status, body)
	}
	for _, id := range []string{"fw", "nat"} {
		_, live := r.get(t, "/export/oscal?document=assessment-results&framework="+id, owner)
		code, b := r.get(t, "/export/oscal?document=assessment-results&framework="+id+"&date=2026-12-07", owner)
		if code != http.StatusOK {
			t.Fatalf("dated %s: HTTP %d %s", id, code, b)
		}
		doc := validOSCAL(t, docResults, b)
		oscalUUIDs(t, doc)
		res, liveRes := result(t, doc), result(t, validOSCAL(t, docResults, live))
		for _, p := range []string{"controls-pass", "controls-fail", "controls-not-measured", "score", "coverage"} {
			if propOf(res, p) == "" || propOf(res, p) != propOf(liveRes, p) {
				t.Errorf("dated %s: %s %q, the live export %q", id, p, propOf(res, p), propOf(liveRes, p))
			}
		}
		if len(findingStates(res)) != 0 {
			t.Errorf("dated %s: findings %v, want none: the snapshot holds counts only", id, findingStates(res))
		}
		rsc := doc["back-matter"].(map[string]any)["resources"].([]any)[0].(map[string]any)
		if href := rsc["rlinks"].([]any)[0].(map[string]any)["href"]; href != SnapshotPath(snapFQDN, r.now) || propOf(rsc, "commit") != r.git.Commits()[0].SHA {
			t.Errorf("dated %s: the snapshot %v at commit %q, want %s at %s", id, href, propOf(rsc, "commit"), SnapshotPath(snapFQDN, r.now), r.git.Commits()[0].SHA)
		}
	}

	// A snapshot another writer committed: the commit is the one Gitea names;
	// when the writer rewrites it, the export reads the new file.
	pass, fail, cov := 1, 2, 50
	putFrameworks(r, "2026-12-05", []snapshotFramework{
		{ID: "fw", Score: &cov, Coverage: &cov, Controls: &frameworkCounts{Pass: pass, Fail: fail, NotMeasured: 3}},
		{ID: "gone", Reason: "The scanner has written no benchmark report absent in this cluster"},
	}, "")
	code, b := r.get(t, "/export/oscal?document=assessment-results&framework=fw&date=2026-12-05", owner)
	if code != http.StatusOK {
		t.Fatalf("dated 2026-12-05: HTTP %d %s", code, b)
	}
	golden(t, "assessment-results-dated.json", b)
	pass = 4
	putFrameworks(r, "2026-12-05", []snapshotFramework{{ID: "fw", Controls: &frameworkCounts{Pass: pass}},
		{ID: "gone", Reason: "The scanner has written no benchmark report absent in this cluster"}}, "")
	_, b = r.get(t, "/export/oscal?document=assessment-results&framework=fw&date=2026-12-05", owner)
	res := result(t, validOSCAL(t, docResults, b))
	if propOf(res, "controls-pass") != "4" || propOf(res, "score") != "" {
		t.Errorf("after a second writer rewrote the snapshot: pass %q score %q, want 4 and no score", propOf(res, "controls-pass"), propOf(res, "score"))
	}

	// What the snapshot does not hold is said, with no count.
	putFrameworks(r, "2026-12-04", nil, "The frameworks are judged on the findings of the region c, which are not delivered: it is not read")
	putSnapshot(r, "2026-12-03", 60, 50) // written before snapshots held frameworks
	for _, tc := range []struct{ name, query, remarks string }{
		{"the framework's report was not read", "framework=gone&date=2026-12-05",
			"The snapshot holds no result of the framework: The scanner has written no benchmark report absent in this cluster."},
		{"the snapshot did not read the frameworks", "framework=fw&date=2026-12-04",
			"The snapshot holds no framework: The frameworks are judged on the findings of the region c, which are not delivered: it is not read."},
		{"a snapshot of before the frameworks", "framework=fw&date=2026-12-03", "The snapshot holds no framework."},
		{"a framework the snapshot does not hold", "framework=nat&date=2026-12-05",
			"The snapshot of 2026-12-05 holds no framework nat: a snapshot holds the published frameworks of the model that took it, and nat was not one of them (it was a draft then or not in the model)."},
		{"a draft the snapshot leaves out", "framework=dr&drafts=true&date=2026-12-07",
			"The snapshot of 2026-12-07 holds no framework dr: a snapshot holds the published frameworks of the model that took it, and dr was not one of them (it was a draft then or not in the model)."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, b := r.get(t, "/export/oscal?document=assessment-results&"+tc.query, owner)
			if code != http.StatusOK {
				t.Fatalf("HTTP %d %s", code, b)
			}
			res := result(t, validOSCAL(t, docResults, b))
			if res["remarks"] != tc.remarks || propOf(res, "controls-pass") != "" {
				t.Errorf("remarks %q, pass %q; want %q and no count", res["remarks"], propOf(res, "controls-pass"), tc.remarks)
			}
		})
	}
}

// TestOSCALExportRefusals: every request the route refuses, the error, the
// parameter and a sentence that says why.
func TestOSCALExportRefusals(t *testing.T) {
	const ar = "/export/oscal?document=assessment-results&framework="
	noModel := func(t *testing.T, r *snapRig) { r.rm = postureFixture(t, false) }
	withDay := func(_ *testing.T, r *snapRig) { putSnapshot(r, "2026-12-06", 60, 50) }
	for _, tc := range []struct {
		name   string
		claims *auth.Claims
		path   string
		setup  func(*testing.T, *snapRig)
		status int
		code   string
		param  string
	}{
		{"no document", owner, "/export/oscal", nil, 400, "invalid-parameter", "document"},
		{"a document OSCAL has but the route does not write", owner, "/export/oscal?document=system-security-plan", nil, 400, "invalid-parameter", "document"},
		{"an unknown document and drafts not a boolean", owner, "/export/oscal?document=x&drafts=yes", nil, 400, "invalid-parameter", "document"},
		{"assessment-results of no framework", owner, "/export/oscal?document=assessment-results", nil, 400, "invalid-parameter", "framework"},
		{"drafts not a boolean", owner, ar + "fw&drafts=yes", nil, 400, "invalid-parameter", "drafts"},
		{"drafts in an Organization session", orgAdmin, ar + "fw&drafts=true", nil, 403, "forbidden", "drafts"},
		{"drafts with no session", nil, ar + "fw&drafts=true", nil, 403, "forbidden", "drafts"},
		{"drafts by a viewer, of a framework that is not", viewer, ar + "nope&drafts=true", nil, 403, "forbidden", "drafts"},
		{"a date that is not a day", owner, ar + "fw&date=2026-12-32", nil, 400, "invalid-parameter", "date"},
		{"a dated component-definition", owner, "/export/oscal?document=component-definition&date=2026-12-06", nil, 400, "invalid-parameter", "date"},
		{"the component-definition at an Organization", owner, "/export/oscal?document=component-definition&scope=organization&scopeId=acme", nil, 400, "invalid-parameter", "scope"},
		{"a dated export at an Organization", owner, ar + "fw&date=2026-12-06&scope=organization&scopeId=acme", nil, 400, "invalid-parameter", "scope"},
		{"an unknown scope", owner, ar + "fw&scope=galaxy", nil, 400, "invalid-parameter", "scope"},
		{"an Organization not named", owner, ar + "fw&scope=organization", nil, 400, "invalid-parameter", "scopeId"},
		{"a region the route does not read", owner, ar + "fw&region=c9", nil, 400, "invalid-parameter", "region"},
		{"a native framework at an Organization", owner, ar + "nat&scope=organization&scopeId=acme", nil, 400, "invalid-parameter", "scope"},
		{"the component-definition of a native framework", owner, "/export/oscal?document=component-definition&framework=nat", nil, 400, "invalid-parameter", "framework"},
		{"a draft without drafts", owner, ar + "dr", nil, 404, "framework-not-found", "framework"},
		{"an unknown framework", owner, ar + "nope", nil, 404, "framework-not-found", "framework"},
		{"the component-definition of an unknown framework", owner, "/export/oscal?document=component-definition&framework=nope", nil, 404, "framework-not-found", "framework"},
		{"an Organization no subject belongs to", owner, ar + "fw&scope=organization&scopeId=nope", nil, 404, "scope-not-found", ""},
		{"the aggregator is not wired", owner, ar + "fw", func(_ *testing.T, r *snapRig) { r.wired = false }, 503, "not-wired", ""},
		{"the snapshots are not wired", owner, ar + "fw", func(_ *testing.T, r *snapRig) { r.snaps = nil }, 503, "not-wired", ""},
		{"the FQDN of the Sovereign is not given", owner, "/export/oscal?document=component-definition", func(_ *testing.T, r *snapRig) { r.snaps.FQDN = "" }, 503, "not-wired", ""},
		{"no model is loaded", owner, ar + "fw", noModel, 503, "model-not-loaded", ""},
		{"dated: no Git", owner, ar + "fw&date=2026-12-06", func(_ *testing.T, r *snapRig) { r.snaps.Git = nil }, 503, "git-unavailable", ""},
		{"dated: no fleet repository", owner, ar + "fw&date=2026-12-06", func(_ *testing.T, r *snapRig) { r.snaps.Git = noRepo{r.git} }, 503, "git-unavailable", ""},
		{"dated: no snapshot at all", owner, ar + "fw&date=2026-12-06", nil, 404, "snapshot-not-found", ""},
		{"dated: today before the timer took it", owner, ar + "fw&date=2026-12-07", withDay, 404, "snapshot-not-found", ""},
		{"dated: a day with no snapshot", owner, ar + "fw&date=2025-12-06", withDay, 404, "snapshot-not-found", ""},
		{"dated: the file is not a posture snapshot", owner, ar + "fw&date=2026-12-07", func(_ *testing.T, r *snapRig) {
			r.git.Put(FleetRepo, SnapshotPath(snapFQDN, r.now), []byte("not json"))
		}, 500, "internal", ""},
		{"dated: a framework neither the model nor the snapshot holds", owner, ar + "nope&date=2026-12-06", withDay, 404, "framework-not-found", "framework"},
		{"dated: a draft without drafts, absent from the snapshot", owner, ar + "dr&date=2026-12-07", func(_ *testing.T, r *snapRig) {
			putFrameworks(r, "2026-12-07", []snapshotFramework{{ID: "fw"}}, "")
		}, 404, "framework-not-found", "framework"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := oscalRig(t)
			if tc.setup != nil {
				tc.setup(t, r)
			}
			code, b := r.get(t, tc.path, tc.claims)
			var body map[string]string
			if err := json.Unmarshal(b, &body); err != nil {
				t.Fatalf("HTTP %d, body %q is not an error: %v", code, b, err)
			}
			if code != tc.status || body["error"] != tc.code || body["parameter"] != tc.param {
				t.Fatalf("HTTP %d %v, want %d %s parameter %q", code, body, tc.status, tc.code, tc.param)
			}
			if d := body["detail"]; len(strings.Fields(d)) < 3 {
				t.Errorf("the detail %q says not why", d)
			}
		})
	}
}

// The link to route R15 holds the framework id as one path segment, escaped.
func TestOSCALFrameworkHref(t *testing.T) {
	x := oscalExport{base: "/api/v1/sovereigns/s1/compliance"}
	for fid, want := range map[string]string{"iso-27001-2022": "/frameworks/iso-27001-2022", "a b/c?d": "/frameworks/a%20b%2Fc%3Fd"} {
		if got := x.frameworkHref(fid); got != x.base+want {
			t.Errorf("frameworkHref(%q) = %q, want %q", fid, got, x.base+want)
		}
	}
}

func TestOSCALToken(t *testing.T) {
	for in, want := range map[string]string{"C-1": "C-1", "5.1.1": "_5.1.1", "AC 2(1)": "AC_2_1_", "": "_", "ac-2.a": "ac-2.a"} {
		if got := oscalToken(in); got != want {
			t.Errorf("oscalToken(%q) = %q, want %q", in, got, want)
		}
	}
}

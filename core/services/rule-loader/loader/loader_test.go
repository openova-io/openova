package loader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

const tenant = "anonymous"

// fakeRuler is the rule API of a ruler as the loader uses it: one tenant, groups by namespace,
// 404 "no rule groups found" for an empty list, durations listed in the ruler's own form.
type fakeRuler struct {
	mu      sync.Mutex
	groups  map[string][]Group
	posts   int
	deletes []string
	tenants []string
	// listStatus and listBody replace the answer to a list when listStatus is not 0.
	listStatus int
	listBody   string
	// refuse names the groups whose write is answered 400.
	refuse map[string]bool
}

func newFakeRuler(t *testing.T) (*fakeRuler, *Ruler) {
	f := &fakeRuler{groups: map[string][]Group{}, refuse: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+RulesPath, func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tenants = append(f.tenants, r.Header.Get("X-Scope-OrgID"))
		switch {
		case f.listStatus != 0:
			w.WriteHeader(f.listStatus)
			_, _ = io.WriteString(w, f.listBody)
		case len(f.groups) == 0:
			http.Error(w, "no rule groups found", http.StatusNotFound)
		default:
			b, err := yaml.Marshal(f.groups)
			if err != nil {
				t.Error(err)
			}
			_, _ = w.Write(b)
		}
	})
	mux.HandleFunc("POST "+RulesPath+"/{ns}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tenants = append(f.tenants, r.Header.Get("X-Scope-OrgID"))
		var g Group
		body, _ := io.ReadAll(r.Body)
		if err := yaml.Unmarshal(body, &g); err != nil || g.Name == "" {
			http.Error(w, "invalid rule group", http.StatusBadRequest)
			return
		}
		if f.refuse[g.Name] {
			http.Error(w, "parse error in expr", http.StatusBadRequest)
			return
		}
		f.posts++
		g = rulerForm(g)
		ns := r.PathValue("ns")
		f.groups[ns] = slices.DeleteFunc(f.groups[ns], func(h Group) bool { return h.Name == g.Name })
		f.groups[ns] = append(f.groups[ns], g)
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("DELETE "+RulesPath+"/{ns}/{group}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tenants = append(f.tenants, r.Header.Get("X-Scope-OrgID"))
		ns, name := r.PathValue("ns"), r.PathValue("group")
		n := len(f.groups[ns])
		f.groups[ns] = slices.DeleteFunc(f.groups[ns], func(h Group) bool { return h.Name == name })
		if len(f.groups[ns]) == n {
			http.Error(w, "group does not exist", http.StatusNotFound)
			return
		}
		if len(f.groups[ns]) == 0 {
			delete(f.groups, ns)
		}
		f.deletes = append(f.deletes, ns+"/"+name)
		w.WriteHeader(http.StatusAccepted)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, &Ruler{BaseURL: srv.URL, Tenant: tenant, Client: srv.Client()}
}

func (f *fakeRuler) snapshot() map[string][]Group {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string][]Group{}
	for ns, gs := range f.groups {
		out[ns] = slices.Clone(gs)
	}
	return out
}

// rulerForm writes the durations of g as the ruler lists them: 60s as 1m, 0 left out.
func rulerForm(g Group) Group {
	g.Interval, g.QueryOffset = form(g.Interval), form(g.QueryOffset)
	g.Rules = slices.Clone(g.Rules)
	for i := range g.Rules {
		g.Rules[i].For, g.Rules[i].KeepFiringFor = form(g.Rules[i].For), form(g.Rules[i].KeepFiringFor)
	}
	return g
}

func form(s string) string {
	ms, ok := millis(s)
	if !ok || ms == 0 {
		return s
	}
	out := ""
	for i, unit := range []string{"y", "w", "d", "h", "m", "s", "ms"} {
		if n := ms / unitMillis[i]; n > 0 {
			out += strconv.FormatInt(n, 10) + unit
			ms -= n * unitMillis[i]
		}
	}
	return out
}

// fakeKube serves the list of PrometheusRule objects, one object a page, to the bearer of the
// token in its file.
type fakeKube struct {
	mu        sync.Mutex
	objs      []PrometheusRule
	tokenFile string
	status    int
	body      string
	tokens    []string
}

func newFakeKube(t *testing.T) (*fakeKube, *Kube) {
	f := &fakeKube{tokenFile: filepath.Join(t.TempDir(), "token")}
	if err := os.WriteFile(f.tokenFile, []byte("token-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+PrometheusRulesPath, func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tokens = append(f.tokens, r.Header.Get("Authorization"))
		if f.status != 0 {
			w.WriteHeader(f.status)
			_, _ = io.WriteString(w, f.body)
			return
		}
		i := 0
		if c := r.URL.Query().Get("continue"); c != "" {
			i, _ = strconv.Atoi(c)
		}
		items := append([]PrometheusRule{}, f.objs[min(i, len(f.objs)):min(i+1, len(f.objs))]...)
		page := map[string]any{"apiVersion": "monitoring.coreos.com/v1", "kind": "PrometheusRuleList", "items": items}
		if i+1 < len(f.objs) {
			page["metadata"] = map[string]string{"continue": strconv.Itoa(i + 1)}
		}
		_ = json.NewEncoder(w).Encode(page)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, &Kube{BaseURL: srv.URL, TokenFile: f.tokenFile, Client: srv.Client()}
}

func (f *fakeKube) set(objs ...PrometheusRule) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objs = objs
}

// obj is a PrometheusRule from its JSON spec.groups.
func obj(t *testing.T, ns, name, groups string) PrometheusRule {
	t.Helper()
	var o PrometheusRule
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"metadata":{"namespace":%q,"name":%q},"spec":{"groups":%s}}`, ns, name, groups)), &o); err != nil {
		t.Fatal(err)
	}
	return o
}

func newLoader(t *testing.T) (*Loader, *fakeKube, *fakeRuler) {
	fk, k := newFakeKube(t)
	fr, r := newFakeRuler(t)
	return &Loader{Source: k, Store: r, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, fk, fr
}

func mustSync(t *testing.T, l *Loader) Result {
	t.Helper()
	res, err := l.Sync(context.Background())
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	return res
}

const (
	groupsA = `[{"name":"slo-a","interval":"1m","rules":[
		{"record":"slo:objective:ratio","expr":"vector(0.99)","labels":{"slo":"a"}},
		{"alert":"Down","expr":"up == 0","for":"60s","keep_firing_for":"2m","labels":{"severity":"critical"},"annotations":{"summary":"down"}}]},
		{"name":"slo-a-extra","rules":[{"record":"x","expr":1}]}]`
	groupsB = `[{"name":"compliance","interval":"30s","limit":10,"query_offset":"1m","rules":[{"record":"y","expr":"sum(z)"}]}]`
)

// TestSyncWritesEveryGroup: each group of each object is in the ruler namespace of its object,
// as the object states it.
func TestSyncWritesEveryGroup(t *testing.T) {
	l, fk, fr := newLoader(t)
	fk.set(obj(t, "mimir", "slo-a", groupsA), obj(t, "mimir", "rules-b", groupsB))
	res := mustSync(t, l)
	if res.Objects != 2 || res.Written != 3 || res.Deleted != 0 || len(res.Refused) != 0 {
		t.Fatalf("result %+v, want 2 objects, 3 written, none deleted or refused", res)
	}
	want := map[string][]Group{
		"prometheusrule_mimir_slo-a": {
			{Name: "slo-a", Interval: "1m", Rules: []Rule{
				{Record: "slo:objective:ratio", Expr: "vector(0.99)", Labels: map[string]string{"slo": "a"}},
				{Alert: "Down", Expr: "up == 0", For: "1m", KeepFiringFor: "2m", Labels: map[string]string{"severity": "critical"}, Annotations: map[string]string{"summary": "down"}},
			}},
			{Name: "slo-a-extra", Rules: []Rule{{Record: "x", Expr: "1"}}},
		},
		"prometheusrule_mimir_rules-b": {
			{Name: "compliance", Interval: "30s", Limit: 10, QueryOffset: "1m", Rules: []Rule{{Record: "y", Expr: "sum(z)"}}},
		},
	}
	if got := fr.snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the ruler holds\n%+v\nwant\n%+v", got, want)
	}
}

// TestSyncSecondPassWritesNothing: a group the ruler holds as the object states it, also with
// its durations in the ruler's form, is not written again.
func TestSyncSecondPassWritesNothing(t *testing.T) {
	l, fk, fr := newLoader(t)
	fk.set(obj(t, "mimir", "slo-a", groupsA), obj(t, "mimir", "rules-b", groupsB))
	mustSync(t, l)
	before := fr.posts
	res := mustSync(t, l)
	if res.Written != 0 || res.Deleted != 0 || fr.posts != before {
		t.Fatalf("second pass %+v with %d writes, want nothing written or removed", res, fr.posts-before)
	}
}

// TestSyncFollowsTheObjects: a changed rule is written again, a group that leaves its object
// and every group of an object that is deleted or being deleted are removed.
func TestSyncFollowsTheObjects(t *testing.T) {
	l, fk, fr := newLoader(t)
	a, b := obj(t, "mimir", "slo-a", groupsA), obj(t, "mimir", "rules-b", groupsB)
	fk.set(a, b)
	mustSync(t, l)

	changed := obj(t, "mimir", "slo-a", strings.Replace(groupsA, "up == 0", "up < 1", 1))
	fk.set(changed, b)
	if res := mustSync(t, l); res.Written != 1 || res.Deleted != 0 {
		t.Fatalf("after a changed expression: %+v, want 1 written", res)
	}
	if got := fr.snapshot()["prometheusrule_mimir_slo-a"][1].Rules[1].Expr; got != "up < 1" {
		t.Fatalf("the ruler evaluates %q, want the changed expression", got)
	}

	fewer := changed
	fewer.Spec.Groups = fewer.Spec.Groups[:1]
	fk.set(fewer, b)
	if res := mustSync(t, l); res.Written != 0 || res.Deleted != 1 {
		t.Fatalf("after a group left its object: %+v, want 1 removed", res)
	}
	if got := fr.deletes; !slices.Equal(got, []string{"prometheusrule_mimir_slo-a/slo-a-extra"}) {
		t.Fatalf("removed %v, want the group that left", got)
	}

	going := b
	going.Metadata.DeletionTimestamp = "2026-12-03T10:00:00Z"
	fk.set(fewer, going)
	mustSync(t, l)
	fk.set(fewer)
	mustSync(t, l)
	got := fr.snapshot()
	if _, ok := got["prometheusrule_mimir_rules-b"]; ok || len(got) != 1 || len(got["prometheusrule_mimir_slo-a"]) != 1 {
		t.Fatalf("after the object rules-b went the ruler holds %+v, want only slo-a's one group", got)
	}
}

// TestSyncLeavesOtherNamespaces: a group under a namespace the loader does not own stays.
func TestSyncLeavesOtherNamespaces(t *testing.T) {
	l, fk, fr := newLoader(t)
	fr.groups["team-a"] = []Group{{Name: "mine", Rules: []Rule{{Record: "m", Expr: "vector(1)"}}}}
	fk.set()
	if res := mustSync(t, l); res.Deleted != 0 {
		t.Fatalf("%+v, want nothing removed", res)
	}
	if got := fr.snapshot(); len(got["team-a"]) != 1 || len(fr.deletes) != 0 {
		t.Fatalf("the ruler holds %+v after removing %v, want team-a untouched", got, fr.deletes)
	}
}

// TestSyncRefusedListChangesNothing: when either list is refused or is no list, the pass
// fails, and nothing is written or removed, not even the groups of objects that are gone.
func TestSyncRefusedListChangesNothing(t *testing.T) {
	for _, tc := range []struct {
		name               string
		kubeStatus         int
		kubeBody           string
		rulerStatus        int
		rulerBody, wantErr string
	}{
		{name: "the API server forbids the list", kubeStatus: 403, kubeBody: `{"kind":"Status","code":403}`, wantErr: "403 Forbidden"},
		{name: "the kind is not installed", kubeStatus: 404, kubeBody: "404 page not found", wantErr: "404 Not Found"},
		{name: "an answer without items", kubeStatus: 200, kubeBody: `{"kind":"Status"}`, wantErr: "the answer has no items"},
		{name: "the ruler fails", rulerStatus: 500, rulerBody: "internal", wantErr: "500 Internal Server Error"},
		{name: "the rule API is off", rulerStatus: 404, rulerBody: "404 page not found", wantErr: "404 Not Found"},
		{name: "the ruler answers nothing", rulerStatus: 200, rulerBody: "", wantErr: "without a map of namespaces"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, fk, fr := newLoader(t)
			fk.set(obj(t, "mimir", "slo-a", groupsA))
			mustSync(t, l)
			fr.groups["prometheusrule_mimir_gone"] = []Group{{Name: "old", Rules: []Rule{{Record: "o", Expr: "vector(1)"}}}}
			before, posts := fr.snapshot(), fr.posts
			fk.set(obj(t, "mimir", "slo-a", strings.Replace(groupsA, "up == 0", "up < 1", 1)))
			fk.status, fk.body = tc.kubeStatus, tc.kubeBody
			fr.listStatus, fr.listBody = tc.rulerStatus, tc.rulerBody
			_, err := l.Sync(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Sync error %v, want one naming %q", err, tc.wantErr)
			}
			if got := fr.snapshot(); fr.posts != posts || len(fr.deletes) != 0 || !reflect.DeepEqual(got, before) {
				t.Fatalf("a refused pass wrote %d and removed %v", fr.posts-posts, fr.deletes)
			}
		})
	}
}

// TestSyncBadObjectKeepsItsGroups: an object that cannot be converted is named, its groups
// stay in the ruler as they are, and the other objects are written.
func TestSyncBadObjectKeepsItsGroups(t *testing.T) {
	l, fk, fr := newLoader(t)
	a, b := obj(t, "mimir", "slo-a", groupsA), obj(t, "mimir", "rules-b", groupsB)
	fk.set(a, b)
	mustSync(t, l)
	twice := obj(t, "mimir", "rules-b", `[{"name":"compliance","rules":[{"record":"y","expr":"1"}]},{"name":"compliance","rules":[{"record":"y","expr":"2"}]}]`)
	fk.set(obj(t, "mimir", "slo-a", strings.Replace(groupsA, "up == 0", "up < 1", 1)), twice)
	res := mustSync(t, l)
	if res.Written != 1 || res.Deleted != 0 || len(res.Refused) != 1 || !strings.Contains(res.Refused[0], `PrometheusRule mimir/rules-b: two groups are named "compliance"`) {
		t.Fatalf("%+v, want slo-a written and rules-b refused by name", res)
	}
	if got := fr.snapshot()["prometheusrule_mimir_rules-b"]; len(got) != 1 || got[0].Rules[0].Expr != "sum(z)" {
		t.Fatalf("the refused object's groups are %+v, want them as they were", got)
	}
}

// TestSyncRulerRefusesOneGroup: a group the ruler refuses is named; the others are written.
func TestSyncRulerRefusesOneGroup(t *testing.T) {
	l, fk, fr := newLoader(t)
	fr.refuse["slo-a-extra"] = true
	fk.set(obj(t, "mimir", "slo-a", groupsA), obj(t, "mimir", "rules-b", groupsB))
	res := mustSync(t, l)
	if res.Written != 2 || len(res.Refused) != 1 || !strings.Contains(res.Refused[0], "write prometheusrule_mimir_slo-a/slo-a-extra") || !strings.Contains(res.Refused[0], "400 Bad Request") {
		t.Fatalf("%+v, want 2 written and slo-a-extra refused by name", res)
	}
	got := fr.snapshot()
	if len(got["prometheusrule_mimir_slo-a"]) != 1 || len(got["prometheusrule_mimir_rules-b"]) != 1 {
		t.Fatalf("the ruler holds %+v, want slo-a and compliance", got)
	}
}

// TestSyncSendsTenantAndToken: every request to the ruler names the tenant, and every list of
// the objects carries the token as the file holds it at that moment.
func TestSyncSendsTenantAndToken(t *testing.T) {
	l, fk, fr := newLoader(t)
	fk.set(obj(t, "mimir", "slo-a", groupsA), obj(t, "mimir", "rules-b", groupsB))
	mustSync(t, l)
	if err := os.WriteFile(fk.tokenFile, []byte("token-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	fk.set()
	mustSync(t, l)
	// Two pages in the first pass, one in the second.
	if want := []string{"Bearer token-1", "Bearer token-1", "Bearer token-2"}; !slices.Equal(fk.tokens, want) {
		t.Fatalf("the lists carried %v, want %v", fk.tokens, want)
	}
	// List, three writes; list, three removals.
	if len(fr.tenants) != 8 || slices.ContainsFunc(fr.tenants, func(s string) bool { return s != tenant }) {
		t.Fatalf("the ruler saw the tenants %v, want %s on all 8 requests", fr.tenants, tenant)
	}
}

func TestConvert(t *testing.T) {
	o := obj(t, "ns", "n", `[{"name":"g","labels":{"team":"x","severity":"info"},"rules":[{"alert":"A","expr":42,"labels":{"severity":"critical"}},{"record":"r","expr":"vector(1)"}]}]`)
	got, err := Convert(o)
	if err != nil {
		t.Fatal(err)
	}
	want := []Group{{Name: "g", Rules: []Rule{
		{Alert: "A", Expr: "42", Labels: map[string]string{"team": "x", "severity": "critical"}},
		{Record: "r", Expr: "vector(1)", Labels: map[string]string{"team": "x", "severity": "info"}},
	}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Convert gave %+v, want %+v", got, want)
	}
	for _, tc := range []struct{ name, groups, want string }{
		{"a group without name", `[{"rules":[]}]`, "group 0 has no name"},
		{"a slash in a group name", `[{"name":"a/b","rules":[]}]`, "holds a slash"},
		{"two groups of one name", `[{"name":"g","rules":[]},{"name":"g","rules":[]}]`, `two groups are named "g"`},
		{"a rule that is both", `[{"name":"g","rules":[{"record":"r","alert":"A","expr":"1"}]}]`, "rule 0 of group \"g\" is not exactly one"},
		{"a rule that is neither", `[{"name":"g","rules":[{"expr":"1"}]}]`, "rule 0 of group \"g\" is not exactly one"},
		{"a rule without expression", `[{"name":"g","rules":[{"record":"r","expr":" "}]}]`, "rule 0 of group \"g\" has no expression"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Convert(obj(t, "ns", "n", tc.groups)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Convert error %v, want %q", err, tc.want)
			}
		})
	}
}

func TestEqualDurations(t *testing.T) {
	g := func(interval, forD string) Group {
		return Group{Name: "g", Interval: interval, Rules: []Rule{{Alert: "A", Expr: "1", For: forD}}}
	}
	for _, tc := range []struct {
		a, b Group
		want bool
	}{
		{g("1m", "60s"), g("60s", "1m"), true},
		{g("", "0s"), g("0", ""), true},
		{g("1h30m", "90s"), g("90m", "1m30s"), true},
		{g("1m", "2m"), g("1m", "3m"), false},
		{g("1m", "soon"), g("1m", "soon"), true},
		{g("1m", "soon"), g("1m", "2m"), false},
		{g("1m", ""), Group{Name: "g", Interval: "1m", Rules: []Rule{{Alert: "A", Expr: "1", Labels: map[string]string{}}}}, true},
	} {
		if got := Equal(tc.a, tc.b); got != tc.want {
			t.Errorf("Equal(%+v, %+v) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestReadiness(t *testing.T) {
	s := &Status{}
	srv := httptest.NewServer(NewMux(s))
	defer srv.Close()
	get := func(path string) (int, string) {
		resp, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, _ := get("/healthz"); code != 200 {
		t.Fatalf("/healthz %d, want 200", code)
	}
	if code, body := get("/readyz"); code != 503 || !strings.Contains(body, "no pass has ended yet") {
		t.Fatalf("/readyz before a pass: %d %q, want 503", code, body)
	}
	s.Record(nil)
	if code, _ := get("/readyz"); code != 200 {
		t.Fatalf("/readyz after a pass: %d, want 200", code)
	}
	s.Record(errors.New("list rule groups: 500"))
	if code, body := get("/readyz"); code != 503 || !strings.Contains(body, "list rule groups: 500") {
		t.Fatalf("/readyz after a refused pass: %d %q, want 503 with the reason", code, body)
	}
}

// TestSyncLoadsTheObjectives: the platform's objectives, the files of
// clusters/_template/sovereign-region/observability/, each become their ruler namespace with
// every rule of the file, its absent alert included; so do the files of the
// alerts on the databases' archives and on the outbox.
func TestSyncLoadsTheObjectives(t *testing.T) {
	dir := "../../../../clusters/_template/sovereign-region/observability"
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil || len(files) < 2 {
		t.Fatalf("the objectives in %s: %v %v", dir, files, err)
	}
	l, fk, fr := newLoader(t)
	var objs []PrometheusRule
	for _, f := range files {
		data, err := os.ReadFile(f) //nolint:gosec // G304: a file of this repository
		if err != nil {
			t.Fatal(err)
		}
		var kept bytes.Buffer
		for _, line := range strings.Split(string(data), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "#") {
				kept.WriteString(line + "\n")
			}
		}
		var o PrometheusRule
		if err := json.Unmarshal(kept.Bytes(), &o); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		objs = append(objs, o)
	}
	fk.set(objs...)
	res := mustSync(t, l)
	if res.Written != len(files) || len(res.Refused) != 0 {
		t.Fatalf("%+v, want one group written for each of the %d objectives", res, len(files))
	}
	got := fr.snapshot()
	for _, o := range objs {
		groups := got["prometheusrule_mimir_"+o.Metadata.Name]
		if len(groups) != 1 || groups[0].Name != o.Metadata.Name || len(groups[0].Rules) != len(o.Spec.Groups[0].Rules) {
			t.Fatalf("the ruler holds %+v for %s, want its one group with %d rules", groups, o.Metadata.Name, len(o.Spec.Groups[0].Rules))
		}
		alerts := []string{}
		for _, r := range groups[0].Rules {
			if r.Alert != "" {
				alerts = append(alerts, r.Alert)
			}
		}
		want := []string{"SLOErrorBudgetBurnFast", "SLOErrorBudgetBurnSlow", "SLOIndicatorAbsent"}
		switch o.Metadata.Name {
		case "database-archive":
			want = []string{"DatabaseArchiveFailing", "DatabaseArchiveWaiting", "DatabaseWithoutBackup"}
		case "object-store-places":
			want = []string{"ObjectStorePlacesLow"}
		case "event-outbox":
			want = []string{"EventOutboxStandsStill"}
		case "provisioning-outbox":
			want = []string{"ProvisioningAnswerStandsStill", "ProvisioningAnswersUnwatched"}
		}
		if o.Metadata.Name == "cloud-drift" {
			want = []string{"CloudDiffers", "CloudNotKnown"}
		}
		if o.Metadata.Name == "audit-record-waiting" {
			want = []string{"AuditRecordWaiting"}
		}
		if o.Metadata.Name == "region-loss" {
			want = []string{"RegionLossNotCovered"}
		}
		if !slices.Equal(alerts, want) {
			t.Fatalf("%s: the ruler evaluates the alerts %v, want %v", o.Metadata.Name, alerts, want)
		}
	}
}

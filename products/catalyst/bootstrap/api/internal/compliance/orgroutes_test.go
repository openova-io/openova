package compliance

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// orgHeader names the Organization of the session in these tests; the API
// takes it from the session (Deps.Org is handler.orgScopeForRequest).
const orgHeader = "X-Test-Organization"

var (
	orgBase = BaseOrganization
	sovBase = strings.Replace(BaseSovereign, "{id}", "s1", 1)
)

// orgFixture is cluster c scored with testModel, holding two Organizations:
// web and db of acme in namespace acme (Environment acme-prod), api of bravo
// in namespace bravo-prod (Environment bravo-prod), coredns of no
// Organization in kube-system, and the namespace shared holding cron of acme
// and batch of bravo. web, api and batch fail the check replicas.
func orgFixture(t *testing.T) *ReadModel {
	t.Helper()
	web, db, api, dns, cron, batch := wl("acme", "web"), wl("acme", "db"), wl("bravo-prod", "api"), wl("kube-system", "coredns"), wl("shared", "cron"), wl("shared", "batch")
	of := func(k SubjectKey, org, app string) Subject {
		return Subject{Key: k, Organization: org, Environment: org + "-prod", EnvironmentType: "prod", Application: app, Exposure: "production"}
	}
	res := factsResolver{web: of(web, "acme", "web"), db: of(db, "acme", "db"), api: of(api, "bravo", "api"), cron: of(cron, "acme", "cron"), batch: of(batch, "bravo", "batch")}
	at := time.Date(2026, 11, 20, 9, 0, 4, 0, time.UTC)
	f := func(k SubjectKey, r Result) Finding {
		return Finding{Check: "replicas", Source: SourceKyverno, Subject: k, Result: r, Message: "replicas " + string(r), ObservedAt: at,
			Evidence: ObjectRef{APIVersion: "wgpolicyk8s.io/v1alpha2", Kind: "PolicyReport", Namespace: k.Namespace, Name: "r"}}
	}
	by := map[string][]Finding{"r": {f(web, Fail), f(db, Pass), f(api, Fail), f(dns, Pass), f(cron, Pass), f(batch, Fail)}}
	rm := NewReadModel(nil, res, fakeAdapter{by: by})
	rm.models["c"] = testModel()
	rm.Apply(report("r", k8scache.EventAdded))
	return rm
}

// orgTarget is the Target of cluster c over the read model rm.
func orgTarget(rm *ReadModel, s *Stream) Target {
	return Target{Cluster: "c", Model: rm, Stream: s, Heartbeat: time.Hour, Modes: func() map[string]string { return map[string]string{"replicas": "enforce"} }}
}

// orgRouter registers the routes of the Sovereign and those of the
// Organization over target; the Organization of a request is its orgHeader.
func orgRouter(target Target) chi.Router {
	d := Deps{
		Target: func(*http.Request) (Target, bool) { return target, true },
		Org:    func(r *http.Request) (string, bool) { o := r.Header.Get(orgHeader); return o, o != "" },
	}
	r := chi.NewRouter()
	Register(r, d)
	RegisterOrg(r, d)
	return r
}

// serveOrg answers one GET of path as a session of the Organization org
// ("": a session of no Organization). The request ends after 5 seconds, so a
// stream opened where a refusal was due fails the test instead of hanging it.
func serveOrg(t *testing.T, target Target, org, path string) (int, map[string]any) {
	t.Helper()
	return serveWith(t, orgRouter(target), org, path)
}

func serveWith(t *testing.T, h http.Handler, org, path string) (int, map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	if org != "" {
		req.Header.Set(orgHeader, org)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("GET %s: HTTP %d, body %q is not a JSON object: %v", path, rec.Code, rec.Body.String(), err)
	}
	return rec.Code, body
}

// TestOrgRoutesForceTheScope is the table of what a session reads under
// BaseOrganization: the scope of its own Organization when it names none, a
// scope inside it, and 403 forbidden-scope for every scope outside it.
func TestOrgRoutesForceTheScope(t *testing.T) {
	target := orgTarget(orgFixture(t), NewStream(4))
	// What the routes of the Sovereign answer, so that a narrowed answer below
	// is the Organization's and not the fixture's.
	_, all := serveOrg(t, target, "", sovBase+"/subjects")
	if got := pick(all["items"], "subject.name"); !reflect.DeepEqual(sorted(got), []string{"api", "batch", "coredns", "cron", "db", "web"}) {
		t.Fatalf("the Sovereign's subjects: %v, want the six workloads", got)
	}
	refuse := "403 forbidden-scope"
	for _, c := range []struct {
		org, path, want string
	}{
		{"", "/posture", refuse},
		{"", "/subjects", refuse},
		{"acme", "/subjects", "200 cron db web"},
		{"bravo", "/subjects", "200 api batch"},
		{"acme", "/subjects?scope=organization&scopeId=acme", "200 cron db web"},
		{"acme", "/subjects?scope=organization&scopeId=bravo", refuse},
		{"acme", "/subjects?scope=organization", refuse},
		{"acme", "/subjects?scopeId=acme", refuse},
		{"acme", "/subjects?scope=sovereign", refuse},
		{"acme", "/subjects?scope=region&scopeId=c", "400 invalid-parameter"},
		{"acme", "/subjects?scope=namespace&scopeId=c/acme", "200 db web"},
		{"acme", "/subjects?scope=namespace&scopeId=c/kube-system", refuse},
		{"acme", "/subjects?scope=namespace&scopeId=c/shared", refuse},
		{"acme", "/subjects?scope=namespace&scopeId=c/acme-dev", refuse},
		{"acme", "/subjects?scope=environment&scopeId=acme-prod", "200 cron db web"},
		{"acme", "/subjects?scope=environment&scopeId=bravo-prod", refuse},
		{"acme", "/subjects?scope=application&scopeId=acme/web", "200 web"},
		{"acme", "/subjects?scope=application&scopeId=bravo/api", refuse},
		{"acme", "/subjects?scope=workload&scopeId=c/acme/Deployment/db", "200 db"},
		{"acme", "/subjects?scope=workload&scopeId=c/shared/Deployment/batch", refuse},
		{"acme", "/subjects?scope=tenant&scopeId=acme", "400 invalid-parameter"},
		{"acme", "/subjects/c/acme/deployment/web", "200 web"},
		{"acme", "/subjects/c/shared/Deployment/cron", "200 cron"},
		{"acme", "/subjects/c/bravo-prod/Deployment/api", refuse},
		{"acme", "/subjects/c/kube-system/Deployment/coredns", refuse},
		{"bravo", "/subjects/c/acme/Deployment/web", refuse},
		{"acme", "/posture?scope=organization&scopeId=bravo", refuse},
		{"acme", "/checks?scope=sovereign", refuse},
		{"acme", "/findings?scope=organization&scopeId=bravo", refuse},
		{"acme", "/history?scope=sovereign", refuse},
		{"acme", "/frameworks?scope=organization&scopeId=bravo", refuse},
		{"acme", "/stream?scope=sovereign", refuse},
	} {
		code, body := serveOrg(t, target, c.org, orgBase+c.path)
		got := fmt.Sprintf("%d %v", code, body["error"])
		switch {
		case code == http.StatusOK && body["items"] != nil:
			got = fmt.Sprintf("%d %s", code, strings.Join(sorted(pick(body["items"], "subject.name")), " "))
		case code == http.StatusOK && body["subject"] != nil:
			got = fmt.Sprintf("%d %v", code, pick([]any{body["subject"]}, "subject.name")[0])
		}
		if got != c.want {
			t.Errorf("%s as %q: %s %v, want %s", c.path, c.org, got, body, c.want)
		}
		if code == http.StatusForbidden && (body["detail"] == nil || body["detail"] == "") {
			t.Errorf("%s as %q: a refusal with no sentence: %v", c.path, c.org, body)
		}
	}
}

// TestOrgRoutesReadTheOrganizationOnly: the findings and the posture of an
// Organization count its own subjects, and its posture compares with nothing
// of the Sovereign, whose figures are every Organization's.
func TestOrgRoutesReadTheOrganizationOnly(t *testing.T) {
	target := orgTarget(orgFixture(t), NewStream(4))
	_, sov := serveOrg(t, target, "", sovBase+"/findings?check=replicas&limit=500")
	_, own := serveOrg(t, target, "acme", orgBase+"/findings?check=replicas&limit=500")
	if got := sorted(pick(sov["items"], "subject.name", "result")); !reflect.DeepEqual(got, []string{"api|fail", "batch|fail", "coredns|exempt", "cron|pass", "db|pass", "web|fail"}) {
		t.Fatalf("the Sovereign's findings: %v", got)
	}
	if got := sorted(pick(own["items"], "subject.name", "result")); !reflect.DeepEqual(got, []string{"cron|pass", "db|pass", "web|fail"}) {
		t.Errorf("acme's findings: %v, want those of cron, db and web only", got)
	}
	code, sp := serveOrg(t, target, "", sovBase+"/posture?scope=organization&scopeId=acme")
	if code != http.StatusOK || len(sp["comparison"].(map[string]any)) == 0 {
		t.Fatalf("the Sovereign's posture of acme: HTTP %d, comparison %v; want the Sovereign's axis values", code, sp["comparison"])
	}
	code, op := serveOrg(t, target, "acme", orgBase+"/posture")
	if code != http.StatusOK || op["scope"] != ScopeOrganization || op["id"] != "acme" || op["subjects"] != float64(3) || op["subjectsFailing"] != float64(1) {
		t.Fatalf("acme's posture: HTTP %d scope %v id %v subjects %v failing %v; want organization acme, 3 subjects, 1 failing", code, op["scope"], op["id"], op["subjects"], op["subjectsFailing"])
	}
	if c, ok := op["comparison"].(map[string]any); !ok || len(c) != 0 {
		t.Errorf("acme's posture compares with %v, want an empty comparison: the Sovereign's values are every Organization's", op["comparison"])
	}
	for _, k := range []string{"overall", "counts", "axes"} {
		if sp[k] == nil || !reflect.DeepEqual(op[k], sp[k]) {
			t.Errorf("acme's %s %v, want that of the Sovereign's posture of acme %v", k, op[k], sp[k])
		}
	}
}

// TestOrgRoutesRefuseAnEmptyOrganization: a session whose Organization is
// empty or blank reads nothing of any Organization: 403 forbidden-scope and
// no list, never the Sovereign's view.
func TestOrgRoutesRefuseAnEmptyOrganization(t *testing.T) {
	target := orgTarget(orgFixture(t), NewStream(4))
	for _, raw := range []string{"", " "} {
		r := chi.NewRouter()
		RegisterOrg(r, Deps{
			Target: func(*http.Request) (Target, bool) { return target, true },
			Org:    func(*http.Request) (string, bool) { return raw, true },
		})
		for _, path := range []string{"/subjects", "/posture", "/findings?check=replicas", "/stream"} {
			code, body := serveWith(t, r, "", orgBase+path)
			if code != http.StatusForbidden || body["error"] != "forbidden-scope" || body["items"] != nil {
				t.Errorf("%s as the Organization %q: HTTP %d %v, want 403 forbidden-scope and no list", path, raw, code, body)
			}
		}
	}
}

// TestOrgResilienceScheduleNotMeasured: a schedule of the Organization whose
// runs cannot be read is not-measured on the Organization's own route, never
// passing and never failing.
func TestOrgResilienceScheduleNotMeasured(t *testing.T) {
	store := backupStore()
	delete(store, k8scache.KindVeleroBackup)
	delete(store, k8scache.KindCNPGBackup)
	store[k8scache.KindVeleroSchedule][0].Object["spec"].(map[string]any)["template"] = map[string]any{"includedNamespaces": []any{"shop"}}
	code, body := serveOrg(t, orgTarget(resilienceFixture(t, store), NewStream(4)), "shop", orgBase+"/resilience")
	sum := pick([]any{body["summary"]}, "schedules", "schedulesFailing")[0]
	if got := pick(body["items"], "name", "result"); code != http.StatusOK || sum != "1|0" || !reflect.DeepEqual(got, []string{"daily|not-measured"}) {
		t.Errorf("shop's schedules with no run readable: HTTP %d, summary %s, items %v; want the schedule daily not-measured and none failing", code, sum, got)
	}
}

func sorted(s []string) []string {
	out := append([]string{}, s...)
	sort.Strings(out)
	return out
}

// TestOrgFrame: what the stream of acme sends of each frame.
func TestOrgFrame(t *testing.T) {
	target := orgTarget(orgFixture(t), NewStream(4))
	frame := func(refs ...ScopeRef) Frame {
		b, _ := json.Marshal(map[string]any{"seq": 7, "cluster": "c", "scopes": refs, "kinds": []string{"finding"}})
		return Frame{Seq: 7, Event: EventChange, Data: b}
	}
	sov, acme, bravo := ScopeRef{ScopeSovereign, ""}, ScopeRef{ScopeOrganization, "acme"}, ScopeRef{ScopeOrganization, "bravo"}
	web, api := ScopeRef{ScopeWorkload, "c/acme/Deployment/web"}, ScopeRef{ScopeWorkload, "c/bravo-prod/Deployment/api"}
	shared := ScopeRef{ScopeNamespace, "c/shared"}
	// The frames as re-read with their keys in order.
	acmeOut := `{"cluster":"c","kinds":["finding"],"scopes":[{"id":"c/acme/Deployment/web","scope":"workload"},{"id":"acme","scope":"organization"},{"id":"","scope":"sovereign"}],"seq":7}`
	for label, c := range map[string]struct {
		in   Frame
		want string // "" not sent
	}{
		"a resync":                 {Frame{Seq: 3, Event: EventResync, Data: []byte(`{"seq":3}`)}, `{"seq":3}`},
		"acme's change":            {frame(web, acme, sov), acmeOut},
		"the Sovereign's change":   {frame(sov), `{"cluster":"c","kinds":["finding"],"scopes":[{"id":"","scope":"sovereign"}],"seq":7}`},
		"bravo's change":           {frame(api, bravo, sov), ""},
		"a shared namespace only":  {frame(shared, ScopeRef{ScopeRegion, "c"}, sov), ""},
		"a change of both":         {frame(web, api, shared, acme, bravo, sov), acmeOut},
		"a body that is not JSON":  {Frame{Seq: 8, Event: EventChange, Data: []byte(`{`)}, ""},
		"scopes that are not refs": {Frame{Seq: 9, Event: EventChange, Data: []byte(`{"scopes":"acme"}`)}, ""},
	} {
		out, sent := orgFrame(target, "acme", c.in)
		got := ""
		if sent {
			var v any
			if json.Unmarshal(out.Data, &v) != nil {
				t.Fatalf("%s: data %q is not JSON", label, out.Data)
			}
			b, _ := json.Marshal(v) // keys in order, as the want is written
			got = string(b)
			if out.Seq != c.in.Seq || out.Event != c.in.Event {
				t.Errorf("%s: seq %d event %s, want those of input %d %s", label, out.Seq, out.Event, c.in.Seq, c.in.Event)
			}
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", label, got, c.want)
		}
	}
}

// TestOrgStreamSendsTheOrganizationsChangesOnly: over HTTP, the stream of
// acme does not send bravo's change and sends acme's.
func TestOrgStreamSendsTheOrganizationsChangesOnly(t *testing.T) {
	s, fire := manualStream(8)
	srv := httptest.NewServer(orgRouter(orgTarget(orgFixture(t), s)))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second) // a frame that never comes fails the read, not the run
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+orgBase+"/stream", nil)
	req.Header.Set(orgHeader, "acme")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d, want 200", res.StatusCode)
	}
	lines := bufio.NewReader(res.Body)
	read := func(n int) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			line, err := lines.ReadString('\n')
			if err != nil {
				t.Fatalf("read: %v after %q", err, b.String())
			}
			b.WriteString(line)
		}
		return b.String()
	}
	if got := read(2); got != ": connected cluster=c\n\n" {
		t.Fatalf("the stream starts with %q", got)
	}
	s.Changed("c", KindFinding, []ScopeRef{{ScopeWorkload, "c/bravo-prod/Deployment/api"}, {ScopeOrganization, "bravo"}})
	(*fire)[0]()
	s.Changed("c", KindFinding, []ScopeRef{{ScopeWorkload, "c/acme/Deployment/web"}, {ScopeOrganization, "acme"}})
	(*fire)[1]()
	want := "id: 2\nevent: change\ndata: {\"seq\":2,\"cluster\":\"c\",\"scopes\":[{\"scope\":\"workload\",\"id\":\"c/acme/Deployment/web\"},{\"scope\":\"organization\",\"id\":\"acme\"}],\"kinds\":[\"finding\"]}\n\n"
	if got := read(4); got != want {
		t.Errorf("the first event acme reads: %q, want %q (bravo's first event is not sent)", got, want)
	}
}

// TestOrgCompareKeepsTheOrganizationsRows: of a comparison of two snapshots,
// acme reads the rows of its own scopes; the Sovereign's, a region's and
// bravo's are not sent.
func TestOrgCompareKeepsTheOrganizationsRows(t *testing.T) {
	target := orgTarget(orgFixture(t), NewStream(4))
	n := func(v int) *int { return &v }
	rows := []compareRow{
		{Scope: ScopeSovereign, From: n(1), To: n(2)},
		{Scope: ScopeRegion, ID: "c", From: n(1), To: n(2)},
		{Scope: ScopeOrganization, ID: "acme", From: n(3), To: n(4)},
		{Scope: ScopeOrganization, ID: "bravo", From: n(5), To: n(6)},
		{Scope: ScopeEnvironment, ID: "acme-prod", From: n(7)},
		{Scope: ScopeEnvironment, ID: "bravo-prod", From: n(8)},
		{Scope: ScopeApplication, ID: "acme/web", To: n(9)},
		{Scope: ScopeNamespace, ID: "c/shared", To: n(10)},
	}
	var got []string
	for _, row := range orgCompare(target, "acme", rows) {
		got = append(got, row.Scope+" "+row.ID)
	}
	if want := []string{"organization acme", "environment acme-prod", "application acme/web"}; !reflect.DeepEqual(got, want) {
		t.Errorf("acme's rows: %q, want %q", got, want)
	}
}

// TestOrgHistoryComparesTheOrganizationsRowsOnly: the comparison of two
// snapshots read under BaseOrganization lists the rows of the session's
// Organization, never the Sovereign's, a region's or another Organization's.
func TestOrgHistoryComparesTheOrganizationsRowsOnly(t *testing.T) {
	r := newSnapRig(t, true)
	for _, d := range []struct {
		date             string
		sov, acme, bravo int
	}{{"2026-12-05", 60, 55, 40}, {"2026-12-06", 70, 65, 45}} {
		doc := snapshotDoc{Schema: SnapshotSchema, Date: d.date, Scopes: []snapshotScope{
			{Scope: ScopeSovereign, Overall: &d.sov}, {Scope: ScopeRegion, ID: "c", Overall: &d.sov},
			{Scope: ScopeOrganization, ID: "acme", Overall: &d.acme}, {Scope: ScopeOrganization, ID: "bravo", Overall: &d.bravo},
		}}
		b, _ := json.Marshal(doc)
		r.git.Put(FleetRepo, SnapshotDir(snapFQDN)+"/2026/"+d.date+".json", b)
	}
	rt := chi.NewRouter()
	RegisterOrg(rt, Deps{Snapshots: r.snaps,
		Target: func(*http.Request) (Target, bool) { return r.target(), true },
		Org:    func(q *http.Request) (string, bool) { o := q.Header.Get(orgHeader); return o, o != "" }})
	for org, want := range map[string][]string{"acme": {"organization|acme|55|65"}, "bravo": {"organization|bravo|40|45"}} {
		req := httptest.NewRequest(http.MethodGet, orgBase+"/history?days=1&from=2026-12-05&to=2026-12-06", nil)
		req.Header.Set(orgHeader, org)
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d %q", org, rec.Code, rec.Body.String())
		}
		if got := pick(body["compare"], "scope", "id", "from", "to"); !reflect.DeepEqual(got, want) {
			t.Errorf("%s compares %v, want %v", org, got, want)
		}
	}
}

// TestOrgResilienceLocationsNameNoBucket: the storage locations of the backup
// tool are the Sovereign's; an Organization reads their state, not where they
// are.
func TestOrgResilienceLocationsNameNoBucket(t *testing.T) {
	target := orgTarget(resilienceFixture(t, backupStore()), NewStream(4))
	fields := []string{"name", "provider", "bucket", "default", "phase"}
	code, body := serveOrg(t, target, "", sovBase+"/resilience?view=locations")
	if got, want := pick(body["items"], fields...), []string{"default|aws|b1|true|Available", "secondary|aws|b2|false|Unavailable"}; code != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Fatalf("the Sovereign's locations: HTTP %d %v, want %v", code, got, want)
	}
	code, body = serveOrg(t, target, "shop", orgBase+"/resilience?view=locations")
	if got, want := pick(body["items"], fields...), []string{"default|||true|Available", "secondary|||false|Unavailable"}; code != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Errorf("shop's locations: HTTP %d %v, want %v", code, got, want)
	}
}

// TestOrgRuntimeSharedNamespace: an unattributed runtime finding is listed in
// every scope holding a workload of its namespace; to an Organization only
// when every workload of that namespace is its own.
func TestOrgRuntimeSharedNamespace(t *testing.T) {
	web, cron, batch := wl("acme", "web"), wl("shared", "cron"), wl("shared", "batch")
	of := func(k SubjectKey, org string) Subject {
		return Subject{Key: k, Organization: org, Environment: org + "-prod", EnvironmentType: "prod", Application: k.Name, Exposure: "production"}
	}
	f := func(k SubjectKey) Finding {
		return Finding{Check: "replicas", Source: SourceKyverno, Subject: k, Result: Pass, ObservedAt: runtimeNow}
	}
	rm := NewReadModel(nil, runtimeClock{factsResolver{web: of(web, "acme"), cron: of(cron, "acme"), batch: of(batch, "bravo")}}, fakeAdapter{by: map[string][]Finding{"r": {f(web), f(cron), f(batch)}}})
	m := testModel()
	m.Runtime = &RuntimeRules{MinPriority: "warning", OpenDays: 7}
	rm.models["c"] = m
	rm.Apply(report("r", k8scache.EventAdded))
	pod := func(ns, name string) RuntimeFinding {
		p := rf(SubjectKey{Cluster: "c", Namespace: ns, Kind: "Pod", Name: name}, "Read sensitive file untrusted", "warning", 1, runtimeNow.Add(-time.Hour))
		p.Unattributed = true
		return p
	}
	rm.RuntimeFrom(fakeRuntime{cluster: "c", last: runtimeNow.Add(-time.Hour), findings: []RuntimeFinding{
		rf(web, "Terminal shell in container", "warning", 2, runtimeNow.Add(-2*time.Hour)),
		pod("acme", "web-1"), pod("shared", "batch-1"),
	}})
	target := orgTarget(rm, NewStream(4))
	code, body := serveOrg(t, target, "", sovBase+"/runtime?scope=organization&scopeId=acme")
	if got := sorted(pick(body["items"], "subject.name")); code != http.StatusOK || !reflect.DeepEqual(got, []string{"batch-1", "web", "web-1"}) {
		t.Fatalf("the Sovereign's runtime of acme: HTTP %d %v, want the unattributed findings of both namespaces", code, got)
	}
	code, body = serveOrg(t, target, "acme", orgBase+"/runtime")
	if got := sorted(pick(body["items"], "subject.name")); code != http.StatusOK || !reflect.DeepEqual(got, []string{"web", "web-1"}) {
		t.Errorf("acme's runtime: HTTP %d %v, want web and the Pod of its own namespace, not that of the namespace it shares with bravo", code, got)
	}
}

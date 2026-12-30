package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/agentproject"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/agenttoken"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/appmanage"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// projectRig is Organization acme with the Application wp-prod of a sibling
// product, which carries no mark, behind the routes of an agent: Restrict, the
// project gate, the own-Organization confinement and the real install and
// update handlers, on a Git store whose commits the cluster applies.
type projectRig struct {
	t      *testing.T
	sim    *fluxSim
	bus    *audit.Bus
	router chi.Router
	host   string
	// between, when set, runs after the gate's checks and before the install or
	// the update handler.
	between func()
}

func newProjectRig(t *testing.T) *projectRig {
	t.Helper()
	h, client, sim, _ := intentFixture(t, false)
	// The Blueprint in the cluster: an agent may set its domain and, a number,
	// its replicas, and nothing else.
	bps := client.Resource(blueprintCRGVR())
	bp, err := bps.Get(context.Background(), "bp-wordpress", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedMap(bp.Object, map[string]any{"type": "object", "properties": map[string]any{
		"domain": map[string]any{"type": "string", agentproject.SettableKey: true}, "replicas": map[string]any{"type": "integer"}}}, "spec", "configSchema")
	_ = unstructured.SetNestedField(bp.Object, true, "spec", "multiInstance", "enabled")
	for field, v := range map[string]any{agentproject.InstallableField: true, "visibility": "listed", "version": "1.2.3"} {
		_ = unstructured.SetNestedField(bp.Object, v, "spec", field)
	}
	if _, err := bps.Update(context.Background(), bp, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CATALYST_SELF_DEPLOYMENT_ID", "dep-intent")
	reg, err := newTestTenantIndex(t.TempDir())
	for host, org := range map[string]string{"console.acme.example.test": "acme", "console.globex.example.test": "globex"} {
		if err == nil {
			err = seedIndex(reg, store.TenantRegistration{Host: host, TenantID: org + "-uuid", TenantKind: store.TenantKindOrg, OrganizationNamespace: org})
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	h.SetTenantIndex(reg)
	rig := &projectRig{t: t, sim: sim, bus: audit.NewBus(audit.BusConfig{Publisher: keptEvents{}}), host: "console.acme.example.test"}
	own := func(w http.ResponseWriter, r *http.Request) (string, string, bool) {
		tenant, ok := h.ResolveOrganization(w, r)
		return tenant.OrganizationNamespace, h.SelfDeploymentID(r), ok
	}
	gate := agentproject.New(func(ctx context.Context, org string) (intent.Deps, error) {
		d, err := sim.deps(ctx, org)
		d.Cache = simLister{sim}
		return d, err
	}, own, rig.bus, h.SelfDeploymentID, nil)
	r := chi.NewRouter()
	r.Use(agenttoken.Restrict)
	r.Post("/api/v1/org/applications", gate.Create(func(w http.ResponseWriter, r *http.Request) {
		if rig.between != nil {
			rig.between()
		}
		h.HandleOrgApplicationInstall(w, r)
	}))
	appmanage.RegisterOrgRoutes(r, own, appmanage.Routes{
		Get: h.HandleApplicationGet, Status: h.HandleApplicationStatus, Delete: h.HandleApplicationDelete,
		Update: gate.Update(func(w http.ResponseWriter, r *http.Request) {
			if rig.between != nil {
				rig.between()
			}
			h.HandleApplicationUpdate(w, r)
		}),
		UpgradePreview: h.HandleApplicationUpgradePreview, TopologyPreview: h.HandleApplicationTopologyPreview,
	})
	rig.router = r
	if _, err := sim.deps(context.Background(), "acme"); err != nil { // adoption gives wp-prod its file
		t.Fatal(err)
	}
	return rig
}

// simLister is the cache of a fluxSim that also lists, as catalyst-api's does.
// fluxSim's own List is that of its Git store.
type simLister struct{ sim *fluxSim }

func (c simLister) Get(cluster, kind, namespace, name string) *unstructured.Unstructured {
	return c.sim.Get(cluster, kind, namespace, name)
}

func (c simLister) Watch(cluster, kind string) (<-chan intent.CacheEvent, func()) {
	return c.sim.Watch(cluster, kind)
}

func (simLister) Regions(string) []string { return nil }

func (c simLister) List(_, kind, namespace string) ([]*unstructured.Unstructured, error) {
	gvr := map[string]schema.GroupVersionResource{"application": ApplicationGVR(), "helmrelease": helmReleaseGVR, "blueprint": blueprintCRGVR()}[kind]
	list, err := c.sim.cluster().Resource(gvr).Namespace(namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]*unstructured.Unstructured, len(list.Items))
	for i := range list.Items {
		out[i] = &list.Items[i]
	}
	return out, nil
}

// keptEvents is an audit stream that takes every event.
type keptEvents struct{}

func (keptEvents) Publish(context.Context, audit.Event) error { return nil }

// agentOf are the claims of an agent of Organization org that acts for an
// admin, limited to project.
func agentOf(org, project string) *auth.Claims {
	return &auth.Claims{
		Sub: "agent:" + org + "/agenity", Typ: "agent", Tier: "developer", Org: org, Agent: "agenity", Audience: []string{agenttoken.AudienceAPI},
		ActingPerson: &auth.ActingPerson{Email: "ana@" + org + ".example", Tier: "admin"}, Project: auth.ProjectLimit{Set: true, Name: project},
	}
}

func (p *projectRig) call(claims *auth.Claims, method, path, body string, headers ...string) (int, map[string]any) {
	p.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Tenant-Host", p.host)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	p.router.ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims)))
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// installBody is the body the tool create_application sends, with extra
// members before the closing brace.
func installBody(name, extra string) string {
	return `{"blueprintRef":{"name":"bp-wordpress","version":"1.2.3"},"name":"` + name + `","environmentRef":"acme-prod",` +
		`"placement":{"mode":"singleton","regions":["hz-fsn-rtz-prod"]},"parameters":{"domain":"new.acme.com","replicas":1}` + extra + `}`
}

const orgApps = "/api/v1/org/applications"

// TestAgentOfAProjectCreatesAndChangesItsApplication: the Application a
// limited agent creates carries the project's mark in Git and in the cluster;
// the agent then changes its parameters and its version, the mark stays, and
// the audit trail names the person, the agent, the project and the
// Application before and after each change.
func TestAgentOfAProjectCreatesAndChangesItsApplication(t *testing.T) {
	rig := newProjectRig(t)
	shop := agentOf("acme", "shop")
	if code, out := rig.call(shop, http.MethodPost, orgApps, installBody("web", "")); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	live, err := rig.sim.cluster().Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), "web", metav1.GetOptions{})
	if err != nil || agentproject.Of(live) != "shop" || agentproject.Of(rig.sim.fileOf(t, "acme", "web")) != "shop" {
		t.Fatalf("the mark is %q live, %v; want shop, in Git too", agentproject.Of(live), err)
	}
	if code, out := rig.call(shop, http.MethodPut, orgApps+"/web", `{"parameters":{"domain":"shop.acme.com","replicas":3}}`); code != http.StatusOK {
		t.Fatalf("change the parameters: %d %v", code, out)
	}
	file := rig.sim.fileOf(t, "acme", "web")
	params, _, _ := unstructured.NestedMap(file.Object, "spec", "parameters")
	if params["domain"] != "shop.acme.com" || params["replicas"] != int64(3) || agentproject.Of(file) != "shop" {
		t.Fatalf("after the change: parameters %v, project %q", params, agentproject.Of(file))
	}
	events := rig.bus.List("", nil, 0)
	if len(events) != 4 {
		t.Fatalf("%d audit events, want an intent and a result for each of two changes: %+v", len(events), events)
	}
	for i, want := range []string{"update", "update", "create", "create"} { // the newest first
		ev := events[i]
		for _, part := range []string{want + " organization=acme", `application="web"`, "project=shop", "agent=agenity", "acting_person=ana@acme.example"} {
			if !strings.Contains(ev.Detail, part) {
				t.Errorf("event %d %q lacks %q", i, ev.Detail, part)
			}
		}
		if ev.AuditType != "operation-"+agentproject.Operation || ev.Actor != "agent:acme/agenity" || ev.SovereignID != "dep-intent" {
			t.Errorf("event %d: %+v", i, ev)
		}
	}
}

// TestAgentOfAProjectNeverTouchesASibling: a change of an Application without
// the mark or with another project's, and an install under the name of one
// that stands, are refused; the file, the live object and the history of the
// repository stay as they were.
func TestAgentOfAProjectNeverTouchesASibling(t *testing.T) {
	rig := newProjectRig(t)
	if code, out := rig.call(agentOf("acme", "wiki"), http.MethodPost, orgApps, installBody("wiki-web", "")); code != http.StatusCreated {
		t.Fatalf("the sibling project's Application: %d %v", code, out)
	}
	shop := agentOf("acme", "shop")
	state := func() []any {
		var out []any
		for _, name := range []string{"wp-prod", "wiki-web"} {
			live, err := rig.sim.cluster().Resource(ApplicationGVR()).Namespace("acme").Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, live.Object, rig.sim.fileOf(t, "acme", name).Object)
		}
		return append(out, len(rig.sim.Commits()))
	}
	before := state()
	const change = `{"parameters":{"domain":"taken.acme.com"}}`
	for _, c := range []struct {
		name, method, path, body string
		status                   int
		code                     string
	}{
		{"an Application without a mark", http.MethodPut, orgApps + "/wp-prod", change, 403, "outside-project"},
		{"another project's Application", http.MethodPut, orgApps + "/wiki-web", change, 403, "outside-project"},
		{"another project's version", http.MethodPut, orgApps + "/wiki-web", `{"version":"1.2.3"}`, 403, "outside-project"},
		{"with ?force=true", http.MethodPut, orgApps + "/wiki-web?force=true&namespace=acme", change, 403, "outside-project"},
		{"an install under a sibling's name", http.MethodPost, orgApps, installBody("wiki-web", ""), 409, "application-exists"},
		{"an install under an unmarked one's name", http.MethodPost, orgApps, installBody("wp-prod", ""), 409, "application-exists"},
		{"an install under the name of a sibling's release", http.MethodPost, orgApps, installBody("wiki-web-rtz-a", ""), 403, "name-refused"},
		{"an install under the name of a sibling's database", http.MethodPost, orgApps, installBody("wiki-web-db", ""), 403, "name-refused"},
		{"an install that renames what it renders", http.MethodPost, orgApps, strings.Replace(installBody("web", ""), `"replicas":1`, `"fullnameOverride":"wiki-web"`, 1), 403, "parameter-refused"},
		{"a delete of its own kind of path", http.MethodDelete, orgApps + "/wiki-web", "", 403, "agent-token-forbidden"},
		{"an Application that does not exist", http.MethodPut, orgApps + "/nothing", change, 404, "application-not-found"},
	} {
		code, out := rig.call(shop, c.method, c.path, c.body)
		if code != c.status || out["error"] != c.code {
			t.Errorf("%s: %d %v, want %d %s", c.name, code, out, c.status, c.code)
		}
	}
	if after := state(); !reflect.DeepEqual(before, after) {
		t.Errorf("a refused request changed something:\nbefore %v\nafter  %v", before, after)
	}
}

// TestAgentCannotForgeTheMark: no field of a create or an update body sets a
// label, so an agent neither names its Application into another project nor a
// sibling's into its own.
func TestAgentCannotForgeTheMark(t *testing.T) {
	rig := newProjectRig(t)
	shop := agentOf("acme", "shop")
	if code, out := rig.call(shop, http.MethodPost, orgApps, installBody("web", "")); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	commits := len(rig.sim.Commits())
	mark := `"labels":{"` + agentproject.Label + `":"wiki"}`
	for _, extra := range []string{`,` + mark, `,"metadata":{` + mark + `}`, `,"project":"wiki"`} {
		if code, out := rig.call(shop, http.MethodPost, orgApps, installBody("web2", extra)); code != http.StatusBadRequest || out["error"] != "invalid-body" {
			t.Errorf("create with %s: %d %v, want 400 invalid-body", extra, code, out)
		}
	}
	for _, body := range []string{`{"version":"1.2.3",` + mark + `}`, `{"version":"1.2.3","metadata":{` + mark + `}}`, `{"displayName":"x"}`, `{"placement":{"mode":"singleton","regions":[]}}`, `{}`, `{"parameters":null}`, `[]`, `{"version":"1.2.3"}{"version":"1.2.3"}`} {
		if code, out := rig.call(shop, http.MethodPut, orgApps+"/web", body); code != http.StatusBadRequest || out["error"] != "invalid-body" {
			t.Errorf("update with %s: %d %v, want 400 invalid-body", body, code, out)
		}
	}
	if code, out := rig.call(shop, http.MethodPut, orgApps+"/web", `{"parameters":{"domain":"a.acme.com"}}`); code != http.StatusOK {
		t.Errorf("the change without a mark: %d %v", code, out)
	}
	if got := agentproject.Of(rig.sim.fileOf(t, "acme", "web")); got != "shop" || len(rig.sim.Commits()) != commits+1 {
		t.Errorf("project %q after %d commits, want shop after one", got, len(rig.sim.Commits())-commits)
	}
}

// TestAgentOfAProjectInAnotherOrganization: the same project name in another
// Organization is another project: the host of a sibling Organization is
// refused, and the agent's own Organization does not hold the Application.
func TestAgentOfAProjectInAnotherOrganization(t *testing.T) {
	rig := newProjectRig(t)
	if code, out := rig.call(agentOf("acme", "shop"), http.MethodPost, orgApps, installBody("web", "")); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	commits := len(rig.sim.Commits())
	globex := agentOf("globex", "shop")
	const change = `{"parameters":{"domain":"taken.acme.com"}}`
	if code, out := rig.call(globex, http.MethodPut, orgApps+"/web", change); code != http.StatusForbidden {
		t.Errorf("by the host of acme: %d %v, want 403", code, out)
	}
	if code, out := rig.call(globex, http.MethodPost, orgApps, installBody("web2", "")); code != http.StatusForbidden {
		t.Errorf("an install by the host of acme: %d %v, want 403", code, out)
	}
	rig.host = "console.globex.example.test"
	if code, out := rig.call(globex, http.MethodPut, orgApps+"/web?namespace=acme", change); code != http.StatusNotFound {
		t.Errorf("by its own host with ?namespace=acme: %d %v, want 404", code, out)
	}
	if n := len(rig.sim.Commits()); n != commits {
		t.Errorf("%d commits, want none", n-commits)
	}
}

// TestAgentChangeLandsOnTheFileThatCarriedTheMark: the change is conditional
// on the very file whose mark was read: a caller's If-Match of another
// revision is a conflict, and a person who takes the Application out of the
// project ends the agent's right at once.
func TestAgentChangeLandsOnTheFileThatCarriedTheMark(t *testing.T) {
	rig := newProjectRig(t)
	shop := agentOf("acme", "shop")
	if code, out := rig.call(shop, http.MethodPost, orgApps, installBody("web", "")); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	repo, path := intent.TenantRepo("acme"), intent.ApplicationPath("web")
	content, blob, err := rig.sim.Read(context.Background(), gitwrite.OrgIntent("acme"), repo, path)
	if err != nil {
		t.Fatal(err)
	}
	const change = `{"parameters":{"domain":"b.acme.com"}}`
	code, out := rig.call(shop, http.MethodPut, orgApps+"/web", change, "If-Match", `"0000000000000000000000000000000000000000"`)
	if code != http.StatusConflict || out["currentRevision"] != blob {
		t.Errorf("a stale If-Match: %d %v, want 409 with %s", code, out, blob)
	}
	if code, out := rig.call(shop, http.MethodPut, orgApps+"/web", change, "If-Match", `"`+blob+`"`); code != http.StatusOK {
		t.Errorf("the current If-Match: %d %v", code, out)
	}
	// The mark leaves the file in Git; the cluster still shows the old one.
	moved := []byte(strings.Replace(string(content), agentproject.Label+": shop", agentproject.Label+": wiki", 1))
	rig.between = func() { rig.sim.Put(repo, path, moved) }
	commits := len(rig.sim.Commits())
	if code, out := rig.call(shop, http.MethodPut, orgApps+"/web", change); code != http.StatusConflict || out["error"] != "conflict" {
		t.Errorf("the file leaves the project after the check: %d %v, want 409 conflict", code, out)
	}
	if now, _, err := rig.sim.Read(context.Background(), gitwrite.OrgIntent("acme"), repo, path); err != nil || string(now) != string(moved) || len(rig.sim.Commits()) != commits {
		t.Errorf("the file that left the project was changed: %v\n%s", err, now)
	}
	rig.between = nil
	if code, out := rig.call(shop, http.MethodPut, orgApps+"/web", change); code != http.StatusForbidden || out["error"] != "outside-project" {
		t.Errorf("after the file left the project: %d %v, want 403 outside-project", code, out)
	}
}

// TestSessionsWithoutALimitStayAsTheyWere: a person's update of an unmarked
// Application and an unlimited agent's install pass the gate unchanged, and
// neither sets a mark.
func TestSessionsWithoutALimitStayAsTheyWere(t *testing.T) {
	rig := newProjectRig(t)
	person := &auth.Claims{Tier: orgScopedTier, Org: "acme", Sub: "ana"}
	if code, out := rig.call(person, http.MethodPut, orgApps+"/wp-prod", `{"displayName":"Shop"}`); code != http.StatusOK {
		t.Errorf("a person's update: %d %v", code, out)
	}
	agent := agentOf("acme", "")
	agent.Project = auth.ProjectLimit{}
	if code, out := rig.call(agent, http.MethodPost, orgApps, installBody("free", "")); code != http.StatusCreated {
		t.Errorf("an unlimited agent's install: %d %v", code, out)
	}
	if code, out := rig.call(agent, http.MethodPut, orgApps+"/free", `{"version":"1.2.3"}`); code != http.StatusForbidden || out["error"] != "agent-token-forbidden" {
		t.Errorf("an unlimited agent's update: %d %v, want 403", code, out)
	}
	if _, set := rig.sim.fileOf(t, "acme", "free").GetLabels()[agentproject.Label]; set || len(rig.bus.List("", nil, 0)) != 0 {
		t.Errorf("a mark or an audit event of the gate without a limit")
	}
}

// TestAgentInstallsNoPlatformComponent: the whole way of an install refuses a
// Blueprint that the platform keeps for a sovereign-admin, and one that does not
// say an agent may install it; the repository stays as it was.
func TestAgentInstallsNoPlatformComponent(t *testing.T) {
	for field, v := range map[string]any{"class": "platform-component", "visibility": "unlisted", "lifecycle": "deprecated", agentproject.InstallableField: false} {
		rig := newProjectRig(t)
		bps := rig.sim.cluster().Resource(blueprintCRGVR())
		bp, err := bps.Get(context.Background(), "bp-wordpress", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_ = unstructured.SetNestedField(bp.Object, v, "spec", field)
		if _, err := bps.Update(context.Background(), bp, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		before := len(rig.sim.Commits())
		if code, out := rig.call(agentOf("acme", "shop"), http.MethodPost, orgApps, installBody("web", "")); code != http.StatusForbidden || out["error"] != "blueprint-refused" || len(rig.sim.Commits()) != before {
			t.Errorf("%s=%v: %d %v, %d new commits; want 403 blueprint-refused and none", field, v, code, out, len(rig.sim.Commits())-before)
		}
	}
}

// TestTwoInstallsAtOneMoment: while an agent's install is between its checks
// and its commit, another agent's install of a name that would clash waits, and
// is then refused; a person's install, which has no check of names, commits
// after it.
func TestTwoInstallsAtOneMoment(t *testing.T) {
	const moment = 300 * time.Millisecond
	person := agentOf("acme", "shop")
	person.Project = auth.ProjectLimit{}
	for name, c := range map[string]struct {
		claims *auth.Claims
		status int
	}{
		"another project's agent":  {agentOf("acme", "wiki"), http.StatusForbidden},
		"an install with no limit": {person, http.StatusCreated},
	} {
		rig := newProjectRig(t)
		type answer struct {
			code int
			out  map[string]any
		}
		second := make(chan answer, 1)
		var once sync.Once
		rig.between = func() {
			once.Do(func() {
				before := len(rig.sim.Commits())
				go func() {
					code, out := rig.call(c.claims, http.MethodPost, orgApps, installBody("crm-rtz-a", ""))
					second <- answer{code, out}
				}()
				time.Sleep(moment)
				if n := len(rig.sim.Commits()) - before; n != 0 || len(second) != 0 {
					t.Errorf("%s: it did not wait: %d commits", name, n)
				}
			})
		}
		if code, out := rig.call(agentOf("acme", "shop"), http.MethodPost, orgApps, installBody("crm", "")); code != http.StatusCreated {
			t.Errorf("%s: the first install: %d %v", name, code, out)
		}
		if got := <-second; got.code != c.status || c.status == http.StatusForbidden && got.out["error"] != "name-refused" {
			t.Errorf("%s: the second install: %d %v, want %d", name, got.code, got.out, c.status)
		}
	}
}

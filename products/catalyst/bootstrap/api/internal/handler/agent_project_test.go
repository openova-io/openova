package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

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
	// roster holds the Organizations, by which Restrict reads the role of the
	// person an agent acts for.
	roster *dynamicfake.FakeDynamicClient
	// catalog is what the update handler reads a Blueprint's requires from.
	catalog *fakeCatalogClient
	// between, when set, runs after the gate's checks and before the install, the
	// update or the delete handler.
	between func()
}

func newProjectRig(t *testing.T) *projectRig {
	t.Helper()
	h, client, sim, _ := intentFixture(t, false)
	h.SetApplicationIntent(agentproject.HoldFile(sim.deps)) // as in cmd/api
	// The Blueprint in the cluster: an agent may set its domain, which is
	// marked, and its replicas, and nothing else.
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
	// The one an agent may remove what it installed of.
	stage := refTestBlueprint(stageBlueprint)
	for field, v := range map[string]any{agentproject.InstallableField: true, agentproject.RemovableField: true, "visibility": "listed", "version": "1.2.3", "multiInstance": map[string]any{"enabled": true}, "configSchema": stageSchema()} {
		_ = unstructured.SetNestedField(stage.Object, v, "spec", field)
	}
	if _, err := bps.Create(context.Background(), stage, metav1.CreateOptions{}); err != nil {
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
	servedStage := sampleWordpressBlueprint()
	servedStage.Name = stageBlueprint
	servedStage.Raw["spec"].(map[string]interface{})["configSchema"] = stageSchema()
	served := newFakeCatalog(sampleWordpressBlueprint(), servedStage)
	h.SetCatalogClient(served)
	rig := &projectRig{t: t, roster: dynamicfake.NewSimpleDynamicClient(k8sruntime.NewScheme()), sim: sim, catalog: served, bus: audit.NewBus(audit.BusConfig{Publisher: keptEvents{}}), host: "console.acme.example.test"}
	own := func(w http.ResponseWriter, r *http.Request) (string, string, bool) {
		tenant, ok := h.ResolveOrganization(w, r)
		return tenant.OrganizationNamespace, h.SelfDeploymentID(r), ok
	}
	gate := agentproject.New(func(ctx context.Context, org string) (intent.Deps, error) {
		d, err := sim.deps(ctx, org)
		d.Cache = simLister{sim}
		return d, err
	}, own, func(r *http.Request, blueprint, version string) (map[string]any, error) {
		bp, err := served.GetVersion(r.Context(), blueprint, version, "")
		if err != nil {
			return nil, err
		}
		return bp.Raw, nil
	}, func() (string, error) { return "registry.example.test", nil }, rig.bus, h.SelfDeploymentID, nil)
	r := chi.NewRouter()
	rig.setRole("acme", "ana@acme.example", "admin")
	rig.setRole("globex", "ana@globex.example", "admin")
	r.Use(agenttoken.Restrict(func() (dynamic.Interface, error) { return rig.roster, nil }, rig.bus, h.SelfDeploymentID, nil))
	r.Post("/api/v1/org/applications", gate.Create(func(w http.ResponseWriter, r *http.Request) {
		if rig.between != nil {
			rig.between()
		}
		h.HandleOrgApplicationInstall(w, r)
	}))
	appmanage.RegisterOrgRoutes(r, own, appmanage.Routes{
		Get: h.HandleApplicationGet, Status: h.HandleApplicationStatus,
		Delete: gate.Remove(func(w http.ResponseWriter, r *http.Request) {
			if rig.between != nil {
				rig.between()
			}
			h.HandleApplicationDelete(w, r)
		}),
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

// setRole makes person the one person of Organization org, with role; "" takes
// the person out.
func (p *projectRig) setRole(org, person, role string) {
	p.t.Helper()
	owners := []any{}
	if role != "" {
		owners = append(owners, map[string]any{"email": person, "role": role})
	}
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "orgs.openova.io/v1", "kind": "Organization",
		"metadata": map[string]any{"name": org}, "spec": map[string]any{"owners": owners}}}
	orgs := p.roster.Resource(organizationGVR())
	_, err := orgs.Update(context.Background(), obj, metav1.UpdateOptions{})
	if apierrors.IsNotFound(err) {
		_, err = orgs.Create(context.Background(), obj, metav1.CreateOptions{})
	}
	if err != nil {
		p.t.Fatal(err)
	}
}

// stageSchema is what an agent may set of a staging.
func stageSchema() map[string]any {
	return map[string]any{"type": "object", "required": []any{"image"}, "additionalProperties": false, "properties": map[string]any{
		"image": map[string]any{"type": "string", agentproject.SettableKey: true}, "port": map[string]any{"type": "integer", agentproject.SettableKey: true}}}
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
		TokenID: "jti-1", Environment: org + "-prod",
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
		if want := (audit.Agent{Name: "agent:acme/agenity", ActingPerson: "ana@acme.example", TokenID: "jti-1", Environment: "acme-prod"}); ev.Agent != want {
			t.Errorf("event %d names the agent %+v, want %+v", i, ev.Agent, want)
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
		{"a removal of another project's", http.MethodDelete, orgApps + "/wiki-web", "", 403, "outside-project"},
		{"a removal of an Application without a mark", http.MethodDelete, orgApps + "/wp-prod?force=true", "", 403, "outside-project"},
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
	if _, set := rig.sim.fileOf(t, "acme", "free").GetLabels()[agentproject.Label]; set {
		t.Errorf("a mark without a limit")
	}
	events := rig.bus.List("", nil, 0)
	if len(events) != 2 || events[0].AuditType != "operation-"+agenttoken.Operation || events[0].TokenID != "jti-1" || events[1].TokenID != "jti-1" || events[1].ActingPerson != "ana@acme.example" {
		t.Errorf("audit events %+v; want an intent and a result of the unlimited agent's install, and none of the person's", events)
	}
}

// TestAgentFollowsItsPersonsRole: one token, whose person is an admin when it is
// issued: from the first request after the role is lowered the agent changes
// nothing and still reads; from the first after the person has left the
// Organization it does not read either; the role given back opens both again.
func TestAgentFollowsItsPersonsRole(t *testing.T) {
	rig := newProjectRig(t)
	shop := agentOf("acme", "shop")
	unlimited := agentOf("acme", "")
	unlimited.Project = auth.ProjectLimit{}
	if code, out := rig.call(shop, http.MethodPost, orgApps, installBody("web", "")); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	const change = `{"parameters":{"domain":"b.acme.com"}}`
	commits := len(rig.sim.Commits())
	for _, c := range []struct {
		role string
		read int
	}{{"viewer", http.StatusOK}, {"developer", http.StatusOK}, {"", http.StatusForbidden}} {
		rig.setRole("acme", "ana@acme.example", c.role)
		for _, call := range []struct {
			claims             *auth.Claims
			method, path, body string
		}{
			{shop, http.MethodPut, orgApps + "/web", change},
			{shop, http.MethodPost, orgApps, installBody("web2", "")},
			{unlimited, http.MethodPost, orgApps, installBody("web3", "")},
		} {
			if code, out := rig.call(call.claims, call.method, call.path, call.body); code != http.StatusForbidden || out["error"] != "acting-person-not-admin" {
				t.Errorf("role %q: %s %s: %d %v, want 403 acting-person-not-admin", c.role, call.method, call.path, code, out)
			}
		}
		if code, out := rig.call(shop, http.MethodGet, orgApps+"/web", ""); code != c.read {
			t.Errorf("role %q: a read: %d %v, want %d", c.role, code, out, c.read)
		}
	}
	if n := len(rig.sim.Commits()); n != commits {
		t.Errorf("%d commits after the role was lowered, want none", n-commits)
	}
	rig.setRole("acme", "ana@acme.example", "owner")
	if code, out := rig.call(shop, http.MethodPut, orgApps+"/web", change); code != http.StatusOK {
		t.Errorf("the role is back: %d %v", code, out)
	}
}

// TestAgentStaysInItsEnvironment: an agent of the same project whose token names
// another Environment neither changes or removes an Application nor installs into this one,
// limited to a project or not; a token that names none changes nothing; an
// install that names none goes to the token's.
func TestAgentStaysInItsEnvironment(t *testing.T) {
	rig := newProjectRig(t)
	shop := agentOf("acme", "shop")
	if code, out := rig.call(shop, http.MethodPost, orgApps, installBody("web", "")); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	rig.install(shop, stageBody("web-stage", ""))
	commits := len(rig.sim.Commits())
	const change = `{"parameters":{"domain":"b.acme.com"}}`
	for _, environment := range []string{"acme-dev", ""} {
		limited, unlimited := agentOf("acme", "shop"), agentOf("acme", "")
		unlimited.Project = auth.ProjectLimit{}
		limited.Environment, unlimited.Environment = environment, environment
		for name, call := range map[string]struct {
			claims             *auth.Claims
			method, path, body string
		}{
			"a change":                      {limited, http.MethodPut, orgApps + "/web", change},
			"a removal":                     {limited, http.MethodDelete, orgApps + "/web-stage", ""},
			"an install":                    {limited, http.MethodPost, orgApps, installBody("web2", "")},
			"an unlimited install":          {unlimited, http.MethodPost, orgApps, installBody("web3", "")},
			"an unlimited one, other case":  {unlimited, http.MethodPost, orgApps, strings.Replace(installBody("web3", ""), "environmentRef", "ENVIRONMENTREF", 1)},
			"an unlimited one, named twice": {unlimited, http.MethodPost, orgApps, installBody("web3", `,"EnvironmentRef":"`+environment+`"`)},
		} {
			if code, out := rig.call(call.claims, call.method, call.path, call.body); code != http.StatusForbidden || out["error"] != "outside-environment" {
				t.Errorf("token of %q, %s: %d %v, want 403 outside-environment", environment, name, code, out)
			}
		}
	}
	// Neither the token nor the body names one: the route's own default is not taken.
	unnamed := strings.Replace(installBody("web3", ""), `"environmentRef":"acme-prod",`, "", 1)
	for _, project := range []string{"shop", ""} {
		claims := agentOf("acme", project)
		claims.Project.Set, claims.Environment = project != "", ""
		if code, out := rig.call(claims, http.MethodPost, orgApps, unnamed); code != http.StatusForbidden || out["error"] != "outside-environment" {
			t.Errorf("project %q, no Environment anywhere: %d %v, want 403 outside-environment", project, code, out)
		}
	}
	if n := len(rig.sim.Commits()); n != commits {
		t.Errorf("%d commits of agents of another Environment, want none", n-commits)
	}
	free := agentOf("acme", "")
	free.Project = auth.ProjectLimit{}
	for name, claims := range map[string]*auth.Claims{"web4": shop, "web5": free} {
		if code, out := rig.call(claims, http.MethodPost, orgApps, strings.Replace(installBody(name, ""), `"environmentRef":"acme-prod",`, "", 1)); code != http.StatusCreated {
			t.Errorf("an install that names no Environment: %d %v", code, out)
			continue
		}
		if got, _, _ := unstructured.NestedString(rig.sim.fileOf(t, "acme", name).Object, "spec", "environmentRef"); got != "acme-prod" {
			t.Errorf("%s is in %q, want acme-prod", name, got)
		}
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

// TestAgentInstallsTheProvenVersionOnly: the Blueprint in the cluster carries the
// mark at one version and the catalog serves another one too: the whole way of
// an install and of a change refuses the other one, and Git stays as it was.
func TestAgentInstallsTheProvenVersionOnly(t *testing.T) {
	rig := newProjectRig(t)
	shop := agentOf("acme", "shop")
	if code, out := rig.call(shop, http.MethodPost, orgApps, installBody("web", "")); code != http.StatusCreated { // at 1.2.3
		t.Fatalf("create: %d %v", code, out)
	}
	bps := rig.sim.cluster().Resource(blueprintCRGVR())
	bp, err := bps.Get(context.Background(), "bp-wordpress", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(bp.Object, "2.0.0", "spec", "version")
	if _, err := bps.Update(context.Background(), bp, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	before := len(rig.sim.Commits())
	for name, c := range map[string][3]string{
		"an install": {http.MethodPost, orgApps, installBody("web2", "")},
		"a change":   {http.MethodPut, orgApps + "/web", `{"version":"1.2.2"}`},
	} {
		if code, out := rig.call(shop, c[0], c[1], c[2]); code != http.StatusForbidden || out["error"] != "blueprint-refused" || len(rig.sim.Commits()) != before {
			t.Errorf("%s: %d %v, %d new commits; want 403 blueprint-refused and none", name, code, out, len(rig.sim.Commits())-before)
		}
	}
}

// TestNobodyCommitsBetweenAnAgentsCheckAndItsCommit: an agent's install or
// change stands between its checks and its commit; whatever another session
// writes into the Organization's Application files at that moment waits. An
// agent of another project is then checked against what has landed, and a write
// without a check of names lands after it.
func TestNobodyCommitsBetweenAnAgentsCheckAndItsCommit(t *testing.T) {
	const moment = 200 * time.Millisecond
	person := &auth.Claims{Tier: orgScopedTier, Org: "acme", Sub: "ana"}
	free := agentOf("acme", "shop")
	free.Project = auth.ProjectLimit{}
	type request struct {
		claims             *auth.Claims
		method, path, body string
	}
	for agents, first := range map[string]request{
		"an install": {agentOf("acme", "shop"), http.MethodPost, orgApps, installBody("crm", "")},
		"a change":   {agentOf("acme", "shop"), http.MethodPut, orgApps + "/web", `{"parameters":{"domain":"b.acme.com","replicas":2}}`},
	} {
		for others, second := range map[string]request{
			"another project's agent":  {agentOf("acme", "wiki"), http.MethodPost, orgApps, installBody("crm-rtz-a", "")},
			"an install with no limit": {free, http.MethodPost, orgApps, installBody("crm-rtz-a", "")},
			"a person's update":        {person, http.MethodPut, orgApps + "/wp-prod", `{"parameters":{"domain":"crm"}}`},
			"a person's delete":        {person, http.MethodDelete, orgApps + "/wp-prod", ""},
		} {
			rig := newProjectRig(t)
			if code, out := rig.call(first.claims, http.MethodPost, orgApps, installBody("web", "")); code != http.StatusCreated {
				t.Fatalf("create: %d %v", code, out)
			}
			type answer struct {
				code int
				out  map[string]any
			}
			ended := make(chan answer, 1)
			// The second request passes the same hook, so only the first one runs it.
			var fired atomic.Bool
			rig.between = func() {
				if !fired.CompareAndSwap(false, true) {
					return
				}
				before := len(rig.sim.Commits())
				go func() {
					code, out := rig.call(second.claims, second.method, second.path, second.body)
					ended <- answer{code, out}
				}()
				time.Sleep(moment)
				if n := len(rig.sim.Commits()) - before; n != 0 || len(ended) != 0 {
					t.Errorf("%s, %s: it did not wait: %d commits", agents, others, n)
				}
			}
			if code, out := rig.call(first.claims, first.method, first.path, first.body); code >= http.StatusMultipleChoices {
				t.Errorf("%s, %s: the first request: %d %v", agents, others, code, out)
			}
			got := <-ended
			if agents == "an install" && others == "another project's agent" {
				if got.code != http.StatusForbidden || got.out["error"] != "name-refused" {
					t.Errorf("%s, %s: %d %v, want 403 name-refused", agents, others, got.code, got.out)
				}
			} else if got.code >= http.StatusMultipleChoices {
				t.Errorf("%s, %s: the second request: %d %v", agents, others, got.code, got.out)
			}
		}
	}
}

// TestAPersonDoesNotWaitForAnAgentsSync: Flux has not applied an agent's install
// yet, and its request waits for that; a person's change is committed meanwhile.
func TestAPersonDoesNotWaitForAnAgentsSync(t *testing.T) {
	rig := newProjectRig(t)
	person := &auth.Claims{Tier: orgScopedTier, Org: "acme", Sub: "ana"}
	const sync = 3 * time.Second
	rig.sim.off, rig.sim.wait = true, sync
	before := len(rig.sim.Commits())
	agent := make(chan int, 1)
	go func() {
		code, _ := rig.call(agentOf("acme", "shop"), http.MethodPost, orgApps, installBody("crm", ""))
		agent <- code
	}()
	for until := time.Now().Add(10 * time.Second); len(rig.sim.Commits()) == before; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the agent's install never committed")
		}
	}
	landed := time.Now()
	personal := make(chan int, 1)
	go func() {
		code, _ := rig.call(person, http.MethodPut, orgApps+"/wp-prod", `{"parameters":{"domain":"b.acme.com"}}`)
		personal <- code
	}()
	for len(rig.sim.Commits()) == before+1 && len(personal) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if waited := time.Since(landed); waited > sync/2 || len(agent) != 0 {
		t.Errorf("the person's change was committed after %v: it waited for the agent's sync of %v", waited, sync)
	}
	if a, p := <-agent, <-personal; a != http.StatusAccepted || p != http.StatusAccepted {
		t.Errorf("the agent is answered %d and the person %d, want 202 twice: nothing is applied", a, p)
	}
}

// TestAgentMovesNoBindingOfASibling: an update whose Blueprint names a service
// account for its database moves the binding, which is written in the database's
// file too. That entry names the consumer, so when the database is outside the
// agent's project, live or in Git, the name check refuses the whole update and
// nothing is written; inside the project it lands in one commit.
func TestAgentMovesNoBindingOfASibling(t *testing.T) {
	const old = "mounted/data/acme/shared/binding-sql/e3"
	for name, tc := range map[string]struct {
		live, file string // the project the database is marked with, live and in Git
		noFile     bool
		want       int
	}{
		"a database without a mark":                    {"", "", false, http.StatusForbidden},
		"another project's database":                   {"wiki", "wiki", false, http.StatusForbidden},
		"a database that has just left the project":    {"shop", "wiki", false, http.StatusForbidden},
		"a database without a mark and without a file": {"", "", true, http.StatusForbidden},
		"a database of the same project":               {"shop", "shop", false, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			want := tc.want
			rig := newProjectRig(t)
			ctx, cluster := context.Background(), rig.sim.cluster()
			rig.catalog.byKey["bp-wordpress@1.2.3"].Raw["spec"].(map[string]any)["requires"] = []any{map[string]any{
				"capability": "postgres", "contract": "v1", "alias": "sql", "serviceAccount": "vault"}}
			if _, err := cluster.Resource(blueprintCRGVR()).Create(ctx, refTestBlueprint("bp-postgres"), metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			web := makeAppCR("acme", "web", "1.2.3", "single-region", []string{"hz-fsn-rtz-prod"})
			web.SetLabels(map[string]string{agentproject.Label: "shop"})
			_ = unstructured.SetNestedMap(web.Object, map[string]any{"domain": "a.acme.com", "bindings": map[string]any{"sql": map[string]any{
				"capability": "postgres", "contract": "v1", "path": old, "mountPath": "/m"}}}, "spec", "parameters")
			db := makeAppCR("acme", "store", "1.0.0", "single-region", []string{"hz-fsn-rtz-prod"})
			mark := func(project string) {
				db.SetLabels(nil)
				if project != "" {
					db.SetLabels(map[string]string{agentproject.Label: project})
				}
			}
			mark(tc.live)
			_ = unstructured.SetNestedField(db.Object, "bp-postgres", "spec", "blueprintRef", "name")
			_ = unstructured.SetNestedMap(db.Object, map[string]any{"databases": []any{map[string]any{
				"name": "orders", "alias": "sql", "binding": map[string]any{"path": old},
				"consumer": map[string]any{"namespace": "acme", "application": "web"}}}}, "spec", "parameters")
			for _, app := range []*unstructured.Unstructured{web, db} {
				if _, err := cluster.Resource(ApplicationGVR()).Namespace("acme").Create(ctx, app, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			// The database holds what it made, so its names are known to the gate.
			release := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": helmReleaseGVR.GroupVersion().String(), "kind": "HelmRelease",
				"metadata": map[string]any{"name": "store", "namespace": "acme"},
				"status":   map[string]any{"inventory": map[string]any{"entries": []any{map[string]any{"id": "acme_store__Secret", "v": "v1"}}}}}}
			if _, err := cluster.Resource(helmReleaseGVR).Namespace("acme").Create(ctx, release, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			mark(tc.file)
			for _, app := range []*unstructured.Unstructured{web, db} {
				if app == db && tc.noFile {
					continue
				}
				b, err := intent.Serialize(app)
				if err != nil {
					t.Fatal(err)
				}
				rig.sim.Put(intent.TenantRepo("acme"), intent.ApplicationPath(app.GetName()), b)
			}
			before := len(rig.sim.Commits())

			code, out := rig.call(agentOf("acme", "shop"), http.MethodPut, orgApps+"/web", `{"version":"1.2.3"}`)
			commits := len(rig.sim.Commits()) - before
			if want != http.StatusOK {
				if code != want || out["error"] != "name-refused" || !strings.Contains(out["detail"].(string), "Application store outside project shop") || commits != 0 {
					t.Fatalf("%d %v, %d commits; want %d name-refused that names store, and none", code, out, commits, want)
				}
				return
			}
			at, _, _ := unstructured.NestedString(rig.sim.fileOf(t, "acme", "web").Object, "spec", "parameters", "bindings", "sql", "path")
			if code != want || commits != 1 || !strings.HasPrefix(at, "mounted/data/acme/sa/vault/binding-sql/e") {
				t.Fatalf("%d %v, %d commits, web binds %q; want %d and one commit that moves it", code, out, commits, at, want)
			}
		})
	}
}

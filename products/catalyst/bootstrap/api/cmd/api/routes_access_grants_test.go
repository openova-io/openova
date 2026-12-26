package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const (
	grantsFQDN     = "otech.example"
	grantsHost     = "console.otech.example"
	grantsAcme     = "console.acme.otech.example"
	grantsGlobex   = "console.globex.otech.example"
	grantsPath     = "/api/v1/deployments/self/admin/user-access"
	grantOfAViewer = `{"name":"rbac-wired","spec":{"user":{"keycloakSubject":"wired"},"sovereignRef":"otech",` +
		`"applications":[{"app":"wordpress","role":"viewer","namespaces":["acme-dev"]}]}}`
)

// grantsAPI is the real route table of catalyst-api on a Sovereign with the
// Organizations acme and globex; a grant is a commit of the returned writer.
type grantsAPI struct {
	router http.Handler
	git    *fake.Writer
	live   *liveCache
}

func newGrantsAPI(t *testing.T) *grantsAPI {
	t.Helper()
	controlPlaneEnv(t, `[{"cloudRegion":"fsn1"}]`, "hetzner")
	t.Setenv("SOVEREIGN_FQDN", grantsFQDN)
	t.Setenv("CATALYST_SELF_DEPLOYMENT_ID", "")
	t.Setenv("CATALYST_DEPLOYMENTS_DIR", t.TempDir())
	index := handler.NewTenantIndex()
	index.Replace([]store.TenantRegistration{
		{Host: grantsAcme, TenantID: "id-acme", TenantKind: store.TenantKindOrg},
		{Host: grantsGlobex, TenantID: "id-globex", TenantKind: store.TenantKindOrg},
		{Host: grantsHost, TenantID: "id-otech", TenantKind: store.TenantKindOTECH},
	})
	org := func(slug string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "orgs.openova.io/v1", "kind": "Organization",
			"metadata": map[string]any{"name": slug},
			"spec":     map[string]any{"owners": []any{map[string]any{"email": "owner@" + slug + ".example", "role": "owner"}}},
		}}
	}
	a := &grantsAPI{git: fake.New(), live: &liveCache{objs: map[string]*unstructured.Unstructured{}}}
	t.Cleanup(a.git.Close)
	d := goldenDeps()
	d.h = handler.NewWithJobsStore(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	d.h.SetTenantIndex(index)
	d.h.SetSovereignDepsFactory(handler.SovereignDepsWith(dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(), map[schema.GroupVersionResource]string{orgroster.Resource: "OrganizationList"}, org("acme"), org("globex"))))
	d.h.SetAccessIntent(func(context.Context) (intent.Deps, error) {
		return intent.Deps{Git: a.git, Cache: a.live, ClusterID: "c1", FQDN: grantsFQDN, SyncWait: 50 * time.Millisecond}, nil
	})
	a.router = buildRouter(d)
	return a
}

func (a *grantsAPI) call(method, path, host, body string, claims *auth.Claims) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Forwarded-Host", host)
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims)))
	return w
}

// fluxApplies plays Flux: the live grant is the file as Git holds it.
func (a *grantsAPI) fluxApplies(t *testing.T, name string) {
	t.Helper()
	b, _, err := a.git.Read(context.Background(), gitwrite.FleetIntent(grantsFQDN), intent.OfferRepo, intent.AccessPath(grantsFQDN, name))
	u := &unstructured.Unstructured{}
	if err == nil {
		err = yaml.Unmarshal(b, &u.Object)
	}
	if err != nil {
		t.Fatalf("read the grant %s: %v", name, err)
	}
	a.live.mu.Lock()
	defer a.live.mu.Unlock()
	a.live.objs[name] = u
}

func grantsAdmin() *auth.Claims {
	c := &auth.Claims{Email: "admin@otech.example", Tier: "admin"}
	c.RealmAccess.Roles = []string{"catalyst-admin"}
	return c
}

func realmPerson(tier, role string) *auth.Claims {
	c := &auth.Claims{Email: tier + "@example.org", Tier: tier}
	c.RealmAccess.Roles = []string{role}
	return c
}

// grantsPeople may neither read nor change who has access to the Sovereign.
var grantsPeople = []struct {
	name, host string
	claims     func() *auth.Claims
}{
	{"a plain user", grantsHost, func() *auth.Claims { return realmPerson("viewer", "openova-user") }},
	{"a developer", grantsHost, func() *auth.Claims { return realmPerson("developer", "catalyst-developer") }},
	{"an operator", grantsHost, func() *auth.Claims { return realmPerson("operator", "catalyst-operator") }},
	{"the administrator of the Organization acme", grantsAcme, func() *auth.Claims {
		return &auth.Claims{Email: "owner@acme.example", Tier: auth.OrgScopedTier, Org: "acme"}
	}},
	{"the administrator of another Organization", grantsGlobex, func() *auth.Claims {
		return &auth.Claims{Email: "owner@globex.example", Tier: auth.OrgScopedTier, Org: "globex"}
	}},
}

// TestAccessGrantRoutesAskForTheRole: a grant is a Sovereign-wide right, so
// each route that changes one asks for the Sovereign's administrator. Everyone
// else gets 403 and no commit is made; the administrator's change is a commit.
func TestAccessGrantRoutesAskForTheRole(t *testing.T) {
	a := newGrantsAPI(t)
	for _, route := range []struct{ method, path, body string }{
		{http.MethodPost, grantsPath, grantOfAViewer},
		{http.MethodPut, grantsPath + "/rbac-wired", strings.Replace(grantOfAViewer, `"role":"viewer"`, `"role":"editor"`, 1)},
		{http.MethodDelete, grantsPath + "/rbac-wired", ""},
	} {
		t.Run(route.method, func(t *testing.T) {
			for _, p := range grantsPeople {
				before := len(a.git.Commits())
				w := a.call(route.method, route.path, p.host, route.body, p.claims())
				if n := len(a.git.Commits()) - before; w.Code != http.StatusForbidden || n != 0 || !strings.Contains(w.Body.String(), `"error":`) {
					t.Errorf("%s: %d %s with %d commits; want 403 and none", p.name, w.Code, w.Body, n)
				}
			}
			before := len(a.git.Commits())
			w := a.call(route.method, route.path, grantsHost, route.body, grantsAdmin())
			if n := len(a.git.Commits()) - before; w.Code >= 300 || n != 1 {
				t.Fatalf("the Sovereign's administrator: %d %s with %d commits; want success and one", w.Code, w.Body, n)
			}
			if route.method != http.MethodDelete {
				a.fluxApplies(t, "rbac-wired")
			}
		})
	}
}

// TestAccessGrantRoutesRefuseALevelAboveTheCallers: the administrator hands
// out up to his own level; only the owner hands out the owner's.
func TestAccessGrantRoutesRefuseALevelAboveTheCallers(t *testing.T) {
	a := newGrantsAPI(t)
	body := strings.Replace(grantOfAViewer, `{"name":`, `{"tier":"owner","name":`, 1)
	refused := func(method, path string, commits int) {
		t.Helper()
		if w := a.call(method, path, grantsHost, body, grantsAdmin()); w.Code != http.StatusForbidden || len(a.git.Commits()) != commits {
			t.Errorf("%s of an owner by an administrator: %d %s with %d commits; want 403 and %d", method, w.Code, w.Body, len(a.git.Commits()), commits)
		}
	}
	refused(http.MethodPost, grantsPath, 0)
	before := len(a.git.Commits())
	ownerBody := strings.Replace(body, "rbac-wired", "rbac-owned", 1)
	if w := a.call(http.MethodPost, grantsPath, grantsHost, ownerBody, realmPerson("owner", "catalyst-owner")); w.Code >= 300 || len(a.git.Commits()) != before+1 {
		t.Fatalf("an owner by the owner: %d %s with %d commits; want success and one", w.Code, w.Body, len(a.git.Commits())-before)
	}
	a.fluxApplies(t, "rbac-owned")
	body = strings.Replace(ownerBody, `"role":"viewer"`, `"role":"editor"`, 1)
	refused(http.MethodPut, grantsPath+"/rbac-owned", before+1)
}

// TestAccessListsAskForTheRole: the lists of every person's access are the
// administrator's too. He gets past the check (no cluster answers here: 503).
func TestAccessListsAskForTheRole(t *testing.T) {
	a := newGrantsAPI(t)
	for _, path := range []string{
		grantsPath, "/api/v1/sovereign/users", "/api/v1/sovereign/rbac/matrix", "/api/v1/sovereigns/self/rbac/access-matrix",
	} {
		for _, p := range grantsPeople {
			if w := a.call(http.MethodGet, path, p.host, "", p.claims()); w.Code != http.StatusForbidden {
				t.Errorf("GET %s by %s: %d %s; want 403", path, p.name, w.Code, w.Body)
			}
		}
		if w := a.call(http.MethodGet, path, grantsHost, "", grantsAdmin()); w.Code == http.StatusForbidden || w.Code == http.StatusNotFound {
			t.Errorf("GET %s by the Sovereign's administrator: %d %s; want the handler's answer", path, w.Code, w.Body)
		}
	}
}

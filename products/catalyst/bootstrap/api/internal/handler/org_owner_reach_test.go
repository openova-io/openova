package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const betaHost = "console.beta.otech.example"

func betaSession(email string) *auth.Claims {
	return &auth.Claims{Email: email, Tier: orgScopedTier, Org: "beta"}
}

var (
	// workspaceUI is an address under the Organization's own domain, the shape
	// of the agent workspace; platformUI is one of the installation.
	workspaceUI = map[string]interface{}{"name": "ui", "hostnameTemplate": "agenity.{OrgDomain}", "tls": true, "launchDefault": true, "ssoEnabled": true}
	platformUI  = map[string]interface{}{"name": "ui", "hostnameTemplate": "monitoring.{SovereignFQDN}", "tls": true, "launchDefault": true, "ssoEnabled": true}
)

// twoOrgsHandler holds the Organizations acme and beta. Both have an
// Application with the SAME name, agenity; only beta has the Application shop.
func twoOrgsHandler(t *testing.T, ui map[string]interface{}, seed ...runtime.Object) *Handler {
	t.Helper()
	h := membershipHandler(t)
	if err := seedIndex(h.tenants, store.TenantRegistration{
		Host: betaHost, TenantID: "tenant-beta", TenantKind: store.TenantKindOrg, OrganizationNamespace: "org-beta",
	}); err != nil {
		t.Fatal(err)
	}
	h.SetSovereignDepsFactory(orgCRDepsFactory(
		orgWithOwners(orgCR("org-acme", "homes.example", "acme", ""), "owner@acme.example"),
		orgWithOwners(orgCR("org-beta", "homes.example", "beta", ""), "owner@beta.example"),
	))
	if seed == nil {
		seed = []runtime.Object{
			seedApp("uid-beta", "agenity", "org-beta", "agenity"),
			seedApp("uid-acme", "agenity", "org-acme", "agenity"),
			seedApp("uid-beta-shop", "shop", "org-beta", "agenity"),
		}
	}
	seed = append(seed, orgCR("acme", "homes.example", "acme", ""), orgCR("beta", "homes.example", "beta", ""))
	factory, _ := fakeEndpointDynamic(seed...)
	h.SetEndpointPrecheckDeps(EndpointPrecheckDeps{DynamicClient: factory, SovereignFQDN: "otech.example"})
	h.SetCatalogClient(fakeBlueprintInCatalog("agenity", []map[string]interface{}{ui}, false, []string{"singleton"}))
	return h
}

// launch asks for the address of id through the guard, as the browser does.
func launch(h *Handler, id, host string, claims *auth.Claims) *httptest.ResponseRecorder {
	return guarded(h, newTestRouter(h).ServeHTTP, http.MethodGet, "/catalyst/v1/apps/"+id+"/launch-url", host, claims)
}

func launchedURL(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var resp launchURLResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusOK {
		t.Fatalf("got %d %s (%v), want an address", w.Code, w.Body.String(), err)
	}
	return resp.URL
}

// TestOrgOwner_LaunchURL_SameNameInTwoOrganizations: the menu entry asks for
// the application by its name, and two Organizations have one of that name.
// Each person gets the one of the Organization in their session.
func TestOrgOwner_LaunchURL_SameNameInTwoOrganizations(t *testing.T) {
	h := twoOrgsHandler(t, workspaceUI)
	if err := h.orgDeps.UserProvisionStore.Put(store.UserProvisionRecord{
		OrgUserUUID: "u-1", OrganizationID: "tenant-acme", Email: "member@acme.example", State: store.UPSDone,
	}); err != nil {
		t.Fatal(err)
	}
	admin := acmeSession("root@otech.example")
	admin.SovereignTier = "admin"
	for _, c := range []struct {
		name, id, host, want string
		claims               *auth.Claims
	}{
		{"owner of acme", "agenity", acmeHost, "https://agenity.acme.homes.example", acmeSession("owner@acme.example")},
		{"owner of beta", "agenity", betaHost, "https://agenity.beta.homes.example", betaSession("owner@beta.example")},
		{"by the uid", "uid-acme", acmeHost, "https://agenity.acme.homes.example", acmeSession("owner@acme.example")},
		{"by the Blueprint", "bp-agenity", acmeHost, "https://agenity.acme.homes.example", acmeSession("owner@acme.example")},
		{"member of acme", "agenity", acmeHost, "https://agenity.acme.homes.example", acmeSession("member@acme.example")},
		{"sovereign-admin on the host of acme", "agenity", acmeHost, "https://agenity.acme.homes.example", admin},
		{"session of acme on the Sovereign's host", "agenity", sovereignHost, "https://agenity.acme.homes.example", acmeSession("owner@acme.example")},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := launchedURL(t, launch(h, c.id, c.host, c.claims)); !strings.HasPrefix(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// TestOrgOwner_LaunchURL_OtherOrganization: what belongs to beta, and what
// belongs to the installation, answers the owner of acme as something that does
// not exist, in the same words.
func TestOrgOwner_LaunchURL_OtherOrganization(t *testing.T) {
	h := twoOrgsHandler(t, workspaceUI)
	owner := acmeSession("owner@acme.example")
	absent := launch(h, "nothing", acmeHost, owner)
	wantAnswer(t, absent, http.StatusNotFound, "application-not-found")
	for _, id := range []string{"uid-beta", "uid-beta-shop", "shop", "grafana", "bp-grafana"} {
		w := launch(h, id, acmeHost, owner)
		wantAnswer(t, w, http.StatusNotFound, "application-not-found")
		if got, want := strings.ReplaceAll(w.Body.String(), id, "ID"), strings.ReplaceAll(absent.Body.String(), "nothing", "ID"); got != want {
			t.Errorf("%s: %s tells it apart from %s", id, got, want)
		}
	}
	wantAnswer(t, launch(h, "agenity", betaHost, owner), http.StatusForbidden, "org-")
	wantAnswer(t, launch(h, "agenity", acmeHost, acmeSession("stranger@example.com")), http.StatusForbidden, "org-membership-required")
	// A request cannot name the Organization: not in a header, not in the query.
	r := httptest.NewRequest(http.MethodGet, "/catalyst/v1/apps/agenity/launch-url?tenant="+betaHost+"&org=beta", nil)
	r.Header.Set("X-Forwarded-Host", acmeHost)
	r.Header.Set("X-Tenant-Host", betaHost)
	r = r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, owner))
	w := httptest.NewRecorder()
	h.OrgScopeGuard(newTestRouter(h)).ServeHTTP(w, r)
	if got := launchedURL(t, w); !strings.HasPrefix(got, "https://agenity.acme.homes.example") {
		t.Errorf("a named Organization was followed: %q", got)
	}
}

// TestOrgOwner_LaunchURL_InstallationAddress: an application in the
// Organization's namespace whose address is the installation's is not opened.
func TestOrgOwner_LaunchURL_InstallationAddress(t *testing.T) {
	h := twoOrgsHandler(t, platformUI)
	wantAnswer(t, launch(h, "agenity", acmeHost, acmeSession("owner@acme.example")), http.StatusNotFound, "application-not-found")
	if got := launchedURL(t, launch(h, "agenity", sovereignHost, &auth.Claims{Email: "root@otech.example", Tier: "admin"})); !strings.HasPrefix(got, "https://monitoring.otech.example") {
		t.Errorf("sovereign-admin: %q", got)
	}
}

// TestOrgOwner_LaunchURL_ReleaseWithoutApplication: a workspace installed as a
// HelmRelease only is found by the name of its Blueprint, each in its own
// Organization.
func TestOrgOwner_LaunchURL_ReleaseWithoutApplication(t *testing.T) {
	release := func(ns string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
			"metadata": map[string]any{"name": "workspace-" + ns, "namespace": ns},
			"spec":     map[string]any{"chart": map[string]any{"spec": map[string]any{"chart": "bp-agenity"}}},
		}}
	}
	owner := acmeSession("owner@acme.example")
	h := twoOrgsHandler(t, workspaceUI, release("org-beta"), release("org-acme"))
	if got := launchedURL(t, launch(h, "agenity", acmeHost, owner)); !strings.HasPrefix(got, "https://agenity.acme.homes.example") {
		t.Errorf("got %q", got)
	}
	h = twoOrgsHandler(t, workspaceUI, release("org-beta"))
	wantAnswer(t, launch(h, "agenity", acmeHost, owner), http.StatusNotFound, "application-not-found")
}

// TestOrgOwner_LaunchURL_Unreadable: "could not be read" is not "not installed".
func TestOrgOwner_LaunchURL_Unreadable(t *testing.T) {
	h := twoOrgsHandler(t, workspaceUI)
	factory, client := fakeEndpointDynamic()
	client.PrependReactor("list", "applications", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("no answer")
	})
	h.SetEndpointPrecheckDeps(EndpointPrecheckDeps{DynamicClient: factory, SovereignFQDN: "otech.example"})
	wantAnswer(t, launch(h, "agenity", acmeHost, acmeSession("owner@acme.example")), http.StatusServiceUnavailable, "applications-unavailable")
}

// TestOrgOwner_Users: the owner reads the people of his Organization, himself
// among them, and those of no other.
func TestOrgOwner_Users(t *testing.T) {
	h := twoOrgsHandler(t, workspaceUI)
	for _, u := range []store.UserProvisionRecord{
		{OrgUserUUID: "u-1", OrganizationID: "tenant-acme", Email: "member@acme.example", State: store.UPSDone},
		{OrgUserUUID: "u-2", OrganizationID: "tenant-beta", Email: "member@beta.example", State: store.UPSDone},
	} {
		if err := h.orgDeps.UserProvisionStore.Put(u); err != nil {
			t.Fatal(err)
		}
	}
	w := guarded(h, h.HandleListOrgUsers, http.MethodGet, "/api/v1/org/users", acmeHost, acmeSession("owner@acme.example"))
	var got struct {
		Owners []struct{ Email, Role string }
		Items  []orgUserResponse
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
	if len(got.Owners) != 1 || got.Owners[0].Email != "owner@acme.example" || got.Owners[0].Role != "owner" {
		t.Errorf("owners = %+v", got.Owners)
	}
	if len(got.Items) != 1 || got.Items[0].Email != "member@acme.example" {
		t.Errorf("items = %+v", got.Items)
	}
	if strings.Contains(w.Body.String(), "beta") {
		t.Errorf("the answer names somebody of beta: %s", w.Body.String())
	}

	r := httptest.NewRequest(http.MethodGet, "/api/v1/org/users", nil)
	r.Header.Set("X-Forwarded-Host", acmeHost)
	r.Header.Set("X-Tenant-Host", betaHost)
	r = r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, acmeSession("owner@acme.example")))
	other := httptest.NewRecorder()
	h.OrgScopeGuard(http.HandlerFunc(h.HandleListOrgUsers)).ServeHTTP(other, r)
	if other.Code != http.StatusForbidden || strings.Contains(other.Body.String(), "member@") {
		t.Errorf("users of beta: got %d %s", other.Code, other.Body.String())
	}
}

// TestOrgOwner_InstallationRoutesStayClosed: the guard refuses the owner on
// every route of the installation, and every method but a read on the address.
func TestOrgOwner_InstallationRoutesStayClosed(t *testing.T) {
	h := twoOrgsHandler(t, workspaceUI)
	reached := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/deployments/dep-1/admin/user-access"},
		{http.MethodGet, "/api/v1/deployments//admin/user-access"},
		{http.MethodPost, "/api/v1/deployments/dep-1/admin/user-access"},
		{http.MethodGet, "/api/v1/sovereign/users"},
		{http.MethodGet, "/api/v1/sovereign/rbac/matrix"},
		{http.MethodPost, "/catalyst/v1/apps/agenity/endpoints"},
		{http.MethodGet, "/catalyst/v1/apps/agenity/endpoints/x"},
		{http.MethodPost, "/catalyst/v1/apps/agenity/launch-url"},
		{http.MethodDelete, "/catalyst/v1/apps/agenity/launch-url"},
		{http.MethodGet, "/catalyst/v1/apps/agenity/x/launch-url"},
		{http.MethodGet, "/catalyst/v1/apps/agenity/launch-url/"},
		{http.MethodGet, "/catalyst/v1/apps/agenity/launch-url/x"},
		{http.MethodGet, "/x/catalyst/v1/apps/agenity/launch-url"},
		{http.MethodPost, "/catalyst/v1/apps/agenity/openbao-sso-init"},
		{http.MethodGet, "/api/v1/sovereign/settings"},
		{http.MethodPut, "/api/v1/sovereign/settings"},
		{http.MethodGet, "/api/v1/sovereign/parent-domains"},
		{http.MethodGet, "/api/v1/deployments/dep-1"},
		{http.MethodPost, "/api/v1/sovereigns/dep-1/blueprints/publish"},
	} {
		wantAnswer(t, guarded(h, reached, c.method, c.path, acmeHost, acmeSession("owner@acme.example")), http.StatusForbidden, "org-scoped-forbidden")
	}
}

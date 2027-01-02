package handler

// The settings and the endpoint list of an Organization, as its own people
// reach them on its console (ACC-623).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgsettings"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const settingsPath = "/api/v1/org/settings"

func settingsOrg(slug, title, owner string, others ...map[string]any) *unstructured.Unstructured {
	o := orgCR(slug, "homes.example", strings.TrimPrefix(slug, "org-"), "")
	owners := []any{map[string]any{"email": owner, "role": "owner"}}
	for _, p := range others {
		owners = append(owners, p)
	}
	spec := o.Object["spec"].(map[string]any)
	spec["displayName"], spec["kind"], spec["tier"], spec["billingMode"], spec["owners"] = title, "customer", "org", "chargeback", owners
	spec["sovereignRef"] = "otech.example"
	return o
}

// settingsHandler has the two Organizations of twoOrgsHandler, each with a
// record on the installation and its file in Git.
func settingsHandler(t *testing.T) (*Handler, *orgFluxSim) {
	t.Helper()
	h := twoOrgsHandler(t, workspaceUI)
	factory := orgCRDepsFactory(
		settingsOrg("org-acme", "Acme", "owner@acme.example",
			map[string]any{"email": "admin@acme.example", "role": "admin"},
			map[string]any{"email": "viewer@acme.example", "role": "viewer"}),
		settingsOrg("org-beta", "Beta", "owner@beta.example"),
	)
	h.SetSovereignDepsFactory(factory)
	deps, err := factory()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.orgDeps.UserProvisionStore.Put(store.UserProvisionRecord{
		OrgUserUUID: "u-1", OrganizationID: "tenant-acme", Email: "member@acme.example", State: store.UPSDone,
	}); err != nil {
		t.Fatal(err)
	}
	return h, wireOrgFluxSim(t, h, deps.dyn)
}

func settingsCall(h *Handler, method, host, body string, claims *auth.Claims) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, settingsPath, strings.NewReader(body))
	r.Header.Set("X-Forwarded-Host", host)
	r.Header.Set("X-Tenant-Host", host)
	r = r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims))
	route := &orgsettings.Route{Log: h.log, Organization: h.ResolveOrganization, Intent: h.orgIntent,
		Records: func() orgaccess.Records { return OrgAccess(h) }}
	next := route.Get
	if method == http.MethodPut {
		next = route.Put
	}
	w := httptest.NewRecorder()
	h.OrgScopeGuard(http.HandlerFunc(next)).ServeHTTP(w, r)
	return w
}

func readSettings(t *testing.T, w *httptest.ResponseRecorder) orgsettings.Settings {
	t.Helper()
	var s orgsettings.Settings
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || w.Code != http.StatusOK {
		t.Fatalf("got %d %s (%v), want settings", w.Code, w.Body.String(), err)
	}
	return s
}

// TestOrgSettings_OwnerReadsAndChanges: the change is a commit to the file of
// the owner's own Organization, the next read shows it, the other Organization
// and every field not named stay as they were.
func TestOrgSettings_OwnerReadsAndChanges(t *testing.T) {
	h, sim := settingsHandler(t)
	owner := acmeSession("Owner@Acme.example")
	got := readSettings(t, settingsCall(h, http.MethodGet, acmeHost, "", owner))
	want := orgsettings.Settings{Slug: "org-acme", DisplayName: "Acme", DefaultEnvironmentType: "prod", Address: "acme.homes.example",
		Kind: "customer", Tier: "org", Role: "owner", CanEdit: true}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	if w := settingsCall(h, http.MethodPut, acmeHost, `{"displayName":" Acme Trading ","defaultEnvironmentType":"dev"}`, owner); w.Code/100 != 2 {
		t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
	}
	got = readSettings(t, settingsCall(h, http.MethodGet, acmeHost, "", owner))
	if got.DisplayName != "Acme Trading" || got.DefaultEnvironmentType != "dev" {
		t.Errorf("read after the change: %+v", got)
	}
	file := sim.orgFile(t, "org-acme")
	if file == nil || nestedString(file.Object, "spec", "displayName") != "Acme Trading" || nestedString(file.Object, "spec", "tier") != "org" {
		t.Errorf("the file of the Organization: %v", file)
	}
	if owners, _, _ := unstructured.NestedSlice(file.Object, "spec", "owners"); len(owners) != 3 {
		t.Errorf("owners after the change: %v", owners)
	}

	if w := settingsCall(h, http.MethodPut, acmeHost, `{"displayName":"Acme Again"}`, owner); w.Code/100 != 2 {
		t.Fatalf("second PUT: %d %s", w.Code, w.Body.String())
	}
	got = readSettings(t, settingsCall(h, http.MethodGet, acmeHost, "", owner))
	if got.DisplayName != "Acme Again" || got.DefaultEnvironmentType != "dev" {
		t.Errorf("a field left out was changed: %+v", got)
	}
	if beta := readSettings(t, settingsCall(h, http.MethodGet, betaHost, "", betaSession("owner@beta.example"))); beta.DisplayName != "Beta" {
		t.Errorf("the other Organization: %+v", beta)
	}
}

// TestOrgSettings_OnlyAnOwnerChanges: every other person of the Organization
// reads the settings and is refused the change, and nothing is committed. A role
// that reads only is refused by the guard, an administrator by the route.
func TestOrgSettings_OnlyAnOwnerChanges(t *testing.T) {
	h, sim := settingsHandler(t)
	for role, code := range map[string]string{
		"member": "org-admin-required", "admin": "org-owner-required", "viewer": "org-admin-required",
	} {
		t.Run(role, func(t *testing.T) {
			email := role + "@acme.example"
			got := readSettings(t, settingsCall(h, http.MethodGet, acmeHost, "", acmeSession(email)))
			if got.Role != role || got.CanEdit || got.DisplayName != "Acme" {
				t.Errorf("got %+v", got)
			}
			wantAnswer(t, settingsCall(h, http.MethodPut, acmeHost, `{"displayName":"Mine"}`, acmeSession(email)), http.StatusForbidden, code)
		})
	}
	if n := len(sim.Commits()); n != 0 {
		t.Errorf("%d commits after refused changes", n)
	}
}

// TestOrgSettings_OtherOrganization: an owner reads and changes nothing of
// another Organization, and no body names one.
func TestOrgSettings_OtherOrganization(t *testing.T) {
	h, sim := settingsHandler(t)
	owner := acmeSession("owner@acme.example")
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		w := settingsCall(h, method, betaHost, `{"displayName":"Taken"}`, owner)
		wantAnswer(t, w, http.StatusForbidden, "org-")
		if strings.Contains(w.Body.String(), "Beta") {
			t.Errorf("%s names the other Organization: %s", method, w.Body.String())
		}
		wantAnswer(t, settingsCall(h, method, acmeHost, `{"displayName":"Taken"}`, acmeSession("owner@beta.example")), http.StatusForbidden, "org-membership-required")
	}
	wantAnswer(t, settingsCall(h, http.MethodPut, acmeHost, `{"slug":"org-beta","displayName":"Taken"}`, owner), http.StatusBadRequest, "")
	if n := len(sim.Commits()); n != 0 {
		t.Errorf("%d commits after refused changes", n)
	}
}

// TestOrgSettings_RoleWithdrawnInGit: the file in Git decides, not the copy
// the installation still runs.
func TestOrgSettings_RoleWithdrawnInGit(t *testing.T) {
	h, sim := settingsHandler(t)
	owner := acmeSession("owner@acme.example")
	if got := readSettings(t, settingsCall(h, http.MethodGet, acmeHost, "", owner)); !got.CanEdit {
		t.Fatalf("the owner before the withdrawal: %+v", got)
	}
	file := sim.orgFile(t, "org-acme")
	if err := unstructured.SetNestedSlice(file.Object, []any{map[string]any{"email": "owner@acme.example", "role": "viewer"}}, "spec", "owners"); err != nil {
		t.Fatal(err)
	}
	b, err := intent.Serialize(file)
	if err != nil {
		t.Fatal(err)
	}
	sim.Put(intent.OfferRepo, intent.OrganizationPath(orgSimFQDN, "org-acme"), b)

	if got := readSettings(t, settingsCall(h, http.MethodGet, acmeHost, "", owner)); got.Role != "viewer" || got.CanEdit {
		t.Errorf("read after the withdrawal: %+v", got)
	}
	wantAnswer(t, settingsCall(h, http.MethodPut, acmeHost, `{"displayName":"Mine"}`, owner), http.StatusForbidden, "org-owner-required")
	if n := len(sim.Commits()); n != 0 {
		t.Errorf("%d commits after a refused change", n)
	}
	if orgsettings.MayChange(file, &auth.Claims{}) || orgsettings.MayChange(file, nil) {
		t.Error("a session without a person may change it")
	}
}

// TestOrgSettings_NoFileInGit: an Organization that still runs while its file
// is gone, as after its deletion, is read and not changed; the change never
// writes the file again.
func TestOrgSettings_NoFileInGit(t *testing.T) {
	h, sim := settingsHandler(t)
	owner := acmeSession("owner@acme.example")
	d, err := sim.deps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sim.off = true // the deletion is committed and not applied yet
	if _, err := intent.DeleteOrganization(context.Background(), d, "org-acme", intent.Author("root@otech.example"), gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if d.Cache.Get(d.ClusterID, "organization", "", "org-acme") == nil || sim.orgFile(t, "org-acme") != nil {
		t.Fatal("want an Organization that runs without a file")
	}
	before := len(sim.Commits())

	got := readSettings(t, settingsCall(h, http.MethodGet, acmeHost, "", owner))
	if got.DisplayName != "Acme" || got.Role != "owner" || got.CanEdit {
		t.Errorf("got %+v, want the settings without the right to change them", got)
	}
	wantAnswer(t, settingsCall(h, http.MethodPut, acmeHost, `{"displayName":"Acme Again"}`, owner), http.StatusConflict, "org-settings-not-editable")
	wantAnswer(t, settingsCall(h, http.MethodPut, acmeHost, `{"displayName":"Mine"}`, acmeSession("viewer@acme.example")), http.StatusForbidden, "org-admin-required")
	if sim.orgFile(t, "org-acme") != nil || len(sim.Commits()) != before {
		t.Error("a refused change brought the deleted Organization back into Git")
	}
}

// TestOrgSettings_NameWithADollar: a dollar sign alone is a character like
// every other one.
func TestOrgSettings_NameWithADollar(t *testing.T) {
	h, _ := settingsHandler(t)
	owner := acmeSession("owner@acme.example")
	if w := settingsCall(h, http.MethodPut, acmeHost, `{"displayName":"Cash $ Carry (Acme) {1}"}`, owner); w.Code/100 != 2 {
		t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
	}
	if got := readSettings(t, settingsCall(h, http.MethodGet, acmeHost, "", owner)); got.DisplayName != "Cash $ Carry (Acme) {1}" {
		t.Errorf("got %+v", got)
	}
}

func TestOrgSettings_InvalidChange(t *testing.T) {
	h, sim := settingsHandler(t)
	for body, code := range map[string]string{
		`{}`:                    "nothing-to-change",
		`{"displayName":"   "}`: "invalid-display-name",
		`{"displayName":"` + strings.Repeat("a", orgsettings.DisplayNameMax+1) + `"}`: "invalid-display-name",
		`{"displayName":"a\nb"}`:            "invalid-display-name",
		`{"displayName":"Acme $(x)"}`:       "invalid-display-name",
		`{"displayName":"Acme ${x}"}`:       "invalid-display-name",
		`{"displayName":"$$(x"}`:            "invalid-display-name",
		`{"defaultEnvironmentType":"live"}`: "invalid-environment-type",
	} {
		wantAnswer(t, settingsCall(h, http.MethodPut, acmeHost, body, acmeSession("owner@acme.example")), http.StatusBadRequest, code)
	}
	if n := len(sim.Commits()); n != 0 {
		t.Errorf("%d commits after refused changes", n)
	}
}

func endpointList(h *Handler, id, host string, claims *auth.Claims) *httptest.ResponseRecorder {
	return guarded(h, newTestRouter(h).ServeHTTP, http.MethodGet, "/catalyst/v1/apps/"+id+"/endpoints", host, claims)
}

// TestOrgOwner_Endpoints: the Endpoints tab lists the addresses of the
// Organization's own application, answers every other id as absent and leaves
// an address of the installation out.
func TestOrgOwner_Endpoints(t *testing.T) {
	h := twoOrgsHandler(t, workspaceUI)
	list := func(t *testing.T, h *Handler, host string, claims *auth.Claims) []resolvedEndpoint {
		t.Helper()
		w := endpointList(h, "agenity", host, claims)
		var resp listEndpointsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusOK {
			t.Fatalf("got %d %s (%v), want a list", w.Code, w.Body.String(), err)
		}
		return resp.Items
	}
	owner := acmeSession("owner@acme.example")
	for host, claims := range map[string]*auth.Claims{acmeHost: owner, betaHost: betaSession("owner@beta.example")} {
		want := "agenity." + claims.Org + ".homes.example"
		eps := list(t, h, host, claims)
		if len(eps) != 1 || eps[0].Hostname != want || !strings.HasPrefix(eps[0].LaunchURL, "https://"+want) {
			t.Errorf("%s: got %+v, want %s", host, eps, want)
		}
	}
	for _, id := range []string{"uid-beta", "uid-beta-shop", "shop", "nothing"} {
		wantAnswer(t, endpointList(h, id, acmeHost, owner), http.StatusNotFound, "application-not-found")
	}
	wantAnswer(t, endpointList(h, "agenity", betaHost, owner), http.StatusForbidden, "org-")
	if eps := list(t, twoOrgsHandler(t, platformUI), acmeHost, owner); len(eps) != 0 {
		t.Errorf("an address of the installation is listed: %+v", eps)
	}
}

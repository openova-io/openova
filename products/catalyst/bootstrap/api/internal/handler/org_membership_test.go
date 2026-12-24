package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const (
	acmeHost      = "console.acme.otech.example"
	sovereignHost = "console.otech.example"
)

// orgWithOwners lists emails in spec.owners of o.
func orgWithOwners(o *unstructured.Unstructured, emails ...string) *unstructured.Unstructured {
	owners := make([]any, 0, len(emails))
	for _, e := range emails {
		owners = append(owners, map[string]any{"email": e, "role": "owner"})
	}
	if err := unstructured.SetNestedSlice(o.Object, owners, "spec", "owners"); err != nil {
		panic(err)
	}
	return o
}

// rosterDeps is a cluster with one Organization that lists emails.
func rosterDeps(slug string, emails ...string) SovereignDepsFactory {
	return orgCRDepsFactory(orgWithOwners(orgCR(slug, "omani.homes", "", ""), emails...))
}

// membershipHandler serves the Organization acme (object org-acme), whose one
// owner is owner@acme.example.
func membershipHandler(t *testing.T) *Handler {
	t.Helper()
	h, _, _ := newTestHandlerWithOrg(t)
	h.SetSovereignDepsFactory(rosterDeps("org-acme", "owner@acme.example"))
	return h
}

// acmeSession is what the PIN sign-in mints on the console host of acme.
func acmeSession(email string) *auth.Claims {
	return &auth.Claims{Email: email, Tier: orgScopedTier, Org: "acme"}
}

func viewerSession() *auth.Claims {
	return &auth.Claims{Email: "viewer@example.com", Tier: "viewer"}
}

// guarded sends a request with claims through OrgScopeGuard to next.
func guarded(h *Handler, next http.HandlerFunc, method, path, host string, claims *auth.Claims) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.Header.Set("X-Forwarded-Host", host)
	if host == acmeHost {
		r.Header.Set("X-Tenant-Host", host)
	}
	r = r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims))
	w := httptest.NewRecorder()
	h.OrgScopeGuard(next).ServeHTTP(w, r)
	return w
}

func wantAnswer(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status || !strings.Contains(w.Body.String(), code) {
		t.Errorf("got %d %s, want %d %s", w.Code, w.Body.String(), status, code)
	}
}

// TestOrgMembership_UsersRoute: who reads the users of an Organization on its
// own console host.
func TestOrgMembership_UsersRoute(t *testing.T) {
	admin := acmeSession("root@otech.example")
	admin.SovereignTier = "admin"
	agent := acmeSession("owner@acme.example")
	agent.Typ, agent.SovereignTier = "agent", "admin"
	support := &auth.Claims{Email: "support@otech.example", Tier: "owner",
		RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-owner", "catalyst-admin", "sovereign-admins"}}}
	for _, c := range []struct {
		name   string
		claims *auth.Claims
		status int
		code   string
	}{
		{"stranger", acmeSession("stranger@example.com"), http.StatusForbidden, "org-membership-required"},
		{"session without an email", acmeSession(""), http.StatusForbidden, "org-membership-required"},
		{"owner", acmeSession("Owner@acme.example"), http.StatusOK, "items"},
		{"added member", acmeSession("added@acme.example"), http.StatusOK, "items"},
		{"removed member", acmeSession("removed@acme.example"), http.StatusForbidden, "org-membership-required"},
		{"member of another Organization", acmeSession("other@beta.example"), http.StatusForbidden, "org-membership-required"},
		{"sovereign-admin", admin, http.StatusOK, "items"},
		{"support entry", support, http.StatusOK, "items"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := membershipHandler(t)
			for _, u := range []store.UserProvisionRecord{
				{OrgUserUUID: "u-1", OrganizationID: "tenant-acme", Email: "added@acme.example", State: store.UPSPending},
				{OrgUserUUID: "u-2", OrganizationID: "tenant-acme", Email: "removed@acme.example", State: store.UPSDeleted},
				{OrgUserUUID: "u-3", OrganizationID: "tenant-beta", Email: "other@beta.example", State: store.UPSPending},
			} {
				if err := h.orgDeps.UserProvisionStore.Put(u); err != nil {
					t.Fatal(err)
				}
			}
			wantAnswer(t, guarded(h, h.HandleListOrgUsers, http.MethodGet, "/api/v1/org/users", acmeHost, c.claims), c.status, c.code)
		})
	}
	if orgaccess.IsSovereignAdmin(agent) {
		t.Error("an agent token has Sovereign-wide authority")
	}
}

// TestOrgMembership_AddedThroughTheRoute: a person whom an owner adds through
// the user route passes the check from then on, and a removed one does not.
func TestOrgMembership_AddedThroughTheRoute(t *testing.T) {
	h := membershipHandler(t)
	scope := orgScope{Org: "acme", TenantID: "tenant-acme", Namespace: "org-acme"}
	if role, err := orgAccess(h).RoleOf(context.Background(), orgaccess.Scope(scope), "new@acme.example"); role != "" || err != nil {
		t.Fatalf("before: %q, %v", role, err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/org/users", strings.NewReader(`{"email":"new@acme.example"}`))
	r.Header.Set("X-Forwarded-Host", acmeHost)
	r.Header.Set("X-Tenant-Host", acmeHost)
	r = r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, acmeSession("owner@acme.example")))
	w := httptest.NewRecorder()
	h.OrgScopeGuard(http.HandlerFunc(h.HandleCreateOrgUser)).ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	if role, err := orgAccess(h).RoleOf(context.Background(), orgaccess.Scope(scope), "new@acme.example"); role != orgaccess.MemberRole || err != nil {
		t.Fatalf("after: %q, %v", role, err)
	}
}

// TestOrgMembership_UnreadableRecord admits nobody, and says that it is not the
// person's fault. Readiness is not authority: with a readable record the
// stranger gets 403 although the user store is absent.
func TestOrgMembership_UnreadableRecord(t *testing.T) {
	h := membershipHandler(t)
	h.SetSovereignDepsFactory(func() (*sovereignDeps, error) { return nil, errors.New("no cluster") })
	w := guarded(h, h.HandleListOrgUsers, http.MethodGet, "/api/v1/org/users", acmeHost, acmeSession("owner@acme.example"))
	wantAnswer(t, w, http.StatusServiceUnavailable, "org-membership-unavailable")
	if w.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}

	h = membershipHandler(t)
	h.SetOrgDeps(OrgDeps{})
	w = guarded(h, h.HandleCreateOrgUser, http.MethodPost, "/api/v1/org/users", acmeHost, acmeSession("stranger@example.com"))
	wantAnswer(t, w, http.StatusForbidden, "org-membership-required")
}

// TestOrgMembership_NewCustomer: a new customer reaches his console before the
// Organization object exists; the provisioning record names him.
func TestOrgMembership_NewCustomer(t *testing.T) {
	h := membershipHandler(t)
	h.SetSovereignDepsFactory(rosterDeps("somebody-else", "x@example.com"))
	st, err := store.NewOrganizationProvisionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put(store.OrganizationProvisionRecord{
		OrganizationID: "tenant-acme", Subdomain: "acme", AdminEmail: "new.customer@example.com", State: store.STSPending,
	}); err != nil {
		t.Fatal(err)
	}
	h.SetOrganizationDeps(OrganizationDeps{Store: st})
	wantAnswer(t, guarded(h, h.HandleListOrgUsers, http.MethodGet, "/api/v1/org/users", acmeHost,
		acmeSession("new.customer@example.com")), http.StatusOK, "items")
	wantAnswer(t, guarded(h, h.HandleListOrgUsers, http.MethodGet, "/api/v1/org/users", acmeHost,
		acmeSession("stranger@example.com")), http.StatusForbidden, "org-membership-required")
}

// TestOrgMembership_HeaderNeedsSovereignAdmin: on the Sovereign's own host the
// header X-Tenant-Host names an Organization; only a sovereign-admin may.
func TestOrgMembership_HeaderNeedsSovereignAdmin(t *testing.T) {
	for _, c := range []struct {
		name   string
		claims *auth.Claims
		status int
		code   string
	}{
		{"viewer", viewerSession(), http.StatusForbidden, "sovereign-admin-required"},
		{"sovereign-admin", &auth.Claims{Email: "root@otech.example", Tier: "admin", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-admin"}}}, http.StatusOK, "items"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := membershipHandler(t)
			w := guarded(h, func(w http.ResponseWriter, r *http.Request) {
				r.Header.Set("X-Tenant-Host", acmeHost)
				h.HandleListOrgUsers(w, r)
			}, http.MethodGet, "/api/v1/org/users", sovereignHost, c.claims)
			wantAnswer(t, w, c.status, c.code)
		})
	}
}

// TestRequireSovereignAdmin: the directory of all Organizations.
func TestRequireSovereignAdmin(t *testing.T) {
	ownOrg := acmeSession("owner@acme.example")
	agent := &auth.Claims{Email: "a@acme.example", Typ: "agent", Tier: "owner", Org: "acme"}
	for _, c := range []struct {
		name         string
		claims       *auth.Claims
		change, list int
	}{
		{"viewer", viewerSession(), http.StatusForbidden, http.StatusForbidden},
		{"developer", &auth.Claims{Email: "d@otech.example", Tier: "developer"}, http.StatusForbidden, http.StatusForbidden},
		{"session of an Organization", ownOrg, http.StatusForbidden, http.StatusOK},
		{"agent token", agent, http.StatusForbidden, http.StatusOK},
		{"sovereign-admin", &auth.Claims{Tier: "admin", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-admin"}}}, http.StatusOK, http.StatusOK},
		{"chargeback, by the realm role", &auth.Claims{RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-admin"}}}, http.StatusOK, http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := membershipHandler(t)
			ok := http.HandlerFunc(orgScopeGuardTestHandler)
			call := func(guard http.Handler, method string) int {
				r := httptest.NewRequest(method, "/api/v1/organizations", nil)
				w := httptest.NewRecorder()
				guard.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, c.claims)))
				return w.Code
			}
			if got := call(RequireSovereignAdmin(ok), http.MethodDelete); got != c.change {
				t.Errorf("DELETE: %d, want %d", got, c.change)
			}
			if got := call(RequireSovereignAdminOrOwnOrg(h)(ok), http.MethodGet); got != c.list {
				t.Errorf("GET: %d, want %d", got, c.list)
			}
		})
	}
}

// TestOrgScopeGuard_ViewerChangesNothing: every mailbox gets a viewer's session
// on the Sovereign's host; it reads, and it asks for access for itself.
func TestOrgScopeGuard_ViewerChangesNothing(t *testing.T) {
	job := &auth.Claims{Sub: "system:serviceaccount:x:conformance", Org: "acme", Tier: "admin"}
	for _, c := range []struct {
		name, fqdn, method, path string
		claims                   *auth.Claims
		want                     int
	}{
		{"viewer reads", "otech.example", http.MethodGet, "/api/v1/deployments", viewerSession(), http.StatusOK},
		{"viewer changes", "otech.example", http.MethodPost, "/api/v1/deployments", viewerSession(), http.StatusForbidden},
		{"viewer deletes", "otech.example", http.MethodDelete, "/api/v1/sovereigns/s1/applications/a", viewerSession(), http.StatusForbidden},
		{"viewer asks for access", "otech.example", http.MethodPost, "/api/v1/sovereigns/s1/access/grants", viewerSession(), http.StatusOK},
		{"viewer signs out", "otech.example", http.MethodPost, "/api/v1/auth/logout", viewerSession(), http.StatusOK},
		{"developer changes", "otech.example", http.MethodPost, "/api/v1/sovereigns/s1/applications", &auth.Claims{Tier: "developer"}, http.StatusOK},
		{"operator by realm role", "otech.example", http.MethodPost, "/api/v1/sovereigns/s1/applications", &auth.Claims{RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-operator"}}}, http.StatusOK},
		{"conformance job", "otech.example", http.MethodPut, "/api/v1/sovereigns/s1/applications/a", job, http.StatusOK},
		{"person on the provisioning installation", "", http.MethodPost, "/api/v1/deployments", viewerSession(), http.StatusOK},
		{"the same person elsewhere", "", http.MethodPost, "/api/v1/sovereigns/s1/applications", viewerSession(), http.StatusForbidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", c.fqdn)
			w := guarded(membershipHandler(t), orgScopeGuardTestHandler, c.method, c.path, sovereignHost, c.claims)
			if w.Code != c.want {
				t.Errorf("got %d %s, want %d", w.Code, w.Body.String(), c.want)
			}
		})
	}
}

// recordingKC counts the realm users it is asked to make.
type recordingKC struct {
	stubKeycloakClient
	made int
}

func (k *recordingKC) EnsureUser(ctx context.Context, a, b string) (string, error) {
	k.made++
	return k.stubKeycloakClient.EnsureUser(ctx, a, b)
}

// TestPinVerify_OnAnOrganizationsHost: a correct PIN proves the mailbox, not
// the membership.
func TestPinVerify_OnAnOrganizationsHost(t *testing.T) {
	t.Setenv("OPERATOR_EMAIL", "root@otech.example")
	for _, c := range []struct {
		name, email   string
		status        int
		sovereignTier string
	}{
		{"stranger", "stranger@example.com", http.StatusForbidden, ""},
		{"owner", "owner@acme.example", http.StatusOK, ""},
		{"sovereign-admin", "root@otech.example", http.StatusOK, "admin"},
	} {
		t.Run(c.name, func(t *testing.T) {
			kc := &recordingKC{}
			h := testPinSetup(t)
			h.openovaKC = kc
			h.tenants = membershipHandler(t).tenants
			h.SetSovereignDepsFactory(rosterDeps("org-acme", "owner@acme.example"))
			h.pinStore.put(c.email, "123456", "req-1")
			r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/pin/verify",
				strings.NewReader(`{"email":"`+c.email+`","pin":"123456","requestId":"req-1"}`))
			r.Header.Set("X-Forwarded-Host", acmeHost)
			w := httptest.NewRecorder()
			h.HandlePinVerify(w, r)
			if w.Code != c.status {
				t.Fatalf("got %d %s, want %d", w.Code, w.Body.String(), c.status)
			}
			cookie := findCookie(w.Result().Cookies(), "catalyst_session")
			if c.status != http.StatusOK {
				if kc.made != 0 || (cookie != nil && cookie.Value != "") {
					t.Fatalf("a stranger got an account (%d) or a session (%v)", kc.made, cookie)
				}
				return
			}
			if cookie == nil {
				t.Fatal("no session")
			}
			payload, err := base64.RawURLEncoding.DecodeString(strings.Split(cookie.Value, ".")[1])
			if err != nil {
				t.Fatal(err)
			}
			var claims auth.Claims
			if err := json.Unmarshal(payload, &claims); err != nil {
				t.Fatal(err)
			}
			if claims.Tier != orgScopedTier || claims.Org != "acme" || claims.SovereignTier != c.sovereignTier {
				t.Errorf("claims: tier %q org %q sovereign_tier %q", claims.Tier, claims.Org, claims.SovereignTier)
			}
			// The session it got is one that the guard admits.
			wantAnswer(t, guarded(h, orgScopeGuardTestHandler, http.MethodGet, "/api/v1/org/users", acmeHost, &claims), http.StatusOK, "ok")
		})
	}
}

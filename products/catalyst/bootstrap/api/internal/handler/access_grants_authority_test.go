package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

const deploymentOwner = "owner@example.org"

func catalystAdminSession() *auth.Claims {
	c := &auth.Claims{Email: "admin@example.org", Tier: "admin"}
	c.RealmAccess.Roles = []string{"catalyst-admin"}
	return c
}

// TestRBACAssign_NoTierAboveTheCallers: an administrator assigns up to his own
// tier; only an owner assigns an owner. A refused request writes nothing.
func TestRBACAssign_NoTierAboveTheCallers(t *testing.T) {
	owner := &auth.Claims{Email: deploymentOwner, Tier: "owner"}
	for _, c := range []struct {
		name, tier string
		claims     *auth.Claims
		want       int
	}{
		{"an administrator assigns owner", "owner", catalystAdminSession(), http.StatusForbidden},
		{"an administrator assigns admin", "admin", catalystAdminSession(), http.StatusOK},
		{"an owner assigns owner", "owner", owner, http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := NewWithPDM(silentLogger(), &fakePDM{})
			factory, cluster := fakeUserAccessDynamicFactory()
			h.dynamicFactory = factory
			dep := installUserAccessDeployment(t, h, "dep-assign-tier")
			git := wireAccessSim(t, h, func() dynamic.Interface { return cluster })
			w := servePostWithClaims(t, h, "/api/v1/sovereigns/"+dep.ID+"/rbac/assign", map[string]any{
				"user": map[string]string{"email": "next@example.org"}, "tier": c.tier,
				"scope": []map[string]string{{"key": scopeKeyApplication, "value": "wordpress"}},
			}, c.claims)
			if n := len(git.Commits()); w.Code/100 != c.want/100 || (n != 0) != (c.want == http.StatusOK) {
				t.Fatalf("%d %s with %d commits; want %d", w.Code, w.Body, n, c.want)
			}
		})
	}
}

// TestAccessLists_OnlyTheDeploymentsOwnerOnTheProvisioningInstallation: where
// persons create deployments, the access lists of one are its owner's and an
// administrator's; for anyone else the deployment does not exist.
func TestAccessLists_OnlyTheDeploymentsOwnerOnTheProvisioningInstallation(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	h := NewWithPDM(silentLogger(), &fakePDM{})
	factory, _ := fakeUserAccessDynamicFactory()
	h.dynamicFactory = factory
	dep := installUserAccessDeployment(t, h, "dep-lists")
	dep.OwnerEmail = deploymentOwner
	r := chi.NewRouter()
	r.Get("/api/v1/deployments/{depId}/admin/user-access", h.ListUserAccess)
	r.Get("/api/v1/sovereigns/{id}/rbac/access-matrix", h.HandleRBACAccessMatrix)
	for _, path := range []string{
		"/api/v1/deployments/" + dep.ID + "/admin/user-access", "/api/v1/sovereigns/" + dep.ID + "/rbac/access-matrix",
	} {
		for _, c := range []struct {
			name   string
			claims *auth.Claims
			want   int
		}{
			{"another person", &auth.Claims{Email: "stranger@example.org", Tier: "viewer"}, http.StatusNotFound},
			{"the owner", &auth.Claims{Email: deploymentOwner, Tier: "viewer"}, http.StatusOK},
			{"an administrator", catalystAdminSession(), http.StatusOK},
		} {
			if w := getAs(r, http.MethodGet, path, c.claims); w.Code != c.want {
				t.Errorf("GET %s by %s: %d %s; want %d", path, c.name, w.Code, w.Body, c.want)
			}
		}
	}
}

// TestRefreshWatch_OnlyTheDeploymentsOwner: a person starts no watch over
// another person's deployment.
func TestRefreshWatch_OnlyTheDeploymentsOwner(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	r, _, h := newBackfillRouter(t)
	h.dynamicFactory = fakeDynamicFactoryFromObjects(makeReadyHR("bp-cilium"))
	dep := makeDeploymentForBackfill(t, h, "dep-refresh-other", "")
	dep.OwnerEmail = deploymentOwner
	path := "/api/v1/deployments/" + dep.ID + "/refresh-watch"
	w := getAs(r, http.MethodPost, path, &auth.Claims{Email: "stranger@example.org", Tier: "viewer"})
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "deployment not found") {
		t.Errorf("another person: %d %s; want 404", w.Code, w.Body)
	}
	// The owner gets the handler's own answer: this deployment has no kubeconfig.
	if w := getAs(r, http.MethodPost, path, &auth.Claims{Email: deploymentOwner, Tier: "viewer"}); w.Code == http.StatusNotFound || w.Code == http.StatusForbidden {
		t.Errorf("the owner: %d %s; want the handler's own answer", w.Code, w.Body)
	}
}

// getAs sends the request as the session middleware hands it on: the claims in
// the context and the person's address in the header.
func getAs(router http.Handler, method, path string, claims *auth.Claims) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.Header.Set("X-User-Email", claims.Email)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims)))
	return w
}

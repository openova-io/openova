package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// TestNoContractRouteLetsAReaderChangeAnOrganization calls every mutating
// route of catalyst-api in contract C9 as each person who only reads in an
// Organization: a viewer and a member of its list, and a person added through
// the user routes. Every route refuses them, whether it is an Organization's
// or not, on the Organization's own host and on the Sovereign's; what stays
// open is open to anyone, and openToAnyone says why, or is a preview, which the
// contract says writes nothing. On an Organization route
// it is the role that refuses, so an owner is past the same guard.
func TestNoContractRouteLetsAReaderChangeAnOrganization(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "otech.example")
	data, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Routes []struct {
			Component, Method, Path string
			WriteClass              string `yaml:"writeClass"`
		}
	}
	if err := yaml.Unmarshal(data, &table); err != nil {
		t.Fatal(err)
	}
	d := acmeDeps(
		map[string]any{"email": "owner@acme.example", "role": "owner"},
		map[string]any{"email": "developer@acme.example", "role": "developer"},
		map[string]any{"email": "viewer@acme.example", "role": "viewer"})
	users, err := store.NewUserProvisionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := users.Put(store.UserProvisionRecord{OrgUserUUID: "u-added", OrganizationID: "id-acme", Email: "added@acme.example", State: store.UPSDone}); err != nil {
		t.Fatal(err)
	}
	d.h.SetOrgDeps(handler.OrgDeps{UserProvisionStore: users})
	router := buildRouter(d)
	past := d.h.OrgScopeGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	ask := func(to http.Handler, method, path, host, person string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader("{}"))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Forwarded-Host", host)
		r.Header.Set("X-Tenant-Host", acmeConsole)
		w := httptest.NewRecorder()
		claims := &auth.Claims{Email: person + "@acme.example", Tier: "org-admin", Org: "acme"}
		to.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims)))
		return w
	}

	organization, other := 0, 0
	for _, route := range table.Routes {
		if route.Component != "catalyst-api" {
			continue
		}
		key := route.Method + " " + route.Path
		path := strings.ReplaceAll(pathParam.ReplaceAllString(route.Path, "x1"), "*", "x1")
		ofOrganization := orgaccess.RequestIsOrgSafe(route.Method, path) && !orgaccess.IsIdentityPath(path)
		if ofOrganization {
			organization++
			if w := ask(past, route.Method, path, acmeConsole, "owner"); w.Code != http.StatusTeapot {
				t.Errorf("%s: the guard answers the owner %d %s", key, w.Code, w.Body)
			}
		} else {
			other++
		}
		preview := organizationChanges[key] == previews
		if preview && route.WriteClass != "none" {
			t.Errorf("%s is open to readers as a preview, and the contract says it writes: %s", key, route.WriteClass)
		}
		for _, person := range []string{"developer", "viewer", "added"} {
			for _, host := range []string{acmeConsole, "console.otech.example"} {
				w := ask(router, route.Method, path, host, person)
				switch {
				case preview && (w.Code == http.StatusForbidden || w.Code == http.StatusUnauthorized):
					t.Errorf("%s: %s on %s got %d %s, and a preview is open to who may read", key, person, host, w.Code, w.Body)
				case !preview && ofOrganization && (w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "org-admin-required")):
					t.Errorf("%s: %s on %s got %d %s, want 403 org-admin-required", key, person, host, w.Code, w.Body)
				case !ofOrganization && openToAnyone[key] == "" && w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized:
					t.Errorf("%s: %s on %s got %d %s, want 401 or 403", key, person, host, w.Code, w.Body)
				}
			}
		}
	}
	if organization < 10 || other < 100 {
		t.Fatalf("walked %d routes of an Organization and %d others", organization, other)
	}
}

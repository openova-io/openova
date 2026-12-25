package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// openToAnyone are the mutating routes that do not refuse a signed-in person
// who has no authority, each with its reason. A line that is not needed fails
// the test, so the list only holds what is really open.
var openToAnyone = map[string]string{
	"POST /api/v1/auth/pin/issue":                      "the sign-in itself",
	"POST /api/v1/auth/pin/verify":                     "the sign-in itself",
	"POST /oidc/token":                                 "the sign-in of an application; the code is the proof",
	"DELETE /api/v1/auth/session":                      "signs the caller out",
	"POST /api/v1/auth/session":                        "signs the caller out",
	"POST /api/v1/auth/test-session":                   "404 unless the test sign-in is switched on, then its own check",
	"POST /api/v1/credentials/validate":                "checks a value that the caller brings, before there is a session; changes nothing",
	"POST /api/v1/credentials/object-storage/validate": "checks a value that the caller brings, before there is a session; changes nothing",
	"POST /api/v1/registrar/{registrar}/validate":      "checks a value that the caller brings, before there is a session; changes nothing",
	"POST /api/v1/subdomains/check":                    "checks a value that the caller brings, before there is a session; changes nothing",
	"PUT /api/v1/deployments/{id}/cloudinit-log":       "the new machine; the handler compares the bearer of its deployment",
	"PUT /api/v1/deployments/{id}/kubeconfig":          "the new machine; the handler compares the bearer of its deployment",
	"POST /api/v1/internal/agent-tokens":               "a service with its own ServiceAccount token, which the handler checks",
	"POST /api/v1/internal/cutover/trigger":            "a service with its own ServiceAccount token, which the handler checks",
	"POST /api/v1/internal/deployments/import":         "the hand-over between two installations, before there is a session; only a record of this installation's own name",
	"POST /api/v1/internal/jobs/import":                "the hand-over between two installations, before there is a session; only a record of this installation's own name",
	"POST /api/v1/handover/tofu-archive":               "the hand-over between two installations, before there is a session",
	"POST /api/v1/sovereign/secondary-kubeconfig":      "the hand-over between two installations, before there is a session",
}

// openToAViewer are open to a person on the Sovereign's own host only.
var openToAViewer = map[string]string{
	"POST /api/v1/sovereigns/{id}/access/grants":                                                       "a person asks for access, or gives his own back; the handler decides",
	"DELETE /api/v1/sovereigns/{id}/access/grants/{namespace}/{name}":                                  "a person asks for access, or gives his own back; the handler decides",
	"POST /api/v1/sovereigns/{id}/access/sessions/{namespace}/{name}/findings/{findingId}/disposition": "a person answers a finding; the handler decides who",
}

// TestMutatingRoutesRefuseWithoutAuthority calls every mutating route of
// catalyst-api in contract C9 as (1) a signed-in stranger on an Organization's
// console host and (2) a viewer on the Sovereign's own host, which is what any
// mailbox gets from the PIN sign-in. Each answer is 401 or 403, except on the
// lists above. A new mutating route without a guard fails here.
func TestMutatingRoutesRefuseWithoutAuthority(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "otech.example")
	data, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatalf("read %s: %v", contractPath, err)
	}
	var table struct {
		Routes []struct {
			Component string `yaml:"component"`
			Method    string `yaml:"method"`
			Path      string `yaml:"path"`
		} `yaml:"routes"`
	}
	if err := yaml.Unmarshal(data, &table); err != nil {
		t.Fatalf("parse %s: %v", contractPath, err)
	}

	index := handler.NewTenantIndex()
	index.Replace([]store.TenantRegistration{
		{Host: "console.acme.otech.example", TenantID: "id-acme", TenantKind: store.TenantKindOrg},
		{Host: "console.otech.example", TenantID: "id-otech", TenantKind: store.TenantKindOTECH},
	})
	acme := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "orgs.openova.io/v1", "kind": "Organization",
		"metadata": map[string]any{"name": "acme"},
		"spec":     map[string]any{"owners": []any{map[string]any{"email": "owner@acme.example", "role": "owner"}}},
	}}
	d := goldenDeps()
	d.h = handler.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.h.SetTenantIndex(index)
	d.h.SetSovereignDepsFactory(handler.SovereignDepsWith(dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(), map[schema.GroupVersionResource]string{orgroster.Resource: "OrganizationList"}, acme)))
	router := buildRouter(d)

	param := regexp.MustCompile(`\{[^}]+\}`)
	call := func(method, path, host string, claims *auth.Claims) int {
		path = strings.TrimSuffix(param.ReplaceAllString(path, "x1"), "*")
		r := httptest.NewRequest(method, path, strings.NewReader("{}"))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Forwarded-Host", host)
		r.Header.Set("X-Tenant-Host", "console.acme.otech.example")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims)))
		return w.Code
	}
	people := []struct {
		name, host string
		claims     *auth.Claims
		open       []map[string]string
	}{
		{"a stranger on an Organization's host", "console.acme.otech.example",
			&auth.Claims{Email: "stranger@example.com", Tier: "org-admin", Org: "acme"},
			[]map[string]string{openToAnyone}},
		{"a viewer on the Sovereign's host", "console.otech.example",
			&auth.Claims{Email: "stranger@example.com", Tier: "viewer"},
			[]map[string]string{openToAnyone, openToAViewer}},
	}
	called, needed := 0, map[string]bool{}
	for _, route := range table.Routes {
		if route.Component != "catalyst-api" {
			continue
		}
		called++
		key := route.Method + " " + route.Path
		for _, p := range people {
			code := call(route.Method, route.Path, p.host, p.claims)
			if code == http.StatusUnauthorized || code == http.StatusForbidden {
				continue
			}
			needed[key] = true
			listed := false
			for _, open := range p.open {
				listed = listed || open[key] != ""
			}
			if !listed {
				t.Errorf("%s: %s got %d, want 401 or 403", key, p.name, code)
			}
		}
	}
	if called == 0 {
		t.Fatalf("no route of catalyst-api in %s", contractPath)
	}
	for _, open := range []map[string]string{openToAnyone, openToAViewer} {
		for key := range open {
			if !needed[key] {
				t.Errorf("%s is on the list of open routes, and it is refused or not in the contract: remove the line", key)
			}
		}
	}
}

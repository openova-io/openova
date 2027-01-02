package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/agenttoken"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
)

// TestAnAgentGetsNoDevelopersRight: the Environments of a developer are the
// person's alone. The agent of one changes nothing, an agent of an admin is
// held by its project and never by such a list, and the agent of a person whose
// invitation has ended is refused. So no request meets both gates of
// orgApplicationRoutes.
func TestAnAgentGetsNoDevelopersRight(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "otech.example")
	owners := []any{
		map[string]any{"email": "admin@acme.example", "role": "admin"},
		map[string]any{"email": "builder@acme.example", "role": "developer", "environments": []any{"acme-dev"}},
		map[string]any{"email": "late@acme.example", "role": "admin", "invitedUntil": "2020-01-31"},
	}
	record := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{orgroster.Resource: "OrganizationList"},
		&unstructured.Unstructured{Object: map[string]any{"apiVersion": "orgs.openova.io/v1", "kind": "Organization",
			"metadata": map[string]any{"name": "acme"}, "spec": map[string]any{"owners": owners}}})
	d := acmeDeps(owners...)
	var limit []string
	var limited bool
	// The order of registerRoutes: the guard, then what an agent token may do.
	chain := d.h.OrgScopeGuard(agenttoken.Restrict(func() (dynamic.Interface, error) { return record, nil }, nil, d.h.SelfDeploymentID, nil)(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			limit, limited = orgaccess.LimitOf(r.Context())
			w.WriteHeader(http.StatusTeapot)
		})))
	person := func(name string) *auth.Claims {
		return &auth.Claims{Email: name + "@acme.example", Tier: "org-admin", Org: "acme"}
	}
	agentOf := func(name string) *auth.Claims {
		return &auth.Claims{Typ: agenttoken.Type, Sub: "agent:agenity:site", Agent: "agenity", Tier: "viewer", Org: "acme",
			Environment: "acme-dev", Audience: []string{agenttoken.AudienceAPI}, Project: auth.ProjectLimit{Set: true, Name: "site"},
			ActingPerson: &auth.ActingPerson{Email: name + "@acme.example", Tier: agenttoken.ActingTier}}
	}
	for _, request := range []string{"POST /api/v1/org/applications", "PUT /api/v1/org/applications/shop", "DELETE /api/v1/org/applications/shop"} {
		method, path, _ := strings.Cut(request, " ")
		for name, c := range map[string]struct {
			claims *auth.Claims
			code   string // of the refusal; "" lets the request through
			limit  []string
		}{
			"a developer":                       {claims: person("builder"), limit: []string{"acme-dev"}},
			"the agent of a developer":          {claims: agentOf("builder"), code: "acting-person-not-admin"},
			"the agent of an admin":             {claims: agentOf("admin")},
			"the agent of an ended invitation":  {claims: agentOf("late"), code: "acting-person-not-admin"},
			"the agent of nobody in the record": {claims: agentOf("stranger"), code: "acting-person-not-admin"},
		} {
			limit, limited = nil, false
			r := httptest.NewRequest(method, path, strings.NewReader("{}"))
			r.Header.Set("X-Forwarded-Host", acmeConsole)
			w := httptest.NewRecorder()
			chain.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, c.claims)))
			if c.code != "" {
				if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"`+c.code+`"`) {
					t.Errorf("%s by %s: %d %s, want 403 %s", request, name, w.Code, w.Body, c.code)
				}
				continue
			}
			if w.Code != http.StatusTeapot || limited != (c.limit != nil) || !slices.Equal(limit, c.limit) {
				t.Errorf("%s by %s: %d %s with the Environments %v, want it let through with %v", request, name, w.Code, w.Body, limit, c.limit)
			}
		}
	}
}

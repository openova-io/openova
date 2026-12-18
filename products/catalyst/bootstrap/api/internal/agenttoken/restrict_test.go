package agenttoken

import (
	"net/http"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// TestRestrictMachineTest: the shipped list lets an agent token of tier
// developer request a test of machines, and nothing more: a viewer token, a
// tier no agent token carries, a token that acts for a person, another
// method, a longer path, and the approval, the cancellation and the kill of a
// test run are all refused with 403 agent-token-forbidden before any handler
// runs.
func TestRestrictMachineTest(t *testing.T) {
	const route = "/api/v1/org/machine-test-runs"
	const run = "/api/v1/sovereigns/29b7e14918178f7e/test-runs/shop/test-0123456789abcdef"
	viewer := &auth.Claims{Typ: "agent", Tier: "viewer", Org: "acme", Audience: []string{AudienceAPI}}
	developer := &auth.Claims{Typ: "agent", Tier: "developer", Org: "acme", Audience: []string{AudienceAPI}}
	admin := &auth.Claims{Typ: "agent", Tier: "admin", Org: "acme", Audience: []string{AudienceAPI}}
	acting := &auth.Claims{Typ: "agent", Tier: "developer", Org: "acme", Audience: []string{AudienceAPI}, ActingPerson: &auth.ActingPerson{Email: "ana@acme.example", Tier: "admin"}}
	for _, c := range []struct {
		name         string
		claims       *auth.Claims
		method, path string
		status       int
	}{
		{"developer requests", developer, http.MethodPost, route, 200},
		{"a tier no agent token carries requests", admin, http.MethodPost, route, 403},
		{"viewer requests", viewer, http.MethodPost, route, 403},
		{"developer acting for an admin requests", acting, http.MethodPost, route, 403},
		{"developer puts", developer, http.MethodPut, route, 403},
		{"developer deletes", developer, http.MethodDelete, route, 403},
		{"developer on a longer path", developer, http.MethodPost, route + "/x", 403},
		{"developer on a prefix", developer, http.MethodPost, "/api/v1/org/machine-test-run", 403},
		{"developer approves", developer, http.MethodPost, run + "/approvals", 403},
		{"developer acting for an admin approves", acting, http.MethodPost, run + "/approvals", 403},
		{"developer cancels", developer, http.MethodPost, run + "/cancellation", 403},
		{"developer kills", developer, http.MethodPost, "/api/v1/sovereigns/29b7e14918178f7e/test-scopes/shop/smoke/kill", 403},
		{"developer reads the run", developer, http.MethodGet, run, 200},
	} {
		code, reached := restricted(c.claims, c.method, c.path)
		if code != c.status || reached != (c.status == 200) {
			t.Errorf("%s: %d reached=%v, want %d", c.name, code, reached, c.status)
		}
	}
}

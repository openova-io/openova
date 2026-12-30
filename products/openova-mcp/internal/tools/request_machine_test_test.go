// request_machine_test_test.go — the request_machine_test tool (INF-520): an
// agent asks for a test of machines and a person approves it. The tool
// forwards the scope, unchanged, to POST /api/v1/org/machine-test-runs with
// the caller's own bearer, refuses a session that has no Organization, and
// surfaces the route's refusals. It sends nothing else: approving, cancelling
// and killing have no tool.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/openova-mcp/internal/catalystapi"
	"github.com/openova-io/openova/products/openova-mcp/internal/identity"
)

const (
	machineTestArgs   = `{"scope":"acme-prod/smoke"}`
	machineTestAnswer = `{"namespace":"acme-prod","name":"test-0123456789abcdef","scope":"acme-prod/smoke","approvers":["ops@acme.example"],"approved":false,"cancelRequested":false}`
)

func TestRequestMachineTestForwardsTheScopeToTheOrgRoute(t *testing.T) {
	var p proposeRecorder
	out, err := handleRequestMachineTest(context.Background(), orgIdentityNoDeployment("acme", identity.TierDeveloper),
		p.client(201, machineTestAnswer), json.RawMessage(machineTestArgs))
	if err != nil {
		t.Fatalf("request_machine_test: %v", err)
	}
	if len(p.reqs) != 1 {
		t.Fatalf("requests sent = %d, want 1", len(p.reqs))
	}
	r := p.reqs[0]
	if r.Method != http.MethodPost || r.URL.Path != "/api/v1/org/machine-test-runs" {
		t.Fatalf("request = %s %s, want POST /api/v1/org/machine-test-runs", r.Method, r.URL.Path)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer org-bearer" {
		t.Fatalf("Authorization = %q, want the caller's own bearer", got)
	}
	if got := r.Header.Get("X-Tenant-Host"); got != "console.acme.omani.homes" {
		t.Fatalf("X-Tenant-Host = %q", got)
	}
	// The body is the scope and nothing else: the route takes the machines,
	// the policy and the ring from the scope.
	var sent map[string]any
	if err := json.Unmarshal([]byte(p.bodies[0]), &sent); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, p.bodies[0])
	}
	if len(sent) != 1 || sent["scope"] != "acme-prod/smoke" {
		t.Fatalf("body sent = %v, want exactly {\"scope\":\"acme-prod/smoke\"}", sent)
	}
	res, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("result type %T, want the route's answer", out)
	}
	if res["namespace"] != "acme-prod" || res["name"] != "test-0123456789abcdef" || res["scope"] != "acme-prod/smoke" ||
		res["approved"] != false || res["cancelRequested"] != false {
		t.Fatalf("result = %v, want the route's answer unchanged", res)
	}
}

func TestRequestMachineTestRefusesASessionWithoutAnOrganization(t *testing.T) {
	var p proposeRecorder
	_, err := handleRequestMachineTest(context.Background(), sovereignIdentity("dep1"),
		p.client(201, machineTestAnswer), json.RawMessage(machineTestArgs))
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("sovereign-admin session: err = %v, want ErrForbidden", err)
	}
	if len(p.reqs) != 0 {
		t.Fatalf("a refused call must send nothing, sent %d", len(p.reqs))
	}
}

func TestRequestMachineTestRefusesAnIncompleteRequest(t *testing.T) {
	for name, tc := range map[string]struct{ args, want string }{
		"no arguments": {``, "missing required argument: scope"},
		"no scope":     {`{}`, "missing required argument: scope"},
		"blank scope":  {`{"scope":"  "}`, "missing required argument: scope"},
		"not json":     {`{"scope":`, "invalid arguments"},
		// A key the schema does not name is refused rather than dropped: the
		// tool has one argument, and the run's machines come from the scope.
		"an unknown key": {`{"scope":"acme-prod/smoke","targets":["m1"]}`, "invalid arguments"},
		"a reason":       {`{"scope":"acme-prod/smoke","reason":"why"}`, "invalid arguments"},
	} {
		t.Run(name, func(t *testing.T) {
			var p proposeRecorder
			_, err := handleRequestMachineTest(context.Background(), orgIdentityNoDeployment("acme", identity.TierDeveloper),
				p.client(201, machineTestAnswer), json.RawMessage(tc.args))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("args %q: err = %v, want %q", tc.args, err, tc.want)
			}
			if len(p.reqs) != 0 {
				t.Fatalf("args %q: sent %d requests", tc.args, len(p.reqs))
			}
		})
	}
}

func TestRequestMachineTestWithoutAClient(t *testing.T) {
	if _, err := handleRequestMachineTest(context.Background(), orgIdentityNoDeployment("acme", identity.TierDeveloper),
		nil, json.RawMessage(machineTestArgs)); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("no client: err = %v, want the client is not configured", err)
	}
}

// The route's refusal reaches the agent with its status: a tier below
// developer (403), another Organization's scope or none (404), a scope switched
// off, killed or expired (409), an invalid scope (422), no cache (503).
func TestRequestMachineTestSurfacesTheRoutesRefusal(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusServiceUnavailable} {
		var p proposeRecorder
		body := `{"error":"refused"}`
		out, err := handleRequestMachineTest(context.Background(), orgIdentityNoDeployment("acme", identity.TierDeveloper),
			p.client(status, body), json.RawMessage(machineTestArgs))
		var apiErr *catalystapi.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != status || apiErr.Body != body {
			t.Fatalf("status %d: err = %v, want the upstream APIError", status, err)
		}
		if out != nil {
			t.Fatalf("status %d: result %v alongside the error", status, out)
		}
	}
}

// A person below developer neither sees nor calls the tool; a developer does
// both. A sovereign-admin sees it (the Sovereign context lists the Org tools)
// but the call is refused before anything is sent: the session has no
// Organization. Visibility and the call gate are the registry's MinTier and
// RequiredContext, then the handler's context check.
func TestRequestMachineTestGate(t *testing.T) {
	for _, tc := range []struct {
		name         string
		id           *identity.Identity
		listed, want bool
	}{
		{"viewer", orgIdentityNoDeployment("acme", identity.TierViewer), false, false},
		{"developer", orgIdentityNoDeployment("acme", identity.TierDeveloper), true, true},
		{"admin", orgIdentityNoDeployment("acme", identity.TierAdmin), true, true},
		{"sovereign-admin", sovereignIdentity("dep1"), true, false},
	} {
		var p proposeRecorder
		reg := NewRegistry(p.client(201, machineTestAnswer))
		seen := false
		for _, tl := range reg.List(tc.id) {
			if tl.Name == "request_machine_test" {
				seen = true
			}
		}
		if seen != tc.listed {
			t.Fatalf("%s: listed = %v, want %v", tc.name, seen, tc.listed)
		}
		_, err := reg.Call(context.Background(), tc.id, "request_machine_test", []byte(machineTestArgs))
		if tc.want && err != nil {
			t.Fatalf("%s: call refused: %v", tc.name, err)
		}
		if !tc.want && !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s: call err = %v, want ErrForbidden", tc.name, err)
		}
		if wantSent := map[bool]int{true: 1, false: 0}[tc.want]; len(p.reqs) != wantSent {
			t.Fatalf("%s: requests sent = %d, want %d", tc.name, len(p.reqs), wantSent)
		}
	}
}

// An agent's own token (tier developer, no acting person) calls
// request_machine_test and the request carries that signed token.
func TestAgentTokenCallsRequestMachineTest(t *testing.T) {
	id, err := resolveAgent(t, "developer", identity.ContextOrganization)
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	var p proposeRecorder
	reg := NewRegistry(p.client(201, machineTestAnswer))
	if _, err := reg.Call(context.Background(), id, "request_machine_test", []byte(machineTestArgs)); err != nil {
		t.Fatalf("request_machine_test with an agent token: %v", err)
	}
	if id.RawBearer == "" {
		t.Fatal("the resolved agent identity carries no bearer")
	}
	if len(p.reqs) != 1 {
		t.Fatalf("requests to catalyst-api = %d, want 1", len(p.reqs))
	}
	if p.reqs[0].URL.Path != "/api/v1/org/machine-test-runs" || p.reqs[0].Header.Get("Authorization") != "Bearer "+id.RawBearer {
		t.Fatalf("request = %s, auth %q", p.reqs[0].URL.Path, p.reqs[0].Header.Get("Authorization"))
	}
}

// No tool approves, cancels or kills a test run: the agent's only reach into
// the test runs is the request.
func TestNoToolApprovesCancelsOrKills(t *testing.T) {
	for _, tl := range catalogue() {
		for _, word := range []string{"approve", "cancel", "kill"} {
			if strings.Contains(tl.Name, word) {
				t.Fatalf("tool %s: an agent never %ss a test run", tl.Name, word)
			}
		}
	}
}

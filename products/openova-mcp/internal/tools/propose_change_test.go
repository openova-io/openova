// propose_change_test.go — the propose_change tool (AIP-245): an agent's fix
// is a pull request. The tool forwards the files, unchanged, to
// POST /api/v1/org/change-proposals with the caller's own bearer, refuses a
// session that has no Organization, and surfaces the route's refusals.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"testing"

	"github.com/openova-io/openova/products/openova-mcp/internal/catalystapi"
	"github.com/openova-io/openova/products/openova-mcp/internal/identity"
)

// proposeRecorder captures every request the tool sends and answers each with
// status and body.
type proposeRecorder struct {
	reqs   []*http.Request
	bodies []string
}

func (p *proposeRecorder) client(status int, body string) *catalystapi.Client {
	return catalystapi.New("https://console.acme.omani.homes").
		WithTenantHost("console.acme.omani.homes").
		WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			p.reqs = append(p.reqs, r)
			p.bodies = append(p.bodies, string(b))
			return jsonResp(status, body), nil
		})})
}

// blogApp and shopApp are each one Application of apps.openova.io/v1 whose
// metadata.name is the file's name and whose namespace is the Organization:
// the form the route accepts.
const (
	blogApp = "apiVersion: apps.openova.io/v1\nkind: Application\nmetadata:\n  name: blog\n  namespace: acme\nspec:\n  parameters:\n    memory: 512Mi\n"
	shopApp = "apiVersion: apps.openova.io/v1\nkind: Application\nmetadata:\n  name: shop\n  namespace: acme\nspec:\n  parameters:\n    replicas: 3\n"
)

var proposeArgs = `{"title":"Raise the blog's memory","description":"OOMKilled three times today",
 "files":[{"path":"intent/applications/blog.yaml","content":` + jsonString(blogApp) + `},{"path":"intent/applications/shop.yaml","content":` + jsonString(shopApp) + `}]}`

const proposeAnswer = `{"changeId":"01JHQX00000000000000000042","branch":"change/01JHQX00000000000000000042","pullRequestURL":"https://gitea.example/org-acme/acme/pulls/9","state":"awaiting-approval"}`

// jsonString is s as a JSON string literal.
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestProposeChangeForwardsTheFilesToTheOrgRoute(t *testing.T) {
	var p proposeRecorder
	out, err := handleProposeChange(context.Background(), orgIdentityNoDeployment("acme", identity.TierDeveloper),
		p.client(202, proposeAnswer), json.RawMessage(proposeArgs))
	if err != nil {
		t.Fatalf("propose_change: %v", err)
	}
	if len(p.reqs) != 1 {
		t.Fatalf("requests sent = %d, want 1", len(p.reqs))
	}
	r := p.reqs[0]
	if r.Method != http.MethodPost || r.URL.Path != "/api/v1/org/change-proposals" {
		t.Fatalf("request = %s %s, want POST /api/v1/org/change-proposals", r.Method, r.URL.Path)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer org-bearer" {
		t.Fatalf("Authorization = %q, want the caller's own bearer", got)
	}
	if got := r.Header.Get("X-Tenant-Host"); got != "console.acme.omani.homes" {
		t.Fatalf("X-Tenant-Host = %q", got)
	}
	want := catalystapi.ChangeProposalRequest{
		Title:       "Raise the blog's memory",
		Description: "OOMKilled three times today",
		Files: []catalystapi.ChangeProposalFile{
			{Path: "intent/applications/blog.yaml", Content: blogApp},
			{Path: "intent/applications/shop.yaml", Content: shopApp},
		},
	}
	var sent catalystapi.ChangeProposalRequest
	if err := json.Unmarshal([]byte(p.bodies[0]), &sent); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, p.bodies[0])
	}
	if !reflect.DeepEqual(sent, want) {
		t.Fatalf("body sent = %+v, want %+v", sent, want)
	}
	res, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("result type %T, want the route's answer", out)
	}
	if res["changeId"] != "01JHQX00000000000000000042" || res["branch"] != "change/01JHQX00000000000000000042" ||
		res["pullRequestURL"] != "https://gitea.example/org-acme/acme/pulls/9" || res["state"] != "awaiting-approval" {
		t.Fatalf("result = %v, want the route's answer unchanged", res)
	}
}

func TestProposeChangeRefusesASessionWithoutAnOrganization(t *testing.T) {
	var p proposeRecorder
	_, err := handleProposeChange(context.Background(), sovereignIdentity("dep1"),
		p.client(202, proposeAnswer), json.RawMessage(proposeArgs))
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("sovereign-admin session: err = %v, want ErrForbidden", err)
	}
	if len(p.reqs) != 0 {
		t.Fatalf("a refused call must send nothing, sent %d", len(p.reqs))
	}
}

func TestProposeChangeRefusesAnIncompleteRequest(t *testing.T) {
	for name, args := range map[string]string{
		"no title":    `{"files":[{"path":"a.yaml","content":"x"}]}`,
		"blank title": `{"title":"  ","files":[{"path":"a.yaml","content":"x"}]}`,
		"no files":    `{"title":"t"}`,
		"empty files": `{"title":"t","files":[]}`,
		"not json":    `{"title":`,
		// A key the schema does not name is refused rather than dropped.
		"an unknown key":      `{"title":"t","branch":"main","files":[{"path":"intent/applications/a.yaml","content":"x"}]}`,
		"an unknown file key": `{"title":"t","files":[{"path":"intent/applications/a.yaml","content":"x","mode":"0755"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			var p proposeRecorder
			if _, err := handleProposeChange(context.Background(), orgIdentityNoDeployment("acme", identity.TierDeveloper),
				p.client(202, proposeAnswer), json.RawMessage(args)); err == nil {
				t.Fatalf("args %s: accepted", args)
			}
			if len(p.reqs) != 0 {
				t.Fatalf("args %s: sent %d requests", args, len(p.reqs))
			}
		})
	}
}

// The route's refusal reaches the agent with its status: an open duplicate
// (409), an empty change (422), no Gitea (503), a tier below developer (403).
func TestProposeChangeSurfacesTheRoutesRefusal(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusServiceUnavailable} {
		var p proposeRecorder
		body := `{"error":"refused"}`
		out, err := handleProposeChange(context.Background(), orgIdentityNoDeployment("acme", identity.TierDeveloper),
			p.client(status, body), json.RawMessage(proposeArgs))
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
// both. Visibility and the call gate are the registry's MinTier.
func TestProposeChangeTierGate(t *testing.T) {
	for _, tc := range []struct {
		tier identity.Tier
		want bool
	}{
		{identity.TierViewer, false},
		{identity.TierDeveloper, true},
		{identity.TierAdmin, true},
	} {
		var p proposeRecorder
		reg := NewRegistry(p.client(202, proposeAnswer))
		id := orgIdentityNoDeployment("acme", tc.tier)
		seen := false
		for _, tl := range reg.List(id) {
			if tl.Name == "propose_change" {
				seen = true
			}
		}
		if seen != tc.want {
			t.Fatalf("tier %s: listed = %v, want %v", tc.tier, seen, tc.want)
		}
		_, err := reg.Call(context.Background(), id, "propose_change", []byte(proposeArgs))
		if tc.want && err != nil {
			t.Fatalf("tier %s: call refused: %v", tc.tier, err)
		}
		if !tc.want && !errors.Is(err, ErrForbidden) {
			t.Fatalf("tier %s: call err = %v, want ErrForbidden", tc.tier, err)
		}
		if wantSent := map[bool]int{true: 1, false: 0}[tc.want]; len(p.reqs) != wantSent {
			t.Fatalf("tier %s: requests sent = %d, want %d", tc.tier, len(p.reqs), wantSent)
		}
	}
}

// The Fixer's own agent token (tier developer, no acting person) calls
// propose_change and the request carries that signed token.
func TestAgentTokenCallsProposeChange(t *testing.T) {
	id, err := resolveAgent(t, "developer", identity.ContextOrganization)
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	var p proposeRecorder
	reg := NewRegistry(p.client(202, proposeAnswer))
	if _, err := reg.Call(context.Background(), id, "propose_change", []byte(proposeArgs)); err != nil {
		t.Fatalf("propose_change with an agent token: %v", err)
	}
	if id.RawBearer == "" {
		t.Fatal("the resolved agent identity carries no bearer")
	}
	if len(p.reqs) != 1 {
		t.Fatalf("requests to catalyst-api = %d, want 1", len(p.reqs))
	}
	if p.reqs[0].URL.Path != "/api/v1/org/change-proposals" || p.reqs[0].Header.Get("Authorization") != "Bearer "+id.RawBearer {
		t.Fatalf("request = %s, auth %q", p.reqs[0].URL.Path, p.reqs[0].Header.Get("Authorization"))
	}
}

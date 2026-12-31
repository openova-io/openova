// project_test.go — an agent whose token is limited to a project (the claim
// `project`): which tools it is shown, what their descriptions say, and what
// update_application sends.
package tools

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/products/openova-mcp/internal/catalystapi"
	"github.com/openova-io/openova/products/openova-mcp/internal/identity"
)

// resolveProject signs an agent token as catalyst-api does, for an agent of
// acme at tier developer, and resolves it. acting adds the claim
// acting_person; project is the value of the claim project, and "-" leaves
// the claim out.
func resolveProject(t *testing.T, acting bool, project any) (*identity.Identity, error) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	now := time.Now()
	claims := jwt.MapClaims{
		"iss": "https://console.example.test", "sub": "agent:acme/agenity",
		"aud": []string{"model-gateway", "platform-tools", "catalyst-api"},
		"typ": "agent", "org": "acme", "org_id": "acme", "agent": "agenity", "tier": "developer",
		"role": "openova-user", "email": "agenity@acme.agents.invalid",
		"iat": now.Unix(), "exp": now.Add(30 * time.Minute).Unix(),
	}
	if acting {
		claims["acting_person"] = map[string]any{"email": "ana@acme.example", "tier": "admin"}
	}
	if project != "-" {
		claims["project"] = project
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = identity.KeyID(&k.PublicKey)
	signed, err := tok.SignedString(k)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return identity.NewRS256Resolver(&k.PublicKey, "").Resolve(signed)
}

const readTools = "get_application list_applications list_blueprints list_environments list_organizations whoami"

// TestToolsOfAProject: a limited agent that acts for an admin sees the read
// tools, create_application, update_application and remove_staged_application; without an acting person,
// or with a claim that names no project, only the read tools; without the
// claim everything is as it was, and the last two are not offered. What
// is not offered cannot be called either.
func TestToolsOfAProject(t *testing.T) {
	reg := NewRegistry(nil)
	for _, c := range []struct {
		name    string
		acting  bool
		project any
		writes  string
	}{
		{"limited, acting for an admin", true, "shop", "create_application update_application remove_staged_application"},
		{"limited, no acting person", false, "shop", ""},
		{"an empty project", true, "", ""},
		{"project null", true, nil, ""},
		{"a project that is no string", true, []string{"shop"}, ""},
		{"another case", true, "Shop", ""},
		{"a letter that looks the same", true, "shоp", ""}, // a Cyrillic o
		{"no claim, acting for an admin", true, "-", "create_application propose_change request_machine_test"},
		{"no claim, no acting person", false, "-", "propose_change request_machine_test"},
	} {
		id, err := resolveProject(t, c.acting, c.project)
		if err != nil {
			t.Fatalf("%s: refused: %v", c.name, err)
		}
		offered := map[string]bool{}
		for _, tl := range reg.List(id) {
			offered[tl.Name] = true
		}
		want := strings.Fields(readTools + " " + c.writes)
		for _, name := range want {
			if !offered[name] {
				t.Errorf("%s: %s is not offered", c.name, name)
			}
		}
		if len(offered) != len(want) {
			t.Errorf("%s: offered %v, want %v", c.name, offered, want)
		}
		for _, name := range []string{"create_application", "update_application", "remove_staged_application", "propose_change", "request_machine_test"} {
			if _, err := reg.Call(context.Background(), id, name, []byte(`{}`)); errors.Is(err, ErrForbidden) == offered[name] {
				t.Errorf("%s: call of %s (offered=%v): %v", c.name, name, offered[name], err)
			}
		}
	}
}

// TestDescriptionsNameTheProject: the tools that change something tell the
// model its limit, the read tools do not, whoami gives it as a value, and the
// catalogue itself stays free of it for the next caller.
func TestDescriptionsNameTheProject(t *testing.T) {
	reg := NewRegistry(nil)
	id, err := resolveProject(t, true, "shop")
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range reg.List(id) {
		changes := tl.Name == "create_application" || tl.Name == "update_application"
		for part, want := range map[string]bool{`the project "shop" alone`: changes || tl.Name == "remove_staged_application", "x-catalyst-agent-settable": changes, "calls replicas or instances": changes, "1 to 40 small letters": tl.Name == "create_application"} {
			if strings.Contains(tl.Description, part) != want {
				t.Errorf("%s: %q in the description is %v, want %v: %s", tl.Name, part, !want, want, tl.Description)
			}
		}
	}
	free, err := resolveProject(t, true, "-")
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range reg.List(free) {
		if strings.Contains(tl.Description, "shop") {
			t.Errorf("%s keeps the limit of another caller", tl.Name)
		}
	}
	for id, want := range map[*identity.Identity]any{id: "shop", free: nil} {
		out, err := reg.Call(context.Background(), id, "whoami", nil)
		if m, _ := out.(map[string]any); err != nil || m["project"] != want {
			t.Errorf("whoami: %v, %v; want project %v", out, err, want)
		}
	}
}

// backend is a catalyst-api that holds one Application's parameters.
type backend struct {
	parameters, etag string // of the committed read
	status           int    // of the update
	answer           string
	sent             []string // METHOD path?query [If-Match] body
	host             string
}

func (b *backend) client() *catalystapi.Client {
	return catalystapi.New("https://console.example.test").WithTenantHost("console.acme.example.test").
		WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := []byte{}
			if r.Body != nil {
				body, _ = io.ReadAll(r.Body)
			}
			b.sent = append(b.sent, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" ["+r.Header.Get("If-Match")+"] "+string(body)))
			b.host = r.Header.Get("X-Tenant-Host")
			if r.Method == http.MethodGet {
				resp := jsonResp(http.StatusOK, `{"kind":"Application","name":"web","namespace":"acme","parameters":`+b.parameters+`}`)
				if b.etag != "" {
					resp.Header.Set("ETag", b.etag)
				}
				return resp, nil
			}
			return jsonResp(b.status, b.answer), nil
		})})
}

func (b *backend) update(t *testing.T, args string) (any, error) {
	t.Helper()
	return b.call(t, "update_application", args)
}

func (b *backend) call(t *testing.T, tool, args string) (any, error) {
	t.Helper()
	id, err := resolveProject(t, true, "shop")
	if err != nil {
		t.Fatal(err)
	}
	return NewRegistry(b.client()).Call(context.Background(), id, tool, []byte(args))
}

// TestUpdateApplicationSends: the parameters given are merged into those in
// Git and sent whole, on condition of the revision they were read at; a change
// of the version alone sends no parameters.
func TestUpdateApplicationSends(t *testing.T) {
	const apps = "/api/v1/org/applications/web"
	for _, c := range []struct {
		name, args string
		want       []string
	}{
		{"the version", `{"name":"web","version":" 1.2.4 "}`, []string{`PUT ` + apps + ` [] {"version":"1.2.4"}`}},
		{
			"a merge", `{"name":"web","parameters":{"replicas":3,"db":{"size":"20Gi"},"old":null,"hosts":["b"]}}`,
			[]string{`GET ` + apps + `?committed=true []`, `PUT ` + apps + ` ["r1"] {"parameters":{"db":{"name":"shop","size":"20Gi"},"domain":"a.example","hosts":["b"],"id":12345678901234567890,"replicas":3}}`},
		},
		{
			"both", `{"name":"web","version":"1.2.4","parameters":{"replicas":3,"db":null,"domain":null,"old":null,"hosts":null,"id":null}}`,
			[]string{`GET ` + apps + `?committed=true []`, `PUT ` + apps + ` ["r1"] {"version":"1.2.4","parameters":{"replicas":3}}`},
		},
		{
			"the last ones removed", `{"name":"web","parameters":{"db":null,"domain":null,"old":null,"hosts":null,"id":null,"replicas":null}}`,
			[]string{`GET ` + apps + `?committed=true []`, `PUT ` + apps + ` ["r1"] {"parameters":{}}`},
		},
	} {
		b := &backend{etag: `"r1"`, status: http.StatusOK, answer: `{"kind":"Application","name":"web"}`,
			parameters: `{"domain":"a.example","replicas":1,"id":12345678901234567890,"db":{"name":"shop","size":"10Gi"},"old":true,"hosts":["a","c"]}`}
		out, err := b.update(t, c.args)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if strings.Join(b.sent, "\n") != strings.Join(c.want, "\n") || b.host != "console.acme.example.test" {
			t.Errorf("%s: sent\n%s\nwant\n%s\nhost %s", c.name, strings.Join(b.sent, "\n"), strings.Join(c.want, "\n"), b.host)
		}
		if m, _ := out.(map[string]any); m["name"] != "web" {
			t.Errorf("%s: result %v", c.name, out)
		}
	}
}

// TestUpdateApplicationAnswers: a change that is committed and not yet applied
// says so; a refusal of the catalyst-api comes back with its status and its
// own words.
func TestUpdateApplicationAnswers(t *testing.T) {
	b := &backend{status: http.StatusAccepted, answer: `{"changeId":"c1","commit":"abc","state":"committed","targets":[]}`}
	out, err := b.update(t, `{"name":"web","version":"1.2.4"}`)
	if m, _ := out.(map[string]any); err != nil || m["result"] != "committed; not yet applied" || m["changeId"] != "c1" {
		t.Errorf("a pending change: %v, %v", out, err)
	}
	b = &backend{status: http.StatusForbidden, answer: `{"error":"outside-project","detail":"Application \"wiki\" does not belong to project \"shop\""}`}
	var refused *catalystapi.APIError
	if _, err := b.update(t, `{"name":"wiki","version":"1.2.4"}`); !errors.As(err, &refused) || refused.Status != http.StatusForbidden || !strings.Contains(err.Error(), "does not belong to project") {
		t.Errorf("a sibling's Application: %v", err)
	}
	// The list of what the agent may set arrives whole.
	b.answer = `{"error":"parameter-refused","detail":"an agent may set ` + strings.Repeat("gpu.count (integer), ", 60) + `the.last (any value its schema allows)."}`
	if _, err := b.update(t, `{"name":"web","version":"1.2.4"}`); err == nil || !strings.Contains(err.Error(), "the.last (any value its schema allows)") {
		t.Errorf("a refused parameter: %v", err)
	}
}

// TestUpdateApplicationRefusesTheRequest: a request that is not one change of
// one Application is refused here, before anything is sent; parameters that
// came without a revision are never written back.
func TestUpdateApplicationRefusesTheRequest(t *testing.T) {
	for name, args := range map[string]string{
		"no name":                     `{"version":"1.2.4"}`,
		"a name that is a path":       `{"name":"web/../wiki","version":"1.2.4"}`,
		"a name in another case":      `{"name":"Web","version":"1.2.4"}`,
		"a name with a query":         `{"name":"web?force=true","version":"1.2.4"}`,
		"nothing to change":           `{"name":"web"}`,
		"empty parameters":            `{"name":"web","parameters":{}}`,
		"a field the tool lacks":      `{"name":"web","version":"1.2.4","project":"wiki"}`,
		"labels":                      `{"name":"web","version":"1.2.4","labels":{"catalyst.openova.io/project":"wiki"}}`,
		"two values":                  `{"name":"web","version":"1.2.4"}{"name":"wiki","version":"1.2.4"}`,
		"parameters of another shape": `{"name":"web","parameters":["replicas"]}`,
	} {
		b := &backend{status: http.StatusOK, answer: `{}`}
		if out, err := b.update(t, args); err == nil || len(b.sent) != 0 {
			t.Errorf("%s: %v, %v, sent %v; want an error and nothing sent", name, out, err, b.sent)
		}
	}
	b := &backend{parameters: `{"replicas":1}`, status: http.StatusOK, answer: `{}`}
	if _, err := b.update(t, `{"name":"web","parameters":{"replicas":2}}`); err == nil || len(b.sent) != 1 {
		t.Errorf("without a revision: %v, sent %v; want an error after the read", err, b.sent)
	}
}

// TestRemoveStagedApplication: the tool sends one DELETE of the name and
// nothing else, says when the removal is not applied yet, and passes a refusal
// on in the catalyst-api's words; a name that is a path, and any other
// argument, is refused before anything is sent.
func TestRemoveStagedApplication(t *testing.T) {
	const tool = "remove_staged_application"
	b := &backend{status: http.StatusAccepted, answer: `{"changeId":"c1","commit":"abc","state":"committed","targets":[]}`}
	out, err := b.call(t, tool, `{"name":"web"}`)
	if m, _ := out.(map[string]any); err != nil || m["result"] != "committed; not yet applied" {
		t.Errorf("a pending removal: %v, %v", out, err)
	}
	if want := "DELETE /api/v1/org/applications/web []"; strings.Join(b.sent, "\n") != want || b.host != "console.acme.example.test" {
		t.Errorf("sent %q to %s, want %q", b.sent, b.host, want)
	}
	b = &backend{status: http.StatusForbidden, answer: `{"error":"not-staged","detail":"Application \"wiki\" is not one that this agent staged"}`}
	var refused *catalystapi.APIError
	if _, err := b.call(t, tool, `{"name":"wiki"}`); !errors.As(err, &refused) || refused.Status != http.StatusForbidden || !strings.Contains(err.Error(), "is not one that this agent staged") {
		t.Errorf("an Application of another: %v", err)
	}
	for name, args := range map[string]string{
		"nothing": ``, "no name": `{}`, "an empty name": `{"name":""}`, "a path": `{"name":"web/../wiki"}`, "an encoded path": `{"name":"web%2F..%2Fwiki"}`,
		"another case": `{"name":"Web"}`, "a query": `{"name":"web?namespace=globex"}`, "a line break": `{"name":"web\n"}`, "a wildcard": `{"name":"*"}`,
		"two names": `{"name":["web","wiki"]}`, "another Organization": `{"name":"web","organization":"globex"}`, "another project": `{"name":"web","project":"wiki"}`,
		"force": `{"name":"web","force":true}`, "two values": `{"name":"web"}{"name":"wiki"}`,
	} {
		b := &backend{status: http.StatusOK, answer: `{}`}
		if out, err := b.call(t, tool, args); err == nil || len(b.sent) != 0 {
			t.Errorf("%s: %v, %v, sent %v; want an error and nothing sent", name, out, err, b.sent)
		}
	}
}

// TestListApplicationsShowsTheProject: the agent sees which Applications
// belong to a project.
func TestListApplicationsShowsTheProject(t *testing.T) {
	api := catalystapi.New("https://console.example.test").WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResp(http.StatusOK, `{"apps":[{"id":"web","instance":true,"project":"shop"},{"id":"old","instance":true}]}`), nil
	})})
	got, err := api.ListApplicationsOrg(context.Background(), "b")
	if err != nil || len(got.Items) != 2 || got.Items[0].Project != "shop" || got.Items[1].Project != "" {
		t.Fatalf("%+v, %v", got, err)
	}
}

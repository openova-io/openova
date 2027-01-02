package agenttoken

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
)

// projectCallers is the list with one entry of testCaller, limited to project
// when it is not "".
func projectCallers(project string) string {
	limit := ""
	if project != "" {
		limit = `, "project": "` + project + `"`
	}
	return `[{"caller": "` + testCaller + `", "organizations": ["acme"], "maxTier": "developer", "agents": ["correlator"]` + limit + `}]`
}

// projectBody asks for a token that acts for ana; project is the JSON value of
// the field project, "" for a request without the field.
func projectBody(project string) string {
	body := strings.TrimSuffix(actingBody("ana@acme.example"), "}")
	if project != "" {
		body += `, "project": ` + project
	}
	return body + "}"
}

// TestProjectOfTheIssuedToken: the entry's project limits every token of its
// caller, also one whose request names no project, and a request cannot name
// another; an entry without a project takes the limit of the request; a token
// without a limit has the claims it always had. The audit event names the
// project.
func TestProjectOfTheIssuedToken(t *testing.T) {
	for _, c := range []struct {
		name, entry, asked string
		status             int
		claim              any
	}{
		{"no limit", "", "", 200, nil},
		{"the request's limit", "", `"shop"`, 200, "shop"},
		{"the entry's limit, not asked for", "shop", "", 200, "shop"},
		{"the entry's limit, asked for", "shop", `"shop"`, 200, "shop"},
		{"another project than the entry's", "shop", `"wiki"`, 403, nil},
		{"an empty project", "", `""`, 422, nil},
		{"an empty project under a limited entry", "shop", `""`, 422, nil},
		{"project null", "", `null`, 422, nil},
		{"project null under a limited entry", "shop", `null`, 422, nil},
		{"a project that is no string", "", `["shop"]`, 422, nil},
		{"another case", "shop", `"Shop"`, 422, nil},
		{"a letter that looks the same", "shop", `"shоp"`, 422, nil}, // a Cyrillic o
		{"a trailing newline", "shop", `"shop\n"`, 422, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newActingFixture(t, acmeRoster())
			t.Setenv(CallersEnv, projectCallers(c.entry))
			code, out := issue(t, f.tokens, "projected", projectBody(c.asked))
			if code != c.status {
				t.Fatalf("issue = %d %v, want %d", code, out, c.status)
			}
			events := f.bus.List("", func(t string) bool { return t == AuditType }, 0)
			if code != 200 {
				if want := map[int]string{403: "caller-not-allowed", 422: "invalid-request"}[code]; out["error"] != want || out["token"] != "" || len(events) != 0 {
					t.Fatalf("%v, %d audit events; want %s, no token and no event", out, len(events), want)
				}
				return
			}
			claims := segment(t, out["token"], 1)
			if claims["project"] != c.claim {
				t.Fatalf("claim project = %v, want %v", claims["project"], c.claim)
			}
			if _, has := claims["project"]; has != (c.claim != nil) {
				t.Fatalf("claim keys %s", keysOf(claims))
			}
			if want := fmt.Sprintf(" project=%v", c.claim); len(events) != 1 || strings.Contains(events[0].Detail, " project=") != (c.claim != nil) || (c.claim != nil && !strings.HasSuffix(events[0].Detail, want)) {
				t.Fatalf("audit events %+v", events)
			}
		})
	}
}

// TestCallersWithAProject: the key project of an entry is optional, and an
// entry that has it names a project: anything else refuses the whole list, so
// that a limit written wrong never becomes no limit.
func TestCallersWithAProject(t *testing.T) {
	got, err := ParseCallers(projectCallers("shop"))
	if err != nil || len(got) != 1 || got[0].Project != "shop" {
		t.Fatalf("%+v, %v", got, err)
	}
	for _, bad := range []string{`""`, `null`, `" shop"`, `"Shop"`, `"shоp"`, `"*"`, `"{organization}"`, `1`, `["shop"]`} {
		list := strings.Replace(projectCallers("shop"), `"shop"`, bad, 1)
		if got, err := ParseCallers(list); err == nil {
			t.Errorf("project %s: accepted as %+v", bad, got)
		}
	}
	f := newActingFixture(t, acmeRoster())
	t.Setenv(CallersEnv, strings.Replace(projectCallers("shop"), `"shop"`, `""`, 1))
	if code, out := issue(t, f.tokens, "projected", projectBody("")); code != http.StatusServiceUnavailable || out["error"] != "agent-tokens-misconfigured" {
		t.Errorf("an entry with an empty project issues: %d %v", code, out)
	}
}

// TestRestrictProject: a token limited to a project and acting for an admin
// creates Applications, changes one and asks for the removal of one, and
// nothing else that changes state; without the limit the change and the removal
// of an Application stay shut; a limit that
// names no project, or one without an acting person, changes nothing. Reads
// stay open for all of them.
func TestRestrictProject(t *testing.T) {
	const apps = "/api/v1/org/applications"
	claims := func(person bool, limit auth.ProjectLimit) *auth.Claims {
		c := &auth.Claims{Typ: "agent", Tier: "developer", Org: "acme", Audience: []string{AudienceAPI}, Project: limit}
		if person {
			c.ActingPerson = &auth.ActingPerson{Email: "ana@acme.example", Tier: "admin"}
		}
		return c
	}
	shop := auth.ProjectLimit{Set: true, Name: "shop"}
	for _, c := range []struct {
		name         string
		claims       *auth.Claims
		method, path string
		status       int
	}{
		{"limited creates", claims(true, shop), http.MethodPost, apps, 200},
		{"limited changes one", claims(true, shop), http.MethodPut, apps + "/web", 200},
		{"limited reads", claims(true, shop), http.MethodGet, apps + "/web", 200},
		{"limited removes one", claims(true, shop), http.MethodDelete, apps + "/web", 200},
		{"limited removes the collection", claims(true, shop), http.MethodDelete, apps, 403},
		{"limited removes with a trailing slash", claims(true, shop), http.MethodDelete, apps + "/web/", 403},
		{"limited removes a sub-resource", claims(true, shop), http.MethodDelete, apps + "/web/status", 403},
		{"limited removes a name with an encoded slash", claims(true, shop), http.MethodDelete, apps + "/web%2F..%2Fwiki", 403},
		{"limited removes above the collection", claims(true, shop), http.MethodDelete, apps + "/../environments/web", 403},
		{"limited removes a wildcard", claims(true, shop), http.MethodDelete, apps + "/*", 403},
		{"limited removes two names", claims(true, shop), http.MethodDelete, apps + "/web,wiki", 403},
		{"limited removes a file's name", claims(true, shop), http.MethodDelete, apps + "/web.yaml", 403},
		{"limited removes a name with a newline", claims(true, shop), http.MethodDelete, apps + "/web%0Awiki", 403},
		{"limited removes by the Sovereign's route", claims(true, shop), http.MethodDelete, "/api/v1/sovereigns/29b7e14918178f7e/applications/web", 403},
		{"limited removes an Organization", claims(true, shop), http.MethodDelete, "/api/v1/org", 403},
		{"limited without a person removes one", claims(false, shop), http.MethodDelete, apps + "/web", 403},
		{"no limit removes one", claims(true, auth.ProjectLimit{}), http.MethodDelete, apps + "/web", 403},
		{"no limit and no person removes one", claims(false, auth.ProjectLimit{}), http.MethodDelete, apps + "/web", 403},
		{"an empty limit removes one", claims(true, auth.ProjectLimit{Set: true}), http.MethodDelete, apps + "/web", 403},
		{"a malformed limit removes one", claims(true, auth.ProjectLimit{Set: true, Name: "Shop"}), http.MethodDelete, apps + "/web", 403},
		{"limited changes a sub-resource", claims(true, shop), http.MethodPut, apps + "/web/status", 403},
		{"limited previews", claims(true, shop), http.MethodPost, apps + "/web/upgrade/preview", 403},
		{"limited, a name in another case", claims(true, shop), http.MethodPut, apps + "/Web", 403},
		{"limited, an encoded slash", claims(true, shop), http.MethodPut, apps + "/web%2Fx", 403},
		{"limited, a trailing newline", claims(true, shop), http.MethodPut, apps + "/web%0A", 403},
		{"limited proposes", claims(true, shop), http.MethodPost, "/api/v1/org/change-proposals", 403},
		{"limited without a person proposes", claims(false, shop), http.MethodPost, "/api/v1/org/change-proposals", 403},
		{"limited requests a machine test", claims(false, shop), http.MethodPost, "/api/v1/org/machine-test-runs", 403},
		{"limited without a person creates", claims(false, shop), http.MethodPost, apps, 403},
		{"limited without a person changes one", claims(false, shop), http.MethodPut, apps + "/web", 403},
		{"no limit creates", claims(true, auth.ProjectLimit{}), http.MethodPost, apps, 200},
		{"no limit changes one", claims(true, auth.ProjectLimit{}), http.MethodPut, apps + "/web", 403},
		{"no limit proposes", claims(false, auth.ProjectLimit{}), http.MethodPost, "/api/v1/org/change-proposals", 200},
		{"an empty limit creates", claims(true, auth.ProjectLimit{Set: true}), http.MethodPost, apps, 403},
		{"an empty limit changes one", claims(true, auth.ProjectLimit{Set: true}), http.MethodPut, apps + "/web", 403},
		{"an empty limit proposes", claims(false, auth.ProjectLimit{Set: true}), http.MethodPost, "/api/v1/org/change-proposals", 403},
		{"a malformed limit creates", claims(true, auth.ProjectLimit{Set: true, Name: "Shop"}), http.MethodPost, apps, 403},
		{"a malformed limit reads", claims(true, auth.ProjectLimit{Set: true, Name: "Shop"}), http.MethodGet, apps, 200},
	} {
		if code, reached := restricted(c.claims, c.method, c.path); code != c.status || reached != (c.status == 200) {
			t.Errorf("%s: %d reached=%v, want %d", c.name, code, reached, c.status)
		}
	}
}

// TestProjectThroughTheSessionChain: the limit of an issued token survives the
// session check, and an expired token of the same project gets nowhere.
func TestProjectThroughTheSessionChain(t *testing.T) {
	f := newActingFixture(t, acmeRoster())
	t.Setenv(CallersEnv, projectCallers("shop"))
	_, fresh := issue(t, f.tokens, "projected", projectBody(""))
	f.tokens.now = func() time.Time { return time.Now().Add(-3 * time.Hour) }
	_, expired := issue(t, f.tokens, "projected", projectBody(""))
	pub, _ := f.signer.PublicRSAKey()
	cfg := &auth.Config{LocalPublicKey: pub, LocalKeyID: f.signer.KeyID(), LocalIssuer: "https://console." + testFQDN}
	var seen *auth.Claims
	chain := auth.RequireSession(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))((&handler.Handler{}).OrgScopeGuard(restrictBy(acmeRoster(), nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = auth.ClaimsFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))))
	for _, c := range []struct {
		name, token, method, path string
		status                    int
	}{
		{"expired", expired["token"], http.MethodPut, "/api/v1/org/applications/web", http.StatusUnauthorized},
		{"expired", expired["token"], http.MethodPost, "/api/v1/org/applications", http.StatusUnauthorized},
		{"expired", expired["token"], http.MethodDelete, "/api/v1/org/applications/web", http.StatusUnauthorized},
		{"fresh", fresh["token"], http.MethodDelete, "/api/v1/sovereigns/29b7e14918178f7e/applications/web", http.StatusForbidden},
		{"fresh", fresh["token"], http.MethodPut, "/api/v1/sovereigns/29b7e14918178f7e/applications/web", http.StatusForbidden},
		{"fresh", fresh["token"], http.MethodDelete, "/api/v1/org/applications/web", http.StatusOK},
		{"fresh", fresh["token"], http.MethodPut, "/api/v1/org/applications/web", http.StatusOK},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Header.Set("Authorization", "Bearer "+c.token)
		rec := httptest.NewRecorder()
		chain.ServeHTTP(rec, req)
		if c.token == "" || rec.Code != c.status || (rec.Code != http.StatusOK && seen != nil) {
			t.Errorf("%s %s %s: %d %s, want %d", c.name, c.method, c.path, rec.Code, rec.Body, c.status)
		}
	}
	if want := (auth.ProjectLimit{Set: true, Name: "shop"}); seen == nil || seen.Project != want || !ActsForAdmin(seen) {
		t.Fatalf("the claims after the session check: %+v", seen)
	}
}

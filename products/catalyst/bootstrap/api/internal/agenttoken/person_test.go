package agenttoken

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgenvironment"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
)

const orgApplications = "/api/v1/org/applications"

// keptEvents is an audit stream that takes every event, or none.
type keptEvents struct{ err error }

func (k keptEvents) Publish(context.Context, audit.Event) error { return k.err }

func actingFor(org, person string) *auth.Claims {
	return &auth.Claims{Typ: "agent", Sub: "agent:" + org + "/correlator", Tier: "developer", Org: org, Agent: "correlator", Audience: []string{AudienceAPI},
		TokenID: "jti-1", Environment: org + "-prod", ActingPerson: &auth.ActingPerson{Email: person, Tier: ActingTier}}
}

// ask runs the middleware mw for one request with claims.
func ask(mw func(http.Handler) http.Handler, claims *auth.Claims, method, path string, status int) (int, map[string]string, bool) {
	reached := false
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(status)
	})).ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims)))
	out := map[string]string{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, reached
}

// TestAnAgentHasNoMoreThanItsPersonNow: each token says that its person is an
// admin; the Organization's record says what the person is at this request.
func TestAnAgentHasNoMoreThanItsPersonNow(t *testing.T) {
	unreadable := acmeRoster()
	unreadable.PrependReactor("get", "organizations", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	const not, failed = "acting-person-not-admin", "organization-read-failed"
	for _, c := range []struct {
		name         string
		claims       *auth.Claims
		orgs         Organizations
		read, change int
		code         string
	}{
		{"an admin", actingFor("acme", "ana@acme.example"), organizationsOf(acmeRoster()), 200, 200, ""},
		{"an owner", actingFor("acme", "olu@acme.example"), organizationsOf(acmeRoster()), 200, 200, ""},
		{"now a developer", actingFor("acme", "dev@acme.example"), organizationsOf(acmeRoster()), 200, 403, not},
		{"now a viewer", actingFor("acme", "vic@acme.example"), organizationsOf(acmeRoster()), 200, 403, not},
		{"no longer in the Organization", actingFor("acme", "gone@acme.example"), organizationsOf(acmeRoster()), 403, 403, not},
		{"an admin of another Organization", actingFor("acme", "gil@globex.example"), organizationsOf(acmeRoster()), 403, 403, not},
		{"a token of another Organization", actingFor("globex", "ana@acme.example"), organizationsOf(acmeRoster()), 403, 403, not},
		{"the Organization is gone", actingFor("initech", "ana@acme.example"), organizationsOf(acmeRoster()), 403, 403, not},
		{"a person without an address", actingFor("acme", ""), organizationsOf(acmeRoster()), 403, 403, not},
		{"the record cannot be read", actingFor("acme", "ana@acme.example"), organizationsOf(unreadable), 503, 503, failed},
		{"no client", actingFor("acme", "ana@acme.example"), func() (dynamic.Interface, error) { return nil, errors.New("not in a cluster") }, 503, 503, failed},
		{"nothing reads Organizations", actingFor("acme", "ana@acme.example"), nil, 503, 503, failed},
	} {
		mw := Restrict(c.orgs, nil, func(*http.Request) string { return "dep" }, nil)
		for method, want := range map[string]int{http.MethodGet: c.read, http.MethodPost: c.change} {
			code, out, reached := ask(mw, c.claims, method, orgApplications, http.StatusOK)
			if code != want || reached != (want == 200) || (want != 200 && out["error"] != c.code) {
				t.Errorf("%s: %s %d %v reached=%v, want %d %s", c.name, method, code, out, reached, want, c.code)
			}
		}
	}
}

// TestALoweredPersonStopsAnIssuedToken: a real token, through the session check,
// changes something while its person is an admin and nothing from the first
// request after the person's role is lowered; when the person is taken out it
// does not read either.
func TestALoweredPersonStopsAnIssuedToken(t *testing.T) {
	dyn := acmeRoster()
	f := newActingFixture(t, dyn)
	_, out := issue(t, f.tokens, "projected", actingBody("ana@acme.example"))
	pub, _ := f.signer.PublicRSAKey()
	cfg := &auth.Config{LocalPublicKey: pub, LocalKeyID: f.signer.KeyID(), LocalIssuer: "https://console." + testFQDN}
	chain := auth.RequireSession(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))((&handler.Handler{}).OrgScopeGuard(restrictBy(dyn, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))))
	for _, step := range []struct {
		people       []string
		read, change int
	}{
		{[]string{"ana@acme.example", "admin"}, 200, 200},
		{[]string{"ana@acme.example", "viewer"}, 200, 403},
		{[]string{"olu@acme.example", "owner"}, 403, 403},
	} {
		if _, err := dyn.Resource(orgroster.Resource).Update(context.Background(), organization("acme", step.people...), metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		for method, want := range map[string]int{http.MethodGet: step.read, http.MethodPost: step.change} {
			req := httptest.NewRequest(method, orgApplications, nil)
			req.Header.Set("Authorization", "Bearer "+out["token"])
			rec := httptest.NewRecorder()
			chain.ServeHTTP(rec, req)
			if rec.Code != want || (want != 200 && !strings.Contains(rec.Body.String(), "acting-person-not-admin")) {
				t.Errorf("%v: %s %d %s, want %d", step.people, method, rec.Code, rec.Body, want)
			}
		}
	}
}

// TestTheAuditTrailNamesTheToken: the identifier in the event of the issue is
// that of the token, and the events of a change made with it, the intent and
// the result, carry the same one with the agent and the person. A change that
// cannot be recorded is not made.
func TestTheAuditTrailNamesTheToken(t *testing.T) {
	f := newActingFixture(t, acmeRoster())
	_, out := issue(t, f.tokens, "projected", actingBody("ana@acme.example"))
	jti, _ := segment(t, out["token"], 1)["jti"].(string)
	want := audit.Agent{Name: "agent:acme/correlator", ActingPerson: "ana@acme.example", TokenID: jti, Environment: "acme-prod"}
	if events := f.bus.List("", nil, 0); jti == "" || len(events) != 1 || events[0].Agent != want {
		t.Fatalf("the event of the issue %+v, want the agent %+v", events, want)
	}

	person := actingFor("acme", "ana@acme.example")
	alone := actingFor("acme", "")
	alone.ActingPerson, alone.Environment = nil, ""
	for _, c := range []struct {
		name   string
		claims *auth.Claims
		path   string
		status int
		result string
		person string
	}{
		{"an install", person, orgApplications, http.StatusCreated, "ok", "ana@acme.example"},
		{"an install the route refuses", person, orgApplications, http.StatusConflict, "error", "ana@acme.example"},
		{"a change proposal", alone, "/api/v1/org/change-proposals", http.StatusCreated, "ok", ""},
		{"a machine test", alone, "/api/v1/org/machine-test-runs", http.StatusAccepted, "ok", ""},
	} {
		bus := audit.NewBus(audit.BusConfig{Publisher: keptEvents{}})
		if code, body, _ := ask(restrictBy(acmeRoster(), bus), c.claims, http.MethodPost, c.path, c.status); code != c.status {
			t.Fatalf("%s: %d %v", c.name, code, body)
		}
		events := bus.List("", nil, 0) // the newest first
		if len(events) != 2 || events[0].Phase != audit.PhaseResult || events[0].Result != c.result || events[1].Phase != audit.PhaseIntent {
			t.Fatalf("%s: events %+v, want an intent and the result %s", c.name, events, c.result)
		}
		for _, ev := range events {
			if ev.TokenID != "jti-1" || ev.Name != "agent:acme/correlator" || ev.ActingPerson != c.person || ev.AuditType != "operation-agent-change" || ev.SovereignID != "dep" || !strings.Contains(ev.Detail, "POST "+c.path+" organization=acme") {
				t.Errorf("%s: event %+v", c.name, ev)
			}
		}
		if raw, _ := json.Marshal(events[0]); !strings.Contains(string(raw), `"tokenId":"jti-1"`) || !strings.Contains(string(raw), `"agent":"agent:acme/correlator"`) {
			t.Errorf("%s: the event on the stream is %s", c.name, raw)
		}
		down := audit.NewBus(audit.BusConfig{Publisher: keptEvents{errors.New("no stream")}})
		if code, body, reached := ask(restrictBy(acmeRoster(), down), c.claims, http.MethodPost, c.path, c.status); code != http.StatusServiceUnavailable || body["error"] != "audit-unavailable" || reached {
			t.Errorf("%s without a stream: %d %v reached=%v, want 503 and no change", c.name, code, body, reached)
		}
	}
}

// TestEnvironmentOfTheIssuedToken: a token of an acting person names the
// Environment asked for, else the Organization's single one of its default type;
// one that the Organization does not have is refused; without a single one the
// token names none.
func TestEnvironmentOfTheIssuedToken(t *testing.T) {
	acme := organization("acme", "ana@acme.example", "admin")
	acme.Object["spec"].(map[string]any)["defaultEnvironmentType"] = "prod"
	prod, dev, other := environment("acme-prod", "acme", "prod"), environment("acme-dev", "acme", "dev"), environment("globex-prod", "globex", "prod")
	acting := actingBody("ana@acme.example")
	for _, c := range []struct {
		name    string
		objects []k8sruntime.Object
		body    string
		asked   string
		status  int
		want    any // the claim, or the error's code
	}{
		{"the default", []k8sruntime.Object{prod, dev, other}, acting, "", 200, "acme-prod"},
		{"the one asked for", []k8sruntime.Object{prod, dev, other}, acting, `"acme-dev"`, 200, "acme-dev"},
		{"another Organization's", []k8sruntime.Object{prod, dev, other}, acting, `"globex-prod"`, 422, "environment-not-found"},
		{"one that is not there", []k8sruntime.Object{prod}, acting, `"acme-test"`, 422, "environment-not-found"},
		{"a malformed one", []k8sruntime.Object{prod}, acting, `"Acme Prod"`, 422, "invalid-request"},
		{"none of the default type", []k8sruntime.Object{dev, other}, acting, "", 200, nil},
		{"two of the default type", []k8sruntime.Object{prod, environment("acme-live", "acme", "prod")}, acting, "", 200, nil},
		{"no acting person", []k8sruntime.Object{prod}, `{"organization": "acme", "agent": "correlator", "tier": "developer"}`, "", 200, nil},
	} {
		f := newActingFixture(t, rosterCluster(append(c.objects, acme)...))
		body := c.body
		if c.asked != "" {
			body = strings.TrimSuffix(body, "}") + `, "environment": ` + c.asked + "}"
		}
		code, out := issue(t, f.tokens, "projected", body)
		got := any(out["error"])
		if code == 200 {
			got = segment(t, out["token"], 1)["environment"]
		}
		if code != c.status || got != c.want {
			t.Errorf("%s: %d %v, want %d %v", c.name, code, got, c.status, c.want)
		}
	}
	dyn := acmeRoster()
	dyn.PrependReactor("list", orgenvironment.Resource.Resource, func(clienttesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	if code, out := issue(t, newActingFixture(t, dyn).tokens, "projected", acting); code != http.StatusBadGateway || out["error"] != "organization-read-failed" {
		t.Errorf("the Environments cannot be read: %d %v, want 502 organization-read-failed", code, out)
	}
}

// TestStandingFollowsThePerson: the question a service asks with the agent's
// own token, through the chain of the routes. One token, valid for its whole
// life; the Organization's record at each question decides, and every refusal
// is one line in the log with the token's identifier, never the token.
func TestStandingFollowsThePerson(t *testing.T) {
	dyn := acmeRoster()
	fails := false
	dyn.PrependReactor("get", "organizations", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
		return fails, nil, errors.New("connection refused")
	})
	f := newActingFixture(t, dyn)
	_, out := issue(t, f.tokens, "projected", actingBody("ana@acme.example"))
	jti, _ := segment(t, out["token"], 1)["jti"].(string)
	pub, _ := f.signer.PublicRSAKey()
	cfg := &auth.Config{LocalPublicKey: pub, LocalKeyID: f.signer.KeyID(), LocalIssuer: "https://console." + testFQDN}
	var lines bytes.Buffer
	restrict := Restrict(organizationsOf(dyn), nil, func(*http.Request) string { return "dep" }, slog.New(slog.NewTextHandler(&lines, nil)))
	chain := auth.RequireSession(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))((&handler.Handler{}).OrgScopeGuard(restrict(http.HandlerFunc(HandleStanding))))
	for _, step := range []struct {
		name   string
		people []string
		fails  bool
		status int
		code   string
	}{
		{"an admin", []string{"ana@acme.example", "admin"}, false, 200, ""},
		{"lowered to developer", []string{"ana@acme.example", "developer"}, false, 403, "acting-person-not-admin"},
		{"an owner", []string{"ana@acme.example", "owner"}, false, 200, ""},
		{"the record cannot be read", nil, true, 503, "organization-read-failed"},
		{"removed", []string{"olu@acme.example", "owner"}, false, 403, "acting-person-not-admin"},
	} {
		fails = step.fails
		if step.people != nil {
			if _, err := dyn.Resource(orgroster.Resource).Update(context.Background(), organization("acme", step.people...), metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		lines.Reset()
		req := httptest.NewRequest(http.MethodGet, StandingPath, nil)
		req.Header.Set("Authorization", "Bearer "+out["token"])
		rec := httptest.NewRecorder()
		chain.ServeHTTP(rec, req)
		if rec.Code != step.status || !strings.Contains(rec.Body.String(), step.code) || (step.status == 200) != strings.Contains(rec.Body.String(), `"stands":true`) {
			t.Errorf("%s: %d %s, want %d %s", step.name, rec.Code, rec.Body, step.status, step.code)
		}
		log := lines.String()
		if step.status == 200 {
			if log != "" {
				t.Errorf("%s: the log %q, want none", step.name, log)
			}
			continue
		}
		if strings.Count(log, "\n") != 1 || jti == "" || !strings.Contains(log, "tokenId="+jti) || !strings.Contains(log, "code="+step.code) ||
			!strings.Contains(log, "actingPerson=ana@acme.example") || strings.Contains(log, out["token"]) {
			t.Errorf("%s: the log %q, want one line with the token's identifier", step.name, log)
		}
	}
}

// TestStandingIsOfAgentTokensOnly: a token without a person stands, a person's
// session has no standing.
func TestStandingIsOfAgentTokensOnly(t *testing.T) {
	alone := actingFor("acme", "")
	alone.ActingPerson = nil
	for _, c := range []struct {
		name   string
		claims *auth.Claims
		status int
	}{
		{"an agent without a person", alone, 200},
		{"a person's session", &auth.Claims{Sub: "ana", Org: "acme", Tier: "admin"}, 403},
		{"no session", nil, 403},
	} {
		req := httptest.NewRequest(http.MethodGet, StandingPath, nil)
		if c.claims != nil {
			req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, c.claims))
		}
		rec := httptest.NewRecorder()
		restrictBy(acmeRoster(), nil)(http.HandlerFunc(HandleStanding)).ServeHTTP(rec, req)
		if rec.Code != c.status {
			t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.status)
		}
	}
}

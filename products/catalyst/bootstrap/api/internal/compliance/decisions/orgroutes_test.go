package decisions

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// orgRig is the rig with the namespace beta of the Organization beta beside
// acme, a decision of each requested on the routes of the Sovereign and
// applied, and the routes of the Organization, whose Organization is the
// header X-Test-Organization (the API takes it from the session).
func orgRig(t *testing.T) (rg *rig, om chi.Router, acme, beta string) {
	t.Helper()
	rg = newRig(t, nil)
	rg.st.put("c1", "namespace",
		object(t, "kind: Namespace\nmetadata: {name: acme, labels: {catalyst.openova.io/organization: acme}}\n"),
		object(t, "kind: Namespace\nmetadata: {name: beta, labels: {catalyst.openova.io/organization: beta}}\n"))
	acme = rg.create(userA)
	code, out := rg.call(userA, http.MethodPost, "", with("organization", "beta", "target", map[string]any{"check": "multi-replica-drainability", "namespace": "beta"}))
	if code != http.StatusAccepted {
		t.Fatalf("a request in beta on the routes of the Sovereign: %d %v, want 202", code, out)
	}
	beta = out["targets"].([]any)[0].(map[string]any)["name"].(string)
	da, _ := rg.file("r1", acme)
	db, _ := rg.file("r1", beta)
	if da.Spec.Organization != "acme" || db.Spec.Organization != "beta" {
		t.Fatalf("the decisions are of %q and %q, want acme and beta", da.Spec.Organization, db.Spec.Organization)
	}
	rg.st.put("c1", k8scache.KindComplianceDecision, decisionObject(t, da.Name, da.Spec), decisionObject(t, db.Name, db.Spec))
	om = chi.NewRouter()
	rg.route.RegisterOrg(om, func(r *http.Request) (string, bool) {
		o := r.Header.Get("X-Test-Organization")
		return o, o != ""
	})
	return rg, om, acme, beta
}

// callOrg sends one request under compliance.BaseOrganization as the session
// c on the host of the Organization org ("": a session of no Organization).
func callOrg(t *testing.T, om chi.Router, c *auth.Claims, org, method, path string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(method, compliance.BaseOrganization+"/decisions"+path, bytes.NewReader(b))
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, c))
	if org != "" {
		req.Header.Set("X-Test-Organization", org)
	}
	rec := httptest.NewRecorder()
	om.ServeHTTP(rec, req)
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: HTTP %d, body %q is not a JSON object", method, path, rec.Code, rec.Body.String())
	}
	return rec.Code, out
}

func names(out map[string]any) []string {
	var got []string
	items, _ := out["items"].([]any)
	for _, it := range items {
		got = append(got, it.(map[string]any)["name"].(string))
	}
	sort.Strings(got)
	return got
}

// TestOrgDecisions is the table of the decisions of an Organization: each
// reads and requests its own, and every other answers 403 forbidden-scope
// with a sentence.
func TestOrgDecisions(t *testing.T) {
	rg, om, acme, beta := orgRig(t)
	both := []string{acme, beta}
	sort.Strings(both)
	if code, out := rg.call(userA, http.MethodGet, "", nil); code != 200 || strings.Join(names(out), " ") != strings.Join(both, " ") {
		t.Fatalf("the Sovereign's list: %d %v, want both decisions", code, names(out))
	}
	member := &auth.Claims{Email: "o@example.org", Tier: auth.OrgScopedTier, Org: "acme"}
	refuse := "403 forbidden-scope"
	for _, c := range []struct {
		label     string
		c         *auth.Claims
		org, verb string
		path      string
		body      any
		want      string
	}{
		{"no Organization lists", userA, "", http.MethodGet, "", nil, refuse},
		{"no Organization reads the policy", userA, "", http.MethodGet, "/policy", nil, refuse},
		{"no Organization requests", userA, "", http.MethodPost, "", with("organization", "acme"), refuse},
		{"no Organization withdraws", userA, "", http.MethodPost, "/" + acme + "/revocation", map[string]any{}, refuse},
		{"acme lists", member, "acme", http.MethodGet, "", nil, "200 " + acme},
		{"beta lists", userA, "beta", http.MethodGet, "", nil, "200 " + beta},
		{"acme reads the policy", member, "acme", http.MethodGet, "/policy", nil, "200 c1"},
		{"acme requests in beta", userA, "acme", http.MethodPost, "", with("organization", "beta", "target", map[string]any{"check": "multi-replica-drainability", "namespace": "beta"}), refuse},
		{"acme requests naming acme in beta's namespace", userA, "acme", http.MethodPost, "", with("organization", "acme", "target", map[string]any{"check": "multi-replica-drainability", "namespace": "beta"}), refuse},
		{"beta requests in acme", userA, "beta", http.MethodPost, "", with("organization", "acme"), refuse},
		{"acme withdraws beta's", userA, "acme", http.MethodPost, "/" + beta + "/revocation", map[string]any{}, refuse},
		{"beta withdraws acme's", userA, "beta", http.MethodPost, "/" + acme + "/revocation", map[string]any{}, refuse},
	} {
		code, out := callOrg(t, om, c.c, c.org, c.verb, c.path, c.body)
		got := ""
		switch {
		case code == 200 && out["cluster"] != nil:
			got = "200 " + out["cluster"].(string)
		case code == 200:
			got = "200 " + strings.Join(names(out), " ")
		default:
			got = fmt.Sprintf("%d %v", code, out["error"])
		}
		if got != c.want {
			t.Errorf("%s: %s %v, want %s", c.label, got, out, c.want)
		}
		if code == http.StatusForbidden && (out["message"] == nil || out["message"] == "") {
			t.Errorf("%s: a refusal with no sentence: %v", c.label, out)
		}
	}
	// A session whose Organization is empty or blank lists nothing: never the
	// Sovereign's list of every Organization's decisions.
	for _, raw := range []string{"", " "} {
		empty := chi.NewRouter()
		rg.route.RegisterOrg(empty, func(*http.Request) (string, bool) { return raw, true })
		for _, path := range []string{"", "/policy"} {
			code, out := callOrg(t, empty, member, "", http.MethodGet, path, nil)
			if code != http.StatusForbidden || out["error"] != "forbidden-scope" || out["items"] != nil {
				t.Errorf("GET %q as the Organization %q: %d %v, want 403 forbidden-scope and no list", path, raw, code, out)
			}
		}
	}
	// Each Organization still does what its own host allows.
	if code, out := callOrg(t, om, userA, "acme", http.MethodPost, "/"+acme+"/revocation", map[string]any{"note": "not needed"}); code != http.StatusAccepted {
		t.Errorf("acme withdraws its own: %d %v, want 202", code, out)
	}
	if code, out := callOrg(t, om, userA, "beta", http.MethodPost, "", with("organization", "beta", "target", map[string]any{"check": "multi-replica-drainability", "namespace": "beta", "kind": "Deployment", "name": "worker"})); code != http.StatusAccepted {
		t.Errorf("beta requests inside beta: %d %v, want 202", code, out)
	}
}

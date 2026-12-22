package gatewayfirewall

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// fieldOf is the path of the first field a 422 names.
func fieldOf(body map[string]any) string {
	fields, _ := body["fields"].([]any)
	if len(fields) == 0 {
		return ""
	}
	f, _ := fields[0].(map[string]any)
	p, _ := f["path"].(string)
	return p
}

// TestPutRefusesInOrder starts with every condition broken and repairs one
// per step: each step must answer the refusal of the first condition still
// broken, and nothing is committed before the last step.
func TestPutRefusesInOrder(t *testing.T) {
	e := newEnv(t)
	const gw = "edge"
	// A file of the Gateway exists (a create is refused), a WebApplicationFirewall
	// of the Gateway runs without a file, and the Gateway is not in the cache yet.
	if _, err := intent.SetFirewall(t.Context(), e.d, gwNS, gw, intent.FirewallChoice{Implementation: "coraza", Mode: "detect", Level: 1}, "", intent.Author("seed@example.org"), gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	_, sha := e.committed(gwNS, gw)
	e.cache.remove(strings.ToLower(intent.FirewallKind), gwNS, gw)
	e.handWAF(gwNS, "edge-by-hand", gw)
	base := e.git.commits()
	e.dErr = intent.ErrNotConfigured
	e.cache.unserved[k8scache.KindWebApplicationFirewall] = true
	e.cache.unserved["gateway"] = true
	e.sync["gateway"] = true
	ns, name, body := "Not_A_Label", "Not_A_Label", any(`{"implementation":`)
	who := (*auth.Claims)(nil)
	steps := []struct {
		name   string
		repair func()
		status int
		code   string
	}{
		{"no session", func() {}, http.StatusUnauthorized, "unauthorized"},
		{"no e-mail address", func() { who = noAddress }, http.StatusUnauthorized, "unauthorized"},
		{"agent token", func() { who = agent }, http.StatusForbidden, "agent-refused"},
		{"organization owner", func() { who = orgOwner }, http.StatusForbidden, "organization-session"},
		{"organization admin", func() { who = orgAdmin }, http.StatusForbidden, "organization-session"},
		{"org-admin tier without org", func() { who = orgNoOrg }, http.StatusForbidden, "organization-session"},
		{"operator", func() { who = operator }, http.StatusForbidden, "tier-too-low"},
		{"realm operator", func() { who = realmOp }, http.StatusForbidden, "tier-too-low"},
		{"not configured", func() { who = admin }, http.StatusNotFound, "firewall-not-installed"},
		{"not ready", func() { e.dErr = intent.ErrNotReady }, http.StatusServiceUnavailable, "intent-not-ready"},
		{"dependencies unreadable", func() { e.dErr = errors.New("the configuration cannot be read") }, http.StatusServiceUnavailable, "intent-not-ready"},
		{"Gateway kind not served", func() { e.dErr = nil }, http.StatusNotFound, "firewall-not-installed"},
		{"firewall kind not served", func() { delete(e.cache.unserved, "gateway") }, http.StatusNotFound, "firewall-not-installed"},
		{"cache not synced", func() { delete(e.cache.unserved, k8scache.KindWebApplicationFirewall) }, http.StatusServiceUnavailable, "cache-not-synced"},
		{"namespace not a label", func() { delete(e.sync, "gateway") }, http.StatusNotFound, "gateway-not-found"},
		{"name not a label", func() { ns = gwNS }, http.StatusNotFound, "gateway-not-found"},
		{"malformed body", func() { name = gw }, http.StatusBadRequest, "invalid-body"},
		{"unknown field", func() {
			body = map[string]any{"implementation": "coraza", "mode": "detect", "level": 1, "ruleSet": "x"}
		}, http.StatusBadRequest, "invalid-body"},
		{"implementation outside the definition", func() { body = choice("modsecurity", "detect", 1) }, http.StatusUnprocessableEntity, "schema-invalid"},
		{"no Gateway", func() { body = choice("native", "block", 3) }, http.StatusNotFound, "gateway-not-found"},
		{"firewall by hand", func() { e.gateway(gwNS, gw) }, http.StatusConflict, "firewall-not-in-git"},
		{"create on a file", func() { e.cache.remove(strings.ToLower(intent.FirewallKind), gwNS, "edge-by-hand") }, http.StatusConflict, "conflict"},
	}
	for _, s := range steps {
		s.repair()
		status, _, out := e.do(who, http.MethodPut, ns, name, body)
		if status != s.status || out["error"] != s.code {
			t.Fatalf("%s: %d %v, want %d %s", s.name, status, out, s.status, s.code)
		}
		if n := e.git.commits(); n != base {
			t.Fatalf("%s: %d commits, want none before every check passed", s.name, n-base)
		}
	}
	status, _, out := e.do(who, http.MethodPut, ns, name, body, "If-Match", `"`+sha+`"`)
	if status != http.StatusOK || out["state"] != "applied" || e.git.commits() != base+1 {
		t.Fatalf("the repaired call = %d %v with %d commits, want 200 applied and one commit", status, out, e.git.commits()-base)
	}
}

func TestDeleteRefusesInOrder(t *testing.T) {
	e := newEnv(t)
	put, _, first := e.do(admin, http.MethodPut, gwNS, gwName, choice("coraza", "detect", 1))
	if put != http.StatusOK {
		t.Fatalf("seed: %d %v", put, first)
	}
	base := e.git.commits()
	e.dErr = intent.ErrNotReady
	e.sync[k8scache.KindWebApplicationFirewall] = true
	e.handWAF(gwNS, "public-by-hand", gwName)
	ns, hdr := "-bad", []string{}
	who := (*auth.Claims)(nil)
	steps := []struct {
		name   string
		repair func()
		status int
		code   string
	}{
		{"no session", func() {}, http.StatusUnauthorized, "unauthorized"},
		{"organization developer", func() { who = orgDev }, http.StatusForbidden, "organization-session"},
		{"developer", func() { who = dev }, http.StatusForbidden, "tier-too-low"},
		{"not ready", func() { who = owner }, http.StatusServiceUnavailable, "intent-not-ready"},
		{"cache not synced", func() { e.dErr = nil }, http.StatusServiceUnavailable, "cache-not-synced"},
		{"namespace not a label", func() { delete(e.sync, k8scache.KindWebApplicationFirewall) }, http.StatusNotFound, "gateway-not-found"},
		{"firewall by hand", func() { ns = gwNS }, http.StatusConflict, "firewall-not-in-git"},
		{"no If-Match", func() {
			e.cache.remove(strings.ToLower(intent.FirewallKind), gwNS, "public-by-hand")
		}, http.StatusPreconditionRequired, "if-match-required"},
		{"If-Match absent", func() { hdr = []string{"If-Match", gitwrite.AbsentSHA} }, http.StatusPreconditionRequired, "if-match-required"},
		{"stale If-Match", func() { hdr = []string{"If-Match", `"0000000000000000000000000000000000000000"`} }, http.StatusConflict, "conflict"},
	}
	for _, s := range steps {
		s.repair()
		status, _, out := e.do(who, http.MethodDelete, ns, gwName, nil, hdr...)
		if status != s.status || out["error"] != s.code {
			t.Fatalf("%s: %d %v, want %d %s", s.name, status, out, s.status, s.code)
		}
		if n := e.git.commits(); n != base {
			t.Fatalf("%s: %d commits, want none", s.name, n-base)
		}
		// A removal without a base is answered with the committed file, the
		// base the sovereign-admin confirms the removal on.
		if s.status == http.StatusPreconditionRequired {
			c, _ := out["committed"].(map[string]any)
			if out["currentRevision"] != first["revision"] || c["implementation"] != "coraza" || c["mode"] != "detect" || c["level"] != float64(1) {
				t.Fatalf("%s: %v, want the committed file %v as the base", s.name, out, first["revision"])
			}
		}
	}
	status, h, out := e.do(who, http.MethodDelete, ns, gwName, nil, "If-Match", `W/"`+first["revision"].(string)+`"`)
	if status != http.StatusOK || out["revision"] != gitwrite.AbsentSHA || out["committed"] != nil || h.Get("Catalyst-Change-Id") == "" {
		t.Fatalf("delete = %d %v, want 200 with revision absent and no committed choice", status, out)
	}
	if c, sha := e.committed(gwNS, gwName); sha != "" {
		t.Fatalf("the file stayed: %+v at %s", c, sha)
	}
	if e.git.commits() != base+1 {
		t.Fatalf("%d commits, want one", e.git.commits()-base)
	}
	// Nothing is left to remove.
	if status, _, out := e.do(owner, http.MethodDelete, gwNS, gwName, nil, "If-Match", first["revision"].(string)); status != http.StatusConflict || out["currentRevision"] != gitwrite.AbsentSHA || out["committed"] != nil {
		t.Fatalf("delete of no file = %d %v, want 409 with revision absent", status, out)
	}
	// The console without a base (a reload) sends "absent": no file is the
	// removal done, never a 428 whose base is "absent" again.
	for _, h := range [][]string{nil, {"If-Match", gitwrite.AbsentSHA}} {
		if status, _, out := e.do(owner, http.MethodDelete, gwNS, gwName, nil, h...); status != http.StatusOK || out["noop"] != true || out["state"] != "applied" || e.git.commits() != base+1 {
			t.Fatalf("delete of no file with %v = %d %v, want 200 applied without a commit", h, status, out)
		}
	}
}

// TestRemovalNotPrunedYet: Flux has not pruned a committed removal. A removal
// sent again without a base commits nothing and stays committed, and an add
// is not taken for a firewall written by hand: the object still carries the
// marks of this writer.
func TestRemovalNotPrunedYet(t *testing.T) {
	e := newEnv(t)
	if s, _, out := e.do(admin, http.MethodPut, gwNS, gwName, choice("coraza", "detect", 1)); s != http.StatusOK {
		t.Fatalf("seed: %d %v", s, out)
	}
	_, sha := e.committed(gwNS, gwName)
	e.git.off.Store(true)
	e.d.SyncWait = 50 * time.Millisecond
	if s, _, out := e.do(admin, http.MethodDelete, gwNS, gwName, nil, "If-Match", sha); s != http.StatusAccepted || out["state"] != "committed" || e.git.commits() != 2 {
		t.Fatalf("removal = %d %v, want 202 committed", s, out)
	}
	if s, _, out := e.do(admin, http.MethodDelete, gwNS, gwName, nil, "If-Match", gitwrite.AbsentSHA); s != http.StatusAccepted || out["noop"] != true || out["state"] != "committed" || e.git.commits() != 2 {
		t.Fatalf("removal again without a base = %d %v, want 202 committed without a commit", s, out)
	}
	if s, _, out := e.do(admin, http.MethodPut, gwNS, gwName, choice("native", "block", 2), "If-Match", gitwrite.AbsentSHA); s != http.StatusAccepted || out["state"] != "committed" || e.git.commits() != 3 {
		t.Fatalf("add while the removal is not pruned = %d %v, want 202 committed", s, out)
	}
}

// TestFirewallListErrorIsNotSynced: a cache that cannot list the firewalls
// when the routes look for one written by hand lets no write through.
func TestFirewallListErrorIsNotSynced(t *testing.T) {
	e := newEnv(t)
	calls := 0
	rt := &Routes{
		Deps: func() (intent.Deps, error) { return e.d, nil },
		List: func(cluster, kind string) ([]*unstructured.Unstructured, error) {
			if kind == k8scache.KindWebApplicationFirewall {
				if calls++; calls%2 == 0 { // the second list of each call
					return nil, errors.New("the informer stopped")
				}
			}
			return e.cache.list(cluster, kind)
		},
		Synced: func(string, string) bool { return true },
	}
	r := chi.NewRouter()
	rt.Register(r)
	e.h = r
	for _, m := range []string{http.MethodPut, http.MethodDelete} {
		var body any
		if m == http.MethodPut {
			body = choice("coraza", "detect", 1)
		}
		if s, _, out := e.do(admin, m, gwNS, gwName, body); s != http.StatusServiceUnavailable || out["error"] != "cache-not-synced" {
			t.Errorf("%s = %d %v, want 503 cache-not-synced", m, s, out)
		}
	}
	if e.git.commits() != 0 {
		t.Fatalf("%d commits, want none", e.git.commits())
	}
}

// TestOnlyTheSovereignAdminTierMayWrite: every Organization role is refused,
// whatever its tier, and the admin and owner tiers of the Sovereign pass.
func TestOnlyTheSovereignAdminTierMayWrite(t *testing.T) {
	for _, tc := range []struct {
		who  *auth.Claims
		want int
	}{
		{orgOwner, http.StatusForbidden},
		{orgAdmin, http.StatusForbidden},
		{orgDev, http.StatusForbidden},
		{orgNoOrg, http.StatusForbidden},
		{&auth.Claims{Email: "orgrealm@example.org", Org: "acme", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-owner"}}}, http.StatusForbidden},
		{agent, http.StatusForbidden},
		{operator, http.StatusForbidden},
		{dev, http.StatusForbidden},
		{realmOp, http.StatusForbidden},
		{admin, http.StatusOK},
		{owner, http.StatusOK},
		{realmAdm, http.StatusOK},
		{realmOwn, http.StatusOK},
	} {
		e := newEnv(t)
		status, _, out := e.do(tc.who, http.MethodPut, gwNS, gwName, choice("coraza", "block", 2))
		if status != tc.want {
			t.Errorf("%+v: %d %v, want %d", tc.who, status, out, tc.want)
		}
		if want := map[bool]int{true: 1, false: 0}[tc.want == http.StatusOK]; e.git.commits() != want {
			t.Errorf("%+v: %d commits, want %d", tc.who, e.git.commits(), want)
		}
	}
}

// TestPutNamesTheFieldTheDefinitionRefuses: each value outside the
// definition, or of the wrong type, is refused before a commit naming its field.
func TestPutNamesTheFieldTheDefinitionRefuses(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		body  any
		field string
	}{
		{choice("modsecurity", "detect", 1), "implementation"},
		{choice("", "detect", 1), "implementation"},
		{choice("coraza", "prevent", 1), "mode"},
		{choice("coraza", "", 1), "mode"},
		{choice("coraza", "detect", 0), "level"},
		{choice("coraza", "detect", 5), "level"},
		{map[string]any{"implementation": "coraza", "mode": "detect"}, "level"},
		{map[string]any{"implementation": 1, "mode": "detect", "level": 1}, "implementation"},
		{map[string]any{"implementation": "coraza", "mode": true, "level": 1}, "mode"},
		{map[string]any{"implementation": "coraza", "mode": "detect", "level": 1.5}, "level"},
		{map[string]any{"implementation": "coraza", "mode": "detect", "level": "2"}, "level"},
	} {
		status, _, out := e.do(admin, http.MethodPut, gwNS, gwName, tc.body)
		if status != http.StatusUnprocessableEntity || out["error"] != "schema-invalid" || fieldOf(out) != tc.field {
			t.Errorf("%v: %d %v, want 422 naming %s", tc.body, status, out, tc.field)
		}
	}
	if e.git.commits() != 0 {
		t.Fatalf("%d commits, want none", e.git.commits())
	}
}

// TestEachCallIsOneCommit: an add, a change and a removal are one commit
// each, and a call that changes nothing commits nothing.
func TestEachCallIsOneCommit(t *testing.T) {
	e := newEnv(t)
	status, h, add := e.do(admin, http.MethodPut, gwNS, gwName, choice("coraza", "detect", 1), "If-Match", gitwrite.AbsentSHA)
	_, sha := e.committed(gwNS, gwName)
	if status != http.StatusOK || add["state"] != "applied" || add["revision"] != sha || h.Get("ETag") != `"`+sha+`"` || e.git.commits() != 1 {
		t.Fatalf("add = %d %v (ETag %s), want 200 applied at %s and one commit", status, add, h.Get("ETag"), sha)
	}
	if c := add["committed"].(map[string]any); c["implementation"] != "coraza" || c["mode"] != "detect" || c["level"] != float64(1) {
		t.Fatalf("committed = %v", c)
	}
	status, _, same := e.do(admin, http.MethodPut, gwNS, gwName, choice("coraza", "detect", 1), "If-Match", sha)
	if status != http.StatusOK || same["noop"] != true || e.git.commits() != 1 {
		t.Fatalf("the same choice again = %d %v with %d commits, want a no-op", status, same, e.git.commits())
	}
	status, _, change := e.do(admin, http.MethodPut, gwNS, gwName, choice("native", "block", 4), "If-Match", `"`+sha+`"`)
	c, sha2 := e.committed(gwNS, gwName)
	if status != http.StatusOK || change["revision"] != sha2 || c != (intent.FirewallChoice{Implementation: "native", Mode: "block", Level: 4}) || e.git.commits() != 2 {
		t.Fatalf("change = %d %v, committed %+v, want native block 4 in a second commit", status, change, c)
	}
	status, _, del := e.do(admin, http.MethodDelete, gwNS, gwName, nil, "If-Match", sha2)
	if status != http.StatusOK || e.git.commits() != 3 {
		t.Fatalf("delete = %d %v with %d commits", status, del, e.git.commits())
	}
	if e.cache.Get(testCluster, strings.ToLower(intent.FirewallKind), gwNS, gwName) != nil {
		t.Fatal("Flux kept the removed firewall")
	}
}

// TestCreateOnAFileAnswersTheCommittedDocument: a create that finds a file is
// refused with the revision and the choice of the file, the base the console
// adopts for its next call.
func TestCreateOnAFileAnswersTheCommittedDocument(t *testing.T) {
	e := newEnv(t)
	if s, _, out := e.do(owner, http.MethodPut, gwNS, gwName, choice("native", "detect", 2)); s != http.StatusOK {
		t.Fatalf("seed: %d %v", s, out)
	}
	_, sha := e.committed(gwNS, gwName)
	status, _, out := e.do(admin, http.MethodPut, gwNS, gwName, choice("coraza", "block", 1))
	c, _ := out["committed"].(map[string]any)
	if status != http.StatusConflict || out["error"] != "conflict" || out["currentRevision"] != sha || c["implementation"] != "native" || c["level"] != float64(2) {
		t.Fatalf("create on a file = %d %v, want 409 with revision %s and the committed choice", status, out, sha)
	}
	if e.git.commits() != 1 {
		t.Fatalf("%d commits, want only the seed", e.git.commits())
	}
}

// TestSecondWriteAfterA202IsBasedOnTheCommittedDocument: Flux is behind, so
// the first write answers 202 and the live read shows nothing; the second
// write carries the revision of the first answer and commits. A revision
// derived from the live read is refused.
func TestSecondWriteAfterA202IsBasedOnTheCommittedDocument(t *testing.T) {
	e := newEnv(t)
	e.git.off.Store(true)
	e.d.SyncWait = 50 * time.Millisecond
	status, h, first := e.do(admin, http.MethodPut, gwNS, gwName, choice("coraza", "detect", 1))
	if status != http.StatusAccepted || first["state"] != "committed" || h.Get("Catalyst-Change-Id") == "" {
		t.Fatalf("first write = %d %v, want 202 committed", status, first)
	}
	if e.cache.Get(testCluster, strings.ToLower(intent.FirewallKind), gwNS, gwName) != nil {
		t.Fatal("the live read shows the firewall while Flux is off")
	}
	// The live read holds no firewall: a write derived from it is a create, and is refused.
	if s, _, out := e.do(admin, http.MethodPut, gwNS, gwName, choice("native", "block", 3), "If-Match", gitwrite.AbsentSHA); s != http.StatusConflict || out["currentRevision"] != first["revision"] {
		t.Fatalf("a write based on the live read = %d %v, want 409 naming %v", s, out, first["revision"])
	}
	status, _, second := e.do(admin, http.MethodPut, gwNS, gwName, choice("native", "block", 3), "If-Match", `"`+first["revision"].(string)+`"`)
	if status != http.StatusAccepted || second["state"] != "committed" || second["revision"] == first["revision"] {
		t.Fatalf("second write = %d %v, want 202 at a new revision", status, second)
	}
	c, sha := e.committed(gwNS, gwName)
	if c != (intent.FirewallChoice{Implementation: "native", Mode: "block", Level: 3}) || sha != second["revision"] || e.git.commits() != 2 {
		t.Fatalf("committed %+v at %s after %d commits, want native block 3 at %v in two", c, sha, e.git.commits(), second["revision"])
	}
	// The first revision is stale now.
	if s, _, out := e.do(admin, http.MethodPut, gwNS, gwName, choice("coraza", "detect", 2), "If-Match", first["revision"].(string)); s != http.StatusConflict || out["currentRevision"] != sha {
		t.Fatalf("a write on the replaced revision = %d %v, want 409", s, out)
	}
}

// TestDeleteNeedsNoGateway: a firewall whose Gateway is gone can be removed.
func TestDeleteNeedsNoGateway(t *testing.T) {
	e := newEnv(t)
	if s, _, out := e.do(admin, http.MethodPut, gwNS, gwName, choice("coraza", "detect", 1)); s != http.StatusOK {
		t.Fatalf("seed: %d %v", s, out)
	}
	_, sha := e.committed(gwNS, gwName)
	e.cache.remove("gateway", gwNS, gwName)
	if s, _, out := e.do(admin, http.MethodDelete, gwNS, gwName, nil, "If-Match", sha); s != http.StatusOK {
		t.Fatalf("delete without a Gateway = %d %v, want 200", s, out)
	}
}

// TestHandWrittenFirewallOfTheSameNameIsRefused: a firewall of the Gateway's
// own name that runs without a file is never overwritten by a create nor
// taken for a removal done, with the If-Match the console sends without a base.
func TestHandWrittenFirewallOfTheSameNameIsRefused(t *testing.T) {
	e := newEnv(t)
	e.handWAF(gwNS, intent.FirewallName(gwName), gwName)
	for _, m := range []string{http.MethodPut, http.MethodDelete} {
		var body any
		if m == http.MethodPut {
			body = choice("coraza", "detect", 1)
		}
		for _, h := range [][]string{nil, {"If-Match", gitwrite.AbsentSHA}} {
			if s, _, out := e.do(admin, m, gwNS, gwName, body, h...); s != http.StatusConflict || out["error"] != "firewall-not-in-git" {
				t.Errorf("%s with %v = %d %v, want 409 firewall-not-in-git", m, h, s, out)
			}
		}
	}
	if e.git.commits() != 0 {
		t.Fatalf("%d commits, want none", e.git.commits())
	}
}

func TestNotWiredIsNotInstalled(t *testing.T) {
	e := newEnv(t)
	for _, rt := range []*Routes{{}, {Deps: func() (intent.Deps, error) { return intent.Deps{}, nil }, List: e.cache.list}} {
		e.h = http.HandlerFunc(rt.put)
		if s, _, out := e.do(admin, http.MethodPut, gwNS, gwName, choice("coraza", "detect", 1)); s != http.StatusNotFound || out["error"] != "firewall-not-installed" {
			t.Errorf("%+v: %d %v, want 404 firewall-not-installed", rt, s, out)
		}
	}
}

// TestCorazaIsRefusedWhileAGatewayHoldsThePublicPorts: the front listener of
// waf-coraza binds the host ports 443 and 80 of the edge nodes, so coraza is
// refused while any Gateway of the region listens on one of them, for an add
// and for a change; nothing is committed. A removal stays possible.
func TestCorazaIsRefusedWhileAGatewayHoldsThePublicPorts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		own   []int64
		other []int64
		want  int
	}{
		{"both public ports", []int64{443, 80}, nil, http.StatusConflict},
		{"https only", []int64{443, 10080}, nil, http.StatusConflict},
		{"http only", []int64{10443, 80}, nil, http.StatusConflict},
		{"another Gateway holds them", []int64{8443, 8080}, []int64{443, 80}, http.StatusConflict},
		{"internal ports", []int64{10443, 10080}, []int64{8443, 8080}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.gatewayOn(gwNS, gwName, tc.own...)
			if tc.other != nil {
				e.gatewayOn("other-system", "other", tc.other...)
			}
			s, _, out := e.do(admin, http.MethodPut, gwNS, gwName, choice("coraza", "block", 1))
			if s != tc.want {
				t.Fatalf("add = %d %v, want %d", s, out, tc.want)
			}
			if tc.want == http.StatusOK {
				return
			}
			if msg, _ := out["message"].(string); out["error"] != "implementation-unavailable" || !strings.Contains(msg, "listens on port") || e.git.commits() != 0 {
				t.Fatalf("add = %v with %d commits, want implementation-unavailable naming the port and no commit", out, e.git.commits())
			}
		})
	}
	e := newEnv(t)
	if s, _, out := e.do(admin, http.MethodPut, gwNS, gwName, choice("coraza", "detect", 1)); s != http.StatusOK {
		t.Fatalf("seed: %d %v", s, out)
	}
	_, sha := e.committed(gwNS, gwName)
	e.gatewayOn(gwNS, gwName, 443, 80)
	if s, _, out := e.do(admin, http.MethodPut, gwNS, gwName, choice("coraza", "block", 1), "If-Match", sha); s != http.StatusConflict || out["error"] != "implementation-unavailable" {
		t.Errorf("change = %d %v, want 409 implementation-unavailable", s, out)
	}
	if s, _, out := e.do(admin, http.MethodDelete, gwNS, gwName, nil, "If-Match", sha); s != http.StatusOK {
		t.Errorf("removal = %d %v, want 200", s, out)
	}
}

// optionsOf reads the answer of GET: the reason by implementation, "" for an
// available one.
func optionsOf(t *testing.T, e *env) map[string]string {
	t.Helper()
	s, _, out := e.do(admin, http.MethodGet, gwNS, gwName, nil)
	if s != http.StatusOK {
		t.Fatalf("options = %d %v, want 200", s, out)
	}
	got := map[string]string{}
	list, _ := out["implementations"].([]any)
	for _, v := range list {
		o, _ := v.(map[string]any)
		name, _ := o["name"].(string)
		reason, _ := o["reason"].(string)
		if available, _ := o["available"].(bool); available != (reason == "") {
			t.Fatalf("option %v: available and reason contradict each other", o)
		}
		got[name] = reason
	}
	return got
}

// TestNativeIsRefusedWithoutItsInputs: the Workspace of waf-native reads three
// objects in the Gateway's namespace. Where one is absent, or lies in another
// namespace, native is refused naming it and nothing is committed.
func TestNativeIsRefusedWithoutItsInputs(t *testing.T) {
	for _, in := range nativeInputs {
		t.Run(in.name, func(t *testing.T) {
			e := newEnv(t)
			e.cache.remove(in.kind, gwNS, in.name)
			e.input(in.kind, "catalyst-infra", in.name)
			s, _, out := e.do(admin, http.MethodPut, gwNS, gwName, choice("native", "block", 1))
			if msg, _ := out["message"].(string); s != http.StatusConflict || out["error"] != "implementation-unavailable" || !strings.Contains(msg, in.name) || e.git.commits() != 0 {
				t.Fatalf("native = %d %v with %d commits, want 409 implementation-unavailable naming %s and no commit", s, out, e.git.commits(), in.name)
			}
			if got := optionsOf(t, e); got["native"] == "" || got["coraza"] != "" {
				t.Fatalf("options = %v, want coraza alone", got)
			}
		})
	}
	e := newEnv(t)
	e.sync["secret"] = true
	for _, m := range []string{http.MethodGet, http.MethodPut} {
		var body any
		if m == http.MethodPut {
			body = choice("native", "block", 1)
		}
		if s, _, out := e.do(admin, m, gwNS, gwName, body); s != http.StatusServiceUnavailable || out["error"] != "cache-not-synced" {
			t.Errorf("%s before the cache listed the Secrets = %d %v, want 503 cache-not-synced", m, s, out)
		}
	}
}

// TestOptionsAreWhatPutAllows: GET lists every implementation of the
// definition with the answer PUT gives for it, commits nothing, and refuses
// the callers and the Gateways PUT refuses.
func TestOptionsAreWhatPutAllows(t *testing.T) {
	e := newEnv(t)
	names, err := intent.FirewallImplementations()
	if err != nil {
		t.Fatal(err)
	}
	got := optionsOf(t, e)
	if len(got) != len(names) || len(names) == 0 {
		t.Fatalf("options = %v, want each of %v", got, names)
	}
	for _, n := range names {
		if reason, ok := got[n]; !ok || reason != "" {
			t.Errorf("%s: %q (listed %v), want available", n, reason, ok)
		}
	}
	e.gatewayOn(gwNS, gwName, 443, 80)
	if got := optionsOf(t, e); got["coraza"] == "" || got["native"] != "" {
		t.Errorf("options on the public ports = %v, want native alone", got)
	}
	if s, _, out := e.do(orgOwner, http.MethodGet, gwNS, gwName, nil); s != http.StatusForbidden {
		t.Errorf("an Organization session = %d %v, want 403", s, out)
	}
	if s, _, out := e.do(admin, http.MethodGet, gwNS, "absent", nil); s != http.StatusNotFound || out["error"] != "gateway-not-found" {
		t.Errorf("no Gateway = %d %v, want 404 gateway-not-found", s, out)
	}
	if e.git.commits() != 0 {
		t.Errorf("%d commits, want none", e.git.commits())
	}
}

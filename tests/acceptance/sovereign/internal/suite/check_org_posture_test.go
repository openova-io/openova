package suite

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/session"
)

// orgConsole answers the compliance routes of Sovereign dep as the console
// does for the session it is sent: the owner's reads the Sovereign, an
// Organization's reads its own Organization under /api/v1/org/compliance and
// is refused the rest. Each field breaks one rule.
type orgConsole struct {
	key     *rsa.PublicKey
	rows    []map[string]any // the subjects of the Sovereign, and of its Organizations
	earlier []map[string]any // the subjects of the Sovereign at its first read, when set
	reads   int              // the reads of the Sovereign's first page

	leak, miss, extra, comparison, wrongScope, wrongID, sovereignScope, otherCode, regionForbidden, policies, sovereignOpen, policyElsewhere, policyOtherCluster, noStream, foreignFinding bool
}

func row(ns, kind, name, org string) map[string]any {
	return map[string]any{"subject": map[string]any{"cluster": "c1", "namespace": ns, "kind": kind, "name": name}, "organization": org}
}

func orgRows() []map[string]any {
	return []map[string]any{
		row("acme", "Deployment", "web", "acme"), row("acme", "StatefulSet", "db", "acme"), row("acme-jobs", "Deployment", "api", "acme"),
		row("beta", "Deployment", "b", "beta"), row("kube-system", "Deployment", "coredns", ""),
	}
}

// orgOf reads the Organization of a session the signer signed; false for a
// session it did not.
func (f *orgConsole) orgOf(r *http.Request) (string, bool) {
	c, err := r.Cookie("catalyst_session")
	if err != nil {
		return "", false
	}
	p := strings.Split(c.Value, ".")
	sig, err := base64.RawURLEncoding.DecodeString(p[len(p)-1])
	if len(p) != 3 || err != nil {
		return "", false
	}
	h := sha256.Sum256([]byte(p[0] + "." + p[1]))
	if rsa.VerifyPKCS1v15(f.key, crypto.SHA256, h[:], sig) != nil {
		return "", false
	}
	body, _ := base64.RawURLEncoding.DecodeString(p[1])
	var claims struct {
		Org  string `json:"org"`
		Tier string `json:"tier"`
	}
	_ = json.Unmarshal(body, &claims)
	if claims.Org != "" && claims.Tier != "org-admin" {
		return "", false
	}
	return claims.Org, true
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// page answers rows two a page.
func page(rows []map[string]any, cursor string) map[string]any {
	from, _ := strconv.Atoi(cursor)
	to := min(len(rows), from+2)
	next := ""
	if to < len(rows) {
		next = strconv.Itoa(to)
	}
	return map[string]any{"items": rows[from:to], "nextCursor": next}
}

func (f *orgConsole) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	org, ok := f.orgOf(r)
	if !ok {
		reply(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	const s = "/api/v1/sovereigns/dep/compliance"
	p, q := r.URL.Path, r.URL.Query()
	refuse := func(status int, code string) { reply(w, status, map[string]string{"error": code, "detail": "refused"}) }
	switch {
	case org != "" && strings.HasPrefix(p, "/api/v1/sovereigns/") && !f.sovereignOpen:
		refuse(http.StatusForbidden, "forbidden")
	case p == s+"/posture":
		reply(w, http.StatusOK, map[string]any{"scope": "sovereign", "id": "", "cluster": "c1", "comparison": map[string]any{"reliability": 80}})
	case p == s+"/subjects":
		if q.Get("cursor") == "" {
			f.reads++
		}
		rows := f.rows
		if f.earlier != nil && f.reads == 1 {
			rows = f.earlier
		}
		reply(w, http.StatusOK, page(rows, q.Get("cursor")))
	case org == "" && strings.HasPrefix(p, orgComplianceBase):
		refuse(http.StatusForbidden, "forbidden-scope")
	case p == orgComplianceBase+"/posture":
		scope, comparison := "organization", map[string]any{}
		id := org
		if f.wrongScope {
			scope = "sovereign"
		}
		if f.wrongID {
			id = "beta"
		}
		if f.comparison {
			comparison["reliability"] = 80
		}
		reply(w, http.StatusOK, map[string]any{"scope": scope, "id": id, "comparison": comparison})
	case p == orgComplianceBase+"/subjects" && q.Get("scope") == "sovereign" && !f.sovereignScope:
		if f.otherCode {
			refuse(http.StatusForbidden, "org-scoped-forbidden")
			return
		}
		refuse(http.StatusForbidden, "forbidden-scope")
	case p == orgComplianceBase+"/subjects" && q.Get("scope") == "region":
		if f.regionForbidden {
			refuse(http.StatusForbidden, "forbidden-scope")
			return
		}
		refuse(http.StatusBadRequest, "invalid-parameter")
	case p == orgComplianceBase+"/subjects":
		var mine []map[string]any
		for _, x := range f.rows {
			if x["organization"] == org || f.leak || f.sovereignScope && q.Get("scope") == "sovereign" {
				mine = append(mine, x)
			}
		}
		if f.miss {
			mine = mine[1:]
		}
		if f.extra {
			mine = append(mine, row("acme", "Deployment", "ghost", org))
		}
		reply(w, http.StatusOK, page(mine, q.Get("cursor")))
	case p == orgComplianceBase+"/findings" && q.Get("result") == "fail":
		items := []map[string]any{{"check": "replicas", "organization": org}}
		if f.foreignFinding {
			items = append(items, map[string]any{"check": "probes", "organization": "beta"})
		}
		reply(w, http.StatusOK, map[string]any{"items": items, "nextCursor": ""})
	case p == orgComplianceBase+"/policies" && f.policies:
		reply(w, http.StatusOK, map[string]any{"items": []any{}})
	case p == orgComplianceBase+"/decisions/policy":
		own := "c1"
		if f.policyElsewhere {
			own = "c9"
		}
		top := "c1"
		if f.policyOtherCluster {
			top = "c9"
		}
		reply(w, http.StatusOK, map[string]any{"cluster": top, "items": []map[string]any{{"cluster": own, "configured": true}}})
	case p == orgComplianceBase+"/stream" && !f.noStream:
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": open\n\n")
	default:
		http.NotFound(w, r)
	}
}

// runOrgPostureCheck runs the check the way the runner does, against the
// console f and the signer cluster of two regions, the run's session being
// the owner's signed with key.
func runOrgPostureCheck(t *testing.T, f *orgConsole, key *rsa.PrivateKey, signer *signerCluster) (CheckResult, []*Step) {
	t.Helper()
	srv := httptest.NewServer(f)
	defer srv.Close()
	owner, err := session.Mint(key, session.Claims{Issuer: "https://console.dep.test", Email: "owner@dep.test", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	cc := &CheckContext{API: api.New(srv.URL, owner), Deploy: &DeploymentInfo{ID: "dep"},
		Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	c := orgPostureCheck{kubectl: signer.kubectl}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateExpectedFail)}}, []Check{c}, cc, true)
	return r.run.Checks[0], r.run.Steps
}

func TestOrgPostureCheck(t *testing.T) {
	key, pemKey := signInKey(t)
	_, otherPEM := signInKey(t)
	for name, tc := range map[string]struct {
		edit   func(f *orgConsole)
		signer []byte // the signer the cluster gives; the console's when nil
		want   string // empty: PASS
	}{
		"the Organization reads its own posture and nothing else": {},
		"a workload of the Organization comes between the reads of the Sovereign": {edit: func(f *orgConsole) {
			f.earlier, f.rows = f.rows, append(f.rows, row("acme", "Deployment", "new", "acme"))
		}},
		"a workload of the Organization goes between the reads of the Sovereign": {edit: func(f *orgConsole) {
			f.earlier, f.rows = f.rows, f.rows[1:]
		}},
		"no subject names an Organization": {edit: func(f *orgConsole) {
			f.rows = []map[string]any{row("kube-system", "Deployment", "coredns", "")}
		}, want: "nothing was measured: no subject of the Sovereign names an Organization"},
		"the cluster gives a signer the console does not trust": {signer: otherPEM,
			want: "HTTP 401"},
		"no region gives the signer": {signer: []byte("not a key"),
			want: "no region gave the session signer: [region-a] kubectl get deployments: exit status 1: Unable to connect to the server; [region-b] the session signer of catalyst-api"},
		"the routes of the Organization list a subject of another": {edit: func(f *orgConsole) { f.leak = true },
			want: `the subjects of the Organization acme list c1/beta/Deployment/b of the Organization "beta"`},
		"the routes of the Organization miss one of its subjects": {edit: func(f *orgConsole) { f.miss = true },
			want: "the subjects of the Organization acme miss c1/acme/Deployment/web, which the Sovereign lists for it before and after"},
		"the routes of the Organization list a subject the Sovereign never did": {edit: func(f *orgConsole) { f.extra = true },
			want: "the subjects of the Organization acme list c1/acme/Deployment/ghost, which the Sovereign lists for it neither before nor after"},
		"a failing finding of another Organization": {edit: func(f *orgConsole) { f.foreignFinding = true },
			want: `the failing findings of the Organization acme list the check probes of the Organization "beta"`},
		"the posture of the Organization compares with the Sovereign": {edit: func(f *orgConsole) { f.comparison = true },
			want: "the posture of the Organization acme compares with the Sovereign"},
		"the posture of the Organization answers the Sovereign's scope": {edit: func(f *orgConsole) { f.wrongScope = true },
			want: `the posture of the Organization acme answers the scope "sovereign" of "acme", want organization of "acme"`},
		"the posture of the Organization answers another Organization": {edit: func(f *orgConsole) { f.wrongID = true },
			want: `the posture of the Organization acme answers the scope "organization" of "beta", want organization of "acme"`},
		"the scope sovereign is refused with another error": {edit: func(f *orgConsole) { f.otherCode = true },
			want: `GET /api/v1/org/compliance/subjects?scope=sovereign with the session of the Organization acme answers HTTP 403 "org-scoped-forbidden", want [403] forbidden-scope`},
		"the scope sovereign is served to the Organization": {edit: func(f *orgConsole) { f.sovereignScope = true },
			want: `GET /api/v1/org/compliance/subjects?scope=sovereign with the session of the Organization acme answers HTTP 200 "", want [403] forbidden-scope`},
		"the scope region is refused 403, not 400": {edit: func(f *orgConsole) { f.regionForbidden = true },
			want: `GET /api/v1/org/compliance/subjects?scope=region&scopeId=c1 with the session of the Organization acme answers HTTP 403 "forbidden-scope", want [400] invalid-parameter`},
		"the policies are served to the Organization": {edit: func(f *orgConsole) { f.policies = true },
			want: "GET /api/v1/org/compliance/policies with the session of the Organization acme answers HTTP 200"},
		"the posture of the Sovereign is served to the Organization": {edit: func(f *orgConsole) { f.sovereignOpen = true },
			want: "GET /api/v1/sovereigns/dep/compliance/posture with the session of the Organization acme answers HTTP 200"},
		"the waiver policy names another cluster": {edit: func(f *orgConsole) { f.policyOtherCluster = true },
			want: `the waiver policy of the Organization acme names the cluster "c9", want "c1", the cluster the routes read`},
		"the waiver policy holds no item for the cluster": {edit: func(f *orgConsole) { f.policyElsewhere = true },
			want: "the waiver policy of the Organization acme holds no item for the cluster c1"},
		"the stream of the Organization is not served": {edit: func(f *orgConsole) { f.noStream = true },
			want: "GET /api/v1/org/compliance/stream: HTTP 404"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &orgConsole{key: &key.PublicKey, rows: orgRows()}
			if tc.edit != nil {
				tc.edit(f)
			}
			signer := &signerCluster{pem: pemKey}
			if tc.signer != nil {
				signer.pem = tc.signer
			}
			res, steps := runOrgPostureCheck(t, f, key, signer)
			if (tc.want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, tc.want) {
				t.Fatalf("status %s reason %q, want %q", res.Status, res.Reason, tc.want)
			}
			passed := 0
			for _, s := range steps {
				if s.Status == Pass {
					passed++
				}
			}
			if tc.want == "" && passed != 7 {
				t.Fatalf("%d steps passed, want the 7 of the check", passed)
			}
		})
	}
}

// The Organization read is the one with the most subjects, the first by name
// on a tie; none when no subject names one.
func TestBusiestOrganization(t *testing.T) {
	rows := func(orgs ...string) []orgSubjectRow {
		var r []orgSubjectRow
		for _, o := range orgs {
			r = append(r, orgSubjectRow{Organization: o})
		}
		return r
	}
	for _, tc := range []struct {
		rows []orgSubjectRow
		want string
	}{
		{rows("beta", "acme", "beta", ""), "beta"},
		{rows("beta", "acme", "", "", ""), "acme"},
		{rows("zeta", "beta", "zeta", "beta"), "beta"},
		{rows("", ""), ""},
	} {
		if got := busiestOrganization(tc.rows); got != tc.want {
			t.Errorf("busiestOrganization: %q, want %q", got, tc.want)
		}
	}
}

package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// prdMCPFake is the Sovereign of check PRD-G09: the realm, the upload and the document state of the
// fake of check PRD-G01, plus the ServiceAccount the check applies, the API server's token of it,
// catalyst-api's issue route and cortex's POST /mcp. The issue route answers the API server's token
// of that ServiceAccount, for Organization gate-prd-g09, agent agenity and tier viewer, with one agent
// token. POST /mcp accepts only that agent token, lists the two tools and trims both to the documents
// of the sources whose readers hold the agent's principal. broken names the one rule that is not kept
// in a case.
type prdMCPFake struct {
	*prdCortexFake
	sa     string   // the ServiceAccount the check applied
	issued []string // the bodies of the issue requests, in order
	noAPI  bool     // the run has no console address
}

const (
	prdMCPCaller = "sa-header.sa-claims.sa-signature"
	prdMCPAgent  = "agent-header.agent-claims.agent-signature"
)

func (f *prdMCPFake) kubectl(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch a := strings.Join(args, " "); a {
	case "get organizations.orgs.openova.io -o json":
		// Another Organization first, and the one of the check under another object name: the slug
		// decides.
		status := ""
		if f.realm != "" {
			status = `, "status": {"perOrgRealm": {"realmName": "` + f.realm + `"}}`
		}
		return []byte(`{"items": [{"metadata": {"name": "acme"}, "spec": {"slug": "acme"}, "status": {"perOrgRealm": {"realmName": "acme"}}},
			{"metadata": {"name": "org-9c2e"}, "spec": {"slug": "gate-prd-g09"}` + status + `}]}`), nil
	case "-n keycloak exec -i keycloak-0 -c keycloak -- sh -s":
		b, _ := io.ReadAll(stdin)
		return nil, f.kcadm(string(b))
	case "get helmreleases.helm.toolkit.fluxcd.io -A -o json":
		return []byte(f.hrs), nil
	case "-n gate-prd-g09 get services -l catalyst.openova.io/blueprint=bp-cortex -o json":
		return []byte(f.services), nil
	case "apply -f -":
		b, _ := io.ReadAll(stdin)
		if f.broken != "no ServiceAccount" {
			f.sa = string(b)
		}
		return []byte("serviceaccount/agenity created\n"), nil
	case "-n gate-prd-g09 create token agenity --audience=catalyst-agent-tokens --duration=10m":
		switch {
		case !strings.Contains(f.sa, "kind: ServiceAccount\nmetadata:\n  name: agenity\n  namespace: gate-prd-g09\n"):
			return nil, errors.New(`error: failed to create token: serviceaccounts "agenity" not found`)
		case f.broken == "empty caller":
			return []byte("\n"), nil
		}
		return []byte(prdMCPCaller + "\n"), nil
	}
	f.t.Errorf("unexpected kubectl call %v", args)
	return nil, errors.New("unexpected kubectl call")
}

// fixture is the helper of the fake of check PRD-G01, with the forward of cortex in gate-prd-g09.
func (f *prdMCPFake) fixture() *prdFixture {
	fx := f.prdCortexFake.fixture()
	fx.forward = func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
		to := fmt.Sprintf("%s/%s:%d", ns, svc, port)
		f.mu.Lock()
		f.calls = append(f.calls, "forward "+to)
		f.mu.Unlock()
		srv := map[string]*httptest.Server{"keycloak/keycloak:80": f.kc, "gate-prd-g09/cortex-bp-cortex:8080": f.cortex}[to]
		if srv == nil {
			return "", nil, errors.New("no Service " + to)
		}
		return strings.TrimPrefix(srv.URL, "http://"), func() { f.mu.Lock(); f.stopped = append(f.stopped, "forward "+to); f.mu.Unlock() }, nil
	}
	return fx
}

// issue is catalyst-api's issue route of agent tokens.
func (f *prdMCPFake) issue(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
	b, _ := io.ReadAll(r.Body)
	f.issued = append(f.issued, string(b))
	var v struct{ Organization, Agent, Tier string }
	switch {
	case r.Method != http.MethodPost || r.URL.Path != prdG09Issue:
		http.NotFound(w, r)
	case r.Header.Get("Authorization") != "Bearer "+prdMCPCaller || f.broken == "issue refused":
		reply(http.StatusForbidden, map[string]string{"error": "caller-not-mapped"})
	case json.Unmarshal(b, &v) != nil || v.Organization != prdG09Org || v.Agent != prdG09Agent || v.Tier != "viewer":
		reply(http.StatusBadRequest, map[string]string{"error": "invalid-request"})
	case f.broken == "no agent token":
		reply(http.StatusOK, map[string]string{"expiresAt": "2026-12-12T10:10:00Z"})
	default:
		reply(http.StatusOK, map[string]string{"token": prdMCPAgent, "expiresAt": "2026-12-12T10:10:00Z"})
	}
}

// serve is cortex: POST /mcp here, every other route in the fake of check PRD-G01.
func (f *prdMCPFake) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/mcp" {
		f.prdCortexFake.serve(w, r)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	p := ""
	switch {
	case bearer && raw == prdMCPAgent:
		p = prdG09Principal()
	case !bearer && f.broken == "no token":
		p = "anonymous"
	case bearer && f.broken == "realm token":
		p, _ = f.caller(r)
	}
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	answer := func(code int, key string, v any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, key: v})
	}
	if p == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
		message := prdG09Unauthorized
		if f.broken == "reason told" {
			message = "auth: type: typ \"\" is not agent"
		}
		answer(http.StatusUnauthorized, "error", map[string]any{"code": -32001, "message": message})
		return
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		answer(http.StatusOK, "error", map[string]any{"code": -32700, "message": "parse error"})
		return
	}
	text := func(s string, isError bool) {
		answer(http.StatusOK, "result", map[string]any{"content": []any{map[string]any{"type": "text", "text": s}}, "isError": isError})
	}
	switch {
	case req.Method == "tools/list" && f.broken != "unknown method":
		query, topK := map[string]any{"type": "string", "minLength": 1, "maxLength": 2000}, map[string]any{"type": "integer", "minimum": 1, "maximum": 50}
		if f.broken == "limit moved" {
			delete(query, "maxLength")
			topK["maxLength"] = 2000
		}
		maxChars := map[string]any{"type": "integer", "minimum": 1, "maximum": 20000}
		tools := []any{
			map[string]any{"name": "knowledge_search", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"query": query, "topK": topK}}},
			map[string]any{"name": "knowledge_get_document", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"documentId": map[string]any{"type": "string"}, "maxChars": maxChars}}},
		}
		if f.broken == "extra tool" {
			tools = append(tools, map[string]any{"name": "knowledge_delete_document"})
		}
		answer(http.StatusOK, "result", map[string]any{"tools": tools})
	case req.Method == "tools/call" && req.Params.Name == "knowledge_search":
		q, _ := req.Params.Arguments["query"].(string)
		res := []map[string]any{}
		for _, d := range f.docs {
			if (f.reads(p, d) || f.broken == "search untrimmed") && q != "" && strings.Contains(d.text, q) {
				res = append(res, map[string]any{"documentId": d.id, "sourceId": d.source, "score": 0.9, "text": d.text})
			}
		}
		if f.broken == "unknown result" {
			res = append(res, map[string]any{"documentId": "doc-99"})
		}
		b, _ := json.Marshal(map[string]any{"results": res, "dropped": 0})
		text(string(b), false)
	case req.Method == "tools/call" && req.Params.Name == "knowledge_get_document":
		id, _ := req.Params.Arguments["documentId"].(string)
		for _, d := range f.docs {
			if d.id == id && (f.reads(p, d) || f.broken == "get untrimmed") {
				t := d.text
				if f.broken == "no text" {
					t = ""
				}
				b, _ := json.Marshal(map[string]any{"documentId": d.id, "sourceId": d.source, "text": t})
				text(string(b), false)
				return
			}
			if d.id == id && f.broken == "refusal leaks" {
				text(fmt.Sprintf("document %q may not be read by this agent's acting person: %s", id, d.text), true)
				return
			}
			if d.id == id && !f.reads(p, d) && f.broken == "neither refusal nor phrase" {
				text("the document cannot be read now; cortex logged the cause", true)
				return
			}
			if d.id == id && f.broken == "text with the refusal" {
				text(fmt.Sprintf("document %q is not found or this agent may not read it; it begins: %s", id, d.text), true)
				return
			}
		}
		text(fmt.Sprintf("document %q is not found or this agent may not read it", id), true)
	default:
		answer(http.StatusOK, "error", map[string]any{"code": -32601, "message": "method not found"})
	}
}

func TestPrdG09(t *testing.T) {
	const (
		hrs      = `{"items": [{"metadata": {"name": "bp-bge", "namespace": "flux-system"}, "spec": {"targetNamespace": "model-serving", "chart": {"spec": {"chart": "bp-bge"}}, "values": {"embedding": {"dimensions": 384}}}}]}`
		services = `{"items": [{"metadata": {"name": "cortex-bp-cortex", "namespace": "gate-prd-g09"}, "spec": {"ports": [{"name": "http", "port": 8080}, {"name": "metrics", "port": 9090}]}}]}`
		all      = 11 // Organization, users, install, uploads, issue, tools, search, get, refusals, users deleted, Organization removed
		realm    = "gate-prd-g09"
	)
	for name, c := range map[string]struct {
		broken, realm string
		set           func(f *prdMCPFake)
		steps         int
		want          string
	}{
		"trimmed":                   {"", realm, nil, all, ""},
		"an extra tool":             {"extra tool", realm, nil, all, "tools/list named [knowledge_delete_document knowledge_get_document knowledge_search], want [knowledge_get_document knowledge_search]"},
		"tools/list unknown":        {"unknown method", realm, nil, all, `POST /mcp tools/list answered the error -32601 "method not found"`},
		"a limit moved":             {"limit moved", realm, nil, all, "tools/list set the limits [knowledge_get_document.maxChars.maximum=20000 knowledge_get_document.maxChars.minimum=1 knowledge_search.query.minLength=1 knowledge_search.topK.maxLength=2000 "},
		"the refusal leaks":         {"refusal leaks", realm, nil, all, `knowledge_get_document of for-people was refused with "document \"doc-1\" may not be read by this agent's acting person: Document for-people `},
		"the text with the refusal": {"text with the refusal", realm, nil, all, `knowledge_get_document of for-people was refused with "document \"doc-1\" is not found or this agent may not read it; it begins: Document for-people `},
		"the answer for the unreadable document lacks both the refusal sentence and the phrase": {"neither refusal nor phrase", realm, nil, all, `knowledge_get_document of for-people was refused with "the document cannot be read now; cortex logged the cause", want "is not found or this agent may not read it" and nothing of the document`},
		"the search untrimmed":     {"search untrimmed", realm, nil, all, "knowledge_search returned [for-agents for-people], want [for-agents]"},
		"an unknown result":        {"unknown result", realm, nil, all, "knowledge_search returned [for-agents unknown document doc-99], want [for-agents]"},
		"the get untrimmed":        {"get untrimmed", realm, nil, all, "the tool knowledge_get_document returned isError false"},
		"the get without the text": {"no text", realm, nil, all, "knowledge_get_document of for-agents returned"},
		"no token accepted":        {"no token", realm, nil, all, "POST /mcp without a token answered 200, want 401"},
		"a realm token accepted":   {"realm token", realm, nil, all, "POST /mcp with the manager's token of the realm answered 200, want 401"},
		"the refusal tells why":    {"reason told", realm, nil, all, `POST /mcp without a token answered 401 with {"error":{"code":-32001,"message":"auth: type: typ \"\" is not agent"},"id":null,"jsonrpc":"2.0"}, want the one sentence "an agent token of this Organization is required"`},
		"the issue refused":        {"issue refused", realm, nil, 7, `POST /api/v1/internal/agent-tokens answered 403 "caller-not-mapped", want 200 with a token`},
		"no agent token":           {"no agent token", realm, nil, 7, `POST /api/v1/internal/agent-tokens answered 200 "", want 200 with a token`},
		"no ServiceAccount":        {"no ServiceAccount", realm, nil, 7, `serviceaccounts "agenity" not found`},
		"an empty caller token":    {"empty caller", realm, nil, 7, "the API server returned no token for gate-prd-g09/agenity"},
		"the upload refused":       {"upload refused", realm, nil, 6, "POST /v1/sources/agent-open/documents (for-agents) answered 403"},
		"not indexed":              {"not indexed", realm, nil, 6, "timed out after 300ms; last observed: "},
		"the install fails":        {"", realm, func(f *prdMCPFake) { f.ins = errors.New("HTTP 409") }, 5, "HTTP 409"},
		"no bp-bge release":        {"", realm, func(f *prdMCPFake) { f.hrs = `{"items": []}` }, 5, "0 HelmReleases of bp-bge target namespace model-serving"},
		"two cortex Services": {"", realm, func(f *prdMCPFake) {
			f.services = `{"items": [{"metadata": {"name": "a"}, "spec": {"ports": [{"port": 8080}]}}, {"metadata": {"name": "b"}, "spec": {"ports": [{"port": 8080}]}}]}`
		}, 5, "namespace gate-prd-g09 holds 2 Services of bp-cortex, want one with a port"},
		"no realm":                  {"", "", nil, 3, "the Organization gate-prd-g09 names no realm in status.perOrgRealm.realmName"},
		"kcadm fails":               {"", realm, func(f *prdMCPFake) { f.kcErr = errors.New("exit status 1") }, 4, "kcadm.sh up in keycloak/keycloak-0: exit status 1"},
		"the Organization not done": {"", realm, func(f *prdMCPFake) { f.ensureErr = errors.New("the Organization gate-prd-g09 is failed") }, 2, "the Organization gate-prd-g09 is failed"},
		"no console address":        {"", realm, func(f *prdMCPFake) { f.noAPI = true }, 1, "the run has no console address"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &prdMCPFake{prdCortexFake: &prdCortexFake{t: t, broken: c.broken, realm: c.realm, services: services, hrs: hrs,
				users: map[string]string{}, clients: map[string]prdKCClient{}, tokens: map[string]prdKCToken{}}}
			if c.set != nil {
				c.set(f)
			}
			f.kc, f.cortex = httptest.NewServer(http.HandlerFunc(f.token)), httptest.NewServer(http.HandlerFunc(f.serve))
			catalyst := httptest.NewServer(http.HandlerFunc(f.issue))
			defer f.kc.Close()
			defer f.cortex.Close()
			defer catalyst.Close()
			cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}
			if !f.noAPI {
				cc.API = api.New(catalyst.URL, "")
			}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(prdG09ID, StateExpectedFail)}}, []Check{prdMCPCheck{kubectl: f.kubectl, fx: f.fixture()}}, cc, true)
			res := r.run.Checks[0]
			if (c.want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, c.want) || len(r.run.Steps) != c.steps {
				t.Errorf("status %s, reason %q, %d steps; want %d steps and a reason that holds %q (empty: PASS); failed steps %v", res.Status, res.Reason, len(r.run.Steps), c.steps, c.want, failedSteps(r))
			}
			if f.noAPI {
				if len(f.calls)+len(f.modes)+len(f.issued) != 0 {
					t.Errorf("without a console address the check called %v, ran kcadm.sh %v and asked for %v", f.calls, f.modes, f.issued)
				}
				return
			}
			// The Organization is ensured first and removed last, once; every forward is stopped; once
			// the realm is known, the last kcadm.sh run deletes, and no user or client is left.
			calls, forwards := strings.Join(f.calls, ", "), []string{}
			for _, s := range f.calls {
				if strings.HasPrefix(s, "forward ") {
					forwards = append(forwards, s)
				}
			}
			if !strings.HasPrefix(calls, "ensure gate-prd-g09") || !strings.HasSuffix(calls, "remove gate-prd-g09") || strings.Count(calls, "remove ") != 1 ||
				strings.Join(forwards, " ") != strings.Join(f.stopped, " ") {
				t.Errorf("calls %s; forwards stopped %v", calls, f.stopped)
			}
			if c.realm != "" && f.ensureErr == nil && (len(f.modes) != 2 || f.modes[0] != "up" || f.modes[1] != "down" || f.kcErr == nil && len(f.users)+len(f.clients) != 0) {
				t.Errorf("kcadm.sh ran %v and left users %v and clients %v; want up, then down, and nothing left", f.modes, f.users, f.clients)
			}
			if c.want != "" {
				return
			}
			// The parameters of the install: the embedding of the bp-bge release, the two sources and
			// their access, and no agentTokens, since the chart takes the Organization from the
			// realm; the ServiceAccount and the one issue request.
			b, _ := json.Marshal(f.values)
			want := `{"models":{"chat":{"alias":"conformance-echo"},"embed":{"alias":"embed-default","dimensions":384}},"sources":[` +
				`{"access":{"managers":["user:gate-prd-g01-manager@acceptance.invalid"],"readers":["agent:gate-prd-g09/agenity"]},"connector":{"type":"upload"},"id":"agent-open","parse":{"profile":"text"},"title":"Gate check agent-open"},` +
				`{"access":{"managers":["user:gate-prd-g01-manager@acceptance.invalid"],"readers":["user:gate-prd-g01-reader-a@acceptance.invalid"]},"connector":{"type":"upload"},"id":"people-only","parse":{"profile":"text"},"title":"Gate check people-only"}]}`
			wantCalls := "ensure gate-prd-g09, install gate-prd-g09 bp-cortex cortex, forward gate-prd-g09/cortex-bp-cortex:8080, forward keycloak/keycloak:80, remove gate-prd-g09"
			wantSA := "apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: agenity\n  namespace: gate-prd-g09\n"
			if string(b) != want || calls != wantCalls || len(f.docs) != 2 {
				t.Errorf("installed %s, calls %s, documents %v", b, calls, f.docs)
			}
			if f.sa != wantSA || !slices.Equal(f.issued, []string{`{"agent":"agenity","organization":"gate-prd-g09","tier":"viewer"}`}) {
				t.Errorf("applied %q and asked for %v", f.sa, f.issued)
			}
		})
	}
}

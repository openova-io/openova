package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// Check PRD-G09, Agent tool access trimmed. In the test Organization
// gate-prd-g09 the check creates, in the Organization's realm, the users and
// clients of check PRD-G01 (prdKCScript), and installs bp-cortex with two
// upload sources: "agent-open", read by the Organization's agent agenity, and
// "people-only", read by the user reader-a; the user manager manages both. The
// manager uploads "for-agents" to agent-open and "for-people" to people-only.
// When both are indexed the check creates the ServiceAccount agenity in the
// Organization's namespace, a token of it from the API server, and with that
// token an agent token from catalyst-api's issue route
// (POST /api/v1/internal/agent-tokens, Organization gate-prd-g09, agent
// agenity, tier viewer). With the agent token, POST /mcp of cortex must list
// exactly the tools knowledge_get_document and knowledge_search, each argument
// with exactly the limits of prdG09Limits in its own schema; the tool
// knowledge_search for the phrase both documents hold must return exactly
// for-agents; knowledge_get_document must return the text of for-agents and,
// for for-people, a tool error that holds prdG09Refusal and nothing of the
// document's text. POST /mcp without a token and with the
// manager's own access token of the realm (not an agent token) must each be
// answered 401 with the one sentence prdG09Unauthorized, never a reason. The
// users and clients are deleted, the forwards stopped and
// the Organization removed at the end, also when a step failed.
const (
	prdG09ID      = "PRD-G09"
	prdG09Org     = "gate-prd-g09"
	prdG09Agent   = "agenity"
	prdG09Issue   = "/api/v1/internal/agent-tokens"
	prdG09Open    = "agent-open"
	prdG09People  = "people-only"
	prdG09ForAll  = "for-agents"
	prdG09ForUser = "for-people"
	// prdG09Refusal is the sentence of knowledge_get_document for a document the agent may not read.
	prdG09Refusal = "is not found or this agent may not read it"
	// prdG09Unauthorized is the one sentence of every refused call of POST /mcp.
	prdG09Unauthorized = "an agent token of this Organization is required"
)

// prdG09Tools are the tools POST /mcp must list, sorted.
var prdG09Tools = []string{"knowledge_get_document", "knowledge_search"}

// prdG09Limits are the limits of the tools' arguments, tool.argument.keyword=value, sorted: each
// must sit in the schema of its own argument.
var prdG09Limits = []string{
	"knowledge_get_document.maxChars.maximum=20000", "knowledge_get_document.maxChars.minimum=1",
	"knowledge_search.query.maxLength=2000", "knowledge_search.query.minLength=1",
	"knowledge_search.topK.maximum=50", "knowledge_search.topK.minimum=1",
}

func init() { RegisterCheck(prdMCPCheck{kubectl: kube.Region.Run}) }

// prdMCPCheck is check PRD-G09; a nil fx is prdLive.
type prdMCPCheck struct {
	kubectl kubectlFunc
	fx      *prdFixture
}

func (prdMCPCheck) ID() string { return prdG09ID }

// prdG09Principal is the principal cortex gives a token of the agent without an acting person.
func prdG09Principal() string { return "agent:" + prdG09Org + "/" + prdG09Agent }

func (c prdMCPCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if cc.API == nil || cc.API.Base == "" {
		return errors.New("the run has no console address")
	}
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	fx := c.fx
	if fx == nil {
		fx = &prdLive
	}
	client := cc.API.HTTP
	if client == nil {
		client = &http.Client{Timeout: time.Minute}
	}
	g, n := &prdG01{c: prdCortexCheck{kubectl: c.kubectl}, fx: fx, region: cc.Regions[0], pass: map[string]string{}, docs: map[string]string{}}, 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, prdG09ID, n, name, fn)
	}
	defer step("the test Organization "+prdG09Org+" is removed", func(Evidence) error { return fx.remove(context.WithoutCancel(ctx), cc, prdG09Org) })
	if !step("the test Organization "+prdG09Org+" is done", func(Evidence) error { return fx.ensure(ctx, cc, prdG09Org) }) {
		return nil
	}
	up := step("the users and clients of the check exist in the realm of "+prdG09Org, func(ev Evidence) error {
		realm, err := c.realm(ctx, g.region)
		if err != nil {
			return err
		}
		g.realm, ev["realm"], ev["users"], ev["clients"] = realm, realm, prdUsers, prdClients
		return g.users(ctx, "up")
	})
	if g.realm != "" {
		defer step("the users and clients of the check are deleted from the realm", func(Evidence) error { return g.users(context.WithoutCancel(ctx), "down") })
	}
	if !up {
		return nil
	}
	var stops []func()
	defer func() {
		for _, s := range stops {
			s()
		}
	}()
	if !step("bp-cortex is installed in "+prdG09Org+" with the sources "+prdG09Open+" and "+prdG09People+", and cortex and Keycloak are forwarded", func(ev Evidence) error {
		dims, err := prdDeclaredDimensions(ctx, prdServingCheck{kubectl: c.kubectl}, g.region)
		if err != nil {
			return err
		}
		if err := fx.install(ctx, cc, prdG09Org, prdCortexBP, prdCortexApp, prdG09Values(dims)); err != nil {
			return err
		}
		svc, port, err := c.service(ctx, g.region)
		ev["service"], ev["port"] = svc, port
		if err != nil {
			return err
		}
		for _, f := range []struct {
			ns, svc string
			port    int
			addr    *string
		}{{prdG09Org, svc, port, &g.base}, {prdKCNamespace, prdKCService, prdKCPort, &g.kc}} {
			addr, stop, err := fx.forward(ctx, g.region, f.ns, f.svc, f.port)
			if err != nil {
				return err
			}
			*f.addr, stops = "http://"+addr, append(stops, stop)
		}
		return nil
	}) {
		return nil
	}
	var manager string
	if !step("the manager uploads "+prdG09ForAll+" to "+prdG09Open+" and "+prdG09ForUser+" to "+prdG09People+", and both are indexed", func(ev Evidence) error {
		t, err := g.token(ctx, prdClients[0], "manager")
		if err != nil {
			return err
		}
		manager = t
		for _, d := range [][2]string{{prdG09Open, prdG09ForAll}, {prdG09People, prdG09ForUser}} {
			if err := g.upload(ctx, manager, d[0], d[1], ""); err != nil {
				return err
			}
		}
		ev["documents"] = g.docs
		return g.indexed(ctx, manager)
	}) {
		return nil
	}
	var agent string
	if !step("catalyst-api issues a viewer token for agent "+prdG09Agent+" of "+prdG09Org+" to the ServiceAccount "+prdG09Org+"/"+prdG09Agent, func(ev Evidence) error {
		sa := "apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: " + prdG09Agent + "\n  namespace: " + prdG09Org + "\n"
		if _, err := c.kubectl(g.region, ctx, strings.NewReader(sa), "apply", "-f", "-"); err != nil {
			return err
		}
		out, err := c.kubectl(g.region, ctx, nil, "-n", prdG09Org, "create", "token", prdG09Agent, "--audience=catalyst-agent-tokens", "--duration=10m")
		if err != nil {
			return err
		}
		if caller := strings.TrimSpace(string(out)); strings.Count(caller, ".") == 2 {
			a, err := agentCall(ctx, client, cc.API.Base, http.MethodPost, prdG09Issue, caller, map[string]any{"organization": prdG09Org, "agent": prdG09Agent, "tier": "viewer"})
			if err != nil {
				return err
			}
			agent, _ = a.body["token"].(string)
			if ev["status"], ev["error"] = a.status, a.code; a.status != http.StatusOK || strings.Count(agent, ".") != 2 {
				return fmt.Errorf("POST %s answered %d %q, want 200 with a token", prdG09Issue, a.status, a.code)
			}
			return nil
		}
		return fmt.Errorf("the API server returned no token for %s/%s", prdG09Org, prdG09Agent)
	}) {
		return nil
	}
	step("POST /mcp lists exactly the tools "+strings.Join(prdG09Tools, " and ")+", each limit in its argument's schema", func(ev Evidence) error {
		r, err := g.mcp(ctx, agent, "tools/list", map[string]any{})
		if err != nil {
			return err
		}
		var v struct {
			Tools []struct {
				Name   string `json:"name"`
				Schema struct {
					Properties map[string]struct {
						MinLength *float64 `json:"minLength"`
						MaxLength *float64 `json:"maxLength"`
						Minimum   *float64 `json:"minimum"`
						Maximum   *float64 `json:"maximum"`
					} `json:"properties"`
				} `json:"inputSchema"`
			} `json:"tools"`
		}
		names, limits := []string{}, []string{}
		if json.Unmarshal(r, &v) == nil {
			for _, t := range v.Tools {
				names = append(names, t.Name)
				for arg, p := range t.Schema.Properties {
					for k, x := range map[string]*float64{"minLength": p.MinLength, "maxLength": p.MaxLength, "minimum": p.Minimum, "maximum": p.Maximum} {
						if x != nil {
							limits = append(limits, fmt.Sprintf("%s.%s.%s=%g", t.Name, arg, k, *x))
						}
					}
				}
			}
		}
		slices.Sort(names)
		slices.Sort(limits)
		if ev["tools"], ev["limits"] = names, limits; !slices.Equal(names, prdG09Tools) {
			return fmt.Errorf("tools/list named %v, want %v", names, prdG09Tools)
		}
		if !slices.Equal(limits, prdG09Limits) {
			return fmt.Errorf("tools/list set the limits %v, want %v", limits, prdG09Limits)
		}
		return nil
	})
	step("knowledge_search of the agent returns exactly "+prdG09ForAll, func(ev Evidence) error {
		text, err := g.tool(ctx, agent, "knowledge_search", map[string]any{"query": prdPhrase, "topK": 50, "rerank": false}, false)
		if err != nil {
			return err
		}
		var v struct {
			Results []struct {
				ID string `json:"documentId"`
			} `json:"results"`
		}
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			return fmt.Errorf("knowledge_search returned no results: %v", err)
		}
		names := []string{}
		for _, r := range v.Results {
			name, ok := g.docs[r.ID]
			if !ok {
				name = "unknown document " + r.ID
			}
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		if ev["documents"] = names; !slices.Equal(names, []string{prdG09ForAll}) {
			return fmt.Errorf("knowledge_search returned %v, want [%s]", names, prdG09ForAll)
		}
		return nil
	})
	step("knowledge_get_document returns the text of "+prdG09ForAll+" and refuses "+prdG09ForUser, func(ev Evidence) error {
		for _, name := range []string{prdG09ForAll, prdG09ForUser} {
			id := ""
			for k, v := range g.docs {
				if v == name {
					id = k
				}
			}
			if id == "" {
				return fmt.Errorf("the upload of %s returned no document id", name)
			}
			text, err := g.tool(ctx, agent, "knowledge_get_document", map[string]any{"documentId": id}, name == prdG09ForUser)
			if err != nil {
				return err
			}
			switch {
			case name == prdG09ForAll && !strings.Contains(text, prdPhrase):
				return fmt.Errorf("knowledge_get_document of %s returned %q, which lacks the phrase of the document", name, trunc(text, 200))
			case name == prdG09ForUser && (!strings.Contains(text, prdG09Refusal) || strings.Contains(text, prdPhrase)):
				return fmt.Errorf("knowledge_get_document of %s was refused with %q, want %q and nothing of the document", name, trunc(text, 200), prdG09Refusal)
			}
		}
		return nil
	})
	step("POST /mcp answers 401 without a token and to the manager's own token of the realm", func(ev Evidence) error {
		for _, t := range []struct{ what, token string }{{"without a token", ""}, {"with the manager's token of the realm", manager}} {
			status, out, err := g.post(ctx, t.token, "tools/list", map[string]any{})
			if err != nil {
				return err
			}
			if ev[t.what] = status; status != http.StatusUnauthorized {
				return fmt.Errorf("POST /mcp %s answered %d, want 401", t.what, status)
			}
			var v struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(out, &v) != nil || v.Error.Message != prdG09Unauthorized {
				return fmt.Errorf("POST /mcp %s answered 401 with %s, want the one sentence %q", t.what, trunc(strings.TrimSpace(string(out)), 200), prdG09Unauthorized)
			}
		}
		return nil
	})
	return nil
}

// prdG09Values are the parameters of the cortex Application: the two sources and their access. They
// set no agentTokens.organization: the chart takes the Organization whose agent tokens cortex
// accepts from the realm of gate-prd-g09, which is its own.
func prdG09Values(dims int) map[string]any {
	source := func(id string, readers ...string) map[string]any {
		return map[string]any{"id": id, "title": "Gate check " + id, "connector": map[string]any{"type": "upload"}, "parse": map[string]any{"profile": "text"},
			"access": map[string]any{"readers": readers, "managers": []string{prdPrincipal("manager")}}}
	}
	return map[string]any{
		"models":  map[string]any{"embed": map[string]any{"alias": prdEmbedAlias, "dimensions": dims}, "chat": map[string]any{"alias": modelcontract.ConformanceAlias}},
		"sources": []any{source(prdG09Open, prdG09Principal()), source(prdG09People, prdPrincipal("reader-a"))},
	}
}

// realm is status.perOrgRealm.realmName of the Organization gate-prd-g09.
func (c prdMCPCheck) realm(ctx context.Context, region kube.Region) (string, error) {
	out, err := c.kubectl(region, ctx, nil, "get", "organizations.orgs.openova.io", "-o", "json")
	if err != nil {
		return "", err
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return "", fmt.Errorf("the Organizations are not JSON: %v", err)
	}
	for _, o := range l.Items {
		if o.Str("spec", "slug") == prdG09Org || o.Name() == prdG09Org {
			if r := o.Str("status", "perOrgRealm", "realmName"); r != "" {
				return r, nil
			}
		}
	}
	return "", fmt.Errorf("the Organization %s names no realm in status.perOrgRealm.realmName", prdG09Org)
}

// service is the one Service of bp-cortex in the namespace gate-prd-g09, and its first port.
func (c prdMCPCheck) service(ctx context.Context, region kube.Region) (string, int, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", prdG09Org, "get", "services", "-l", "catalyst.openova.io/blueprint="+prdCortexBP, "-o", "json")
	if err != nil {
		return "", 0, err
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil || len(l.Items) != 1 || len(l.Items[0].Objects("spec", "ports")) == 0 {
		return "", 0, fmt.Errorf("namespace %s holds %d Services of %s, want one with a port (%v)", prdG09Org, len(l.Items), prdCortexBP, err)
	}
	return l.Items[0].Name(), l.Items[0].Objects("spec", "ports")[0].Int("port"), nil
}

// post sends one JSON-RPC request with id 1 to POST /mcp and returns the status and the body.
func (g *prdG01) post(ctx context.Context, token, method string, params any) (int, []byte, error) {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	return prdCall(ctx, http.MethodPost, g.base+"/mcp", token, "application/json", bytes.NewReader(body))
}

// mcp is the result of one JSON-RPC request, which must be answered 200 without an error.
func (g *prdG01) mcp(ctx context.Context, token, method string, params any) (json.RawMessage, error) {
	status, out, err := g.post(ctx, token, method, params)
	if err != nil {
		return nil, err
	}
	var v struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	switch {
	case status != http.StatusOK || json.Unmarshal(out, &v) != nil:
		return nil, fmt.Errorf("POST /mcp %s answered %d %s, want 200 with a JSON-RPC answer", method, status, trunc(string(out), 200))
	case v.Error != nil:
		return nil, fmt.Errorf("POST /mcp %s answered the error %d %q", method, v.Error.Code, v.Error.Message)
	case len(v.Result) == 0:
		return nil, fmt.Errorf("POST /mcp %s answered no result", method)
	}
	return v.Result, nil
}

// tool calls one tool and returns the text of its result, which must be a tool error when refused is
// true and must not be one otherwise.
func (g *prdG01) tool(ctx context.Context, token, name string, args map[string]any, refused bool) (string, error) {
	r, err := g.mcp(ctx, token, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return "", err
	}
	var v struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(r, &v); err != nil || len(v.Content) != 1 || v.Content[0].Type != "text" {
		return "", fmt.Errorf("the tool %s returned %s, want one text content", name, trunc(string(r), 200))
	}
	if v.IsError != refused {
		return "", fmt.Errorf("the tool %s returned isError %t (%s), want %t", name, v.IsError, trunc(v.Content[0].Text, 200), refused)
	}
	return v.Content[0].Text, nil
}

package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The tokens the fake cluster mints: of the default audience and of the
// audience access-review for the check's own account, and of the audience
// access-review for the review agent.
const (
	g19Plain = "eyJ0.plain.c2ln"
	g19Other = "eyJ0.other.c2ln"
	g19Agent = "eyJ0.agent.c2ln"
)

var (
	g19Bearer = regexp.MustCompile(`'Authorization: Bearer ([^']+)'`)
	g19Body   = regexp.MustCompile(`printf '%s' '([^']*)'; }`)
)

// g19Cluster is a cluster with the access controller serving the review tools
// for check ACC-G19; defect names what it does wrong.
type g19Cluster struct {
	defect  string
	scripts []string // the scripts the check ran in the dial pod
	calls   []string
}

func (f *g19Cluster) kubectl(r kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	f.calls = append(f.calls, r.ID+": "+strings.Join(args, " "))
	in := ""
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		in = string(b)
	}
	cmd := strings.Join(args, " ")
	switch {
	case cmd == "get deployment access-controller -n guacamole -o json":
		return []byte(f.deployment()), nil
	case cmd == "get service access-controller -n guacamole -o json":
		typ, node := "ClusterIP", ""
		switch f.defect {
		case "load balancer":
			typ = "LoadBalancer"
		case "node port on review":
			node = `, "nodePort": 30080`
		}
		return []byte(`{"spec": {"type": "` + typ + `", "ports": [{"name": "http", "port": 8080, "targetPort": "http"},
			{"name": "internal", "port": 8081, "targetPort": "internal"}, {"name": "review", "port": 8082, "targetPort": "review"` + node + `}]}}`), nil
	case cmd == "-n model-gateway get agentgatewaymodels.agentgateway.dev models-b --ignore-not-found -o json":
		switch f.defect {
		case "model read error":
			return nil, errors.New(`[region-a] kubectl -n model-gateway get agentgatewaymodels.agentgateway.dev models-b: exit status 1: Error from server (Forbidden): forbidden`)
		case "model kind not served":
			return nil, errors.New(`[region-a] kubectl -n model-gateway get: exit status 1: error: the server doesn't have a resource type "agentgatewaymodels"`)
		case "model not there":
			return nil, nil
		}
		return []byte(`{"metadata": {"name": "models-b", "labels": {"catalyst.openova.io/model-backend": "` + f.backend() + `"}}}`), nil
	case strings.HasPrefix(cmd, "-n acc-g19-") && strings.HasSuffix(cmd, " create token acc-g19 --duration=10m"):
		return []byte(g19Plain + "\n"), nil
	case strings.HasPrefix(cmd, "-n acc-g19-") && strings.HasSuffix(cmd, " create token acc-g19 --duration=10m --audience=access-review"):
		return []byte(g19Other + "\n"), nil
	case cmd == "-n agenity create token access-review --duration=10m --audience=access-review":
		return []byte(g19Agent + "\n"), nil
	case strings.HasPrefix(cmd, "-n guacamole exec -i pol-dial-") && strings.HasSuffix(cmd, " -c dial -- sh -s"):
		f.scripts = append(f.scripts, in)
		return []byte(f.reply(in)), nil
	case strings.HasPrefix(cmd, "create namespace acc-g19-"), strings.HasPrefix(cmd, "-n acc-g19-") && strings.HasSuffix(cmd, " create serviceaccount acc-g19"),
		cmd == "-n guacamole create -f -", strings.HasPrefix(cmd, "-n guacamole wait --for=condition=Ready pod/pol-dial-"),
		strings.HasPrefix(cmd, "delete namespace acc-g19-"), strings.HasPrefix(cmd, "-n guacamole delete pod pol-dial-"):
		return nil, nil
	}
	return nil, errors.New("the fake cluster does not know: " + cmd)
}

// backend is the back end of the model the review's alias names.
func (f *g19Cluster) backend() string {
	if f.defect == "fence open on upstream" || f.defect == "upstream model" {
		return "upstream"
	}
	return "selfhosted"
}

// agent is whether the controller has a review agent.
func (f *g19Cluster) agent() bool { return f.defect != "no agent" }

func (f *g19Cluster) deployment() string {
	args := []string{"--leader-elect", "--review-model-namespace=model-gateway"}
	switch f.defect {
	case "no review address":
	case "other review address":
		args = append(args, "--review-address=:9090")
	default:
		args = append(args, "--review-address=:8082")
	}
	if f.defect != "no alias" {
		args = append(args, "--review-model-alias=models-b")
	}
	if f.agent() {
		args = append(args, "--review-agent-namespace=agenity", "--review-agent-service-account=access-review")
	}
	list, _ := json.Marshal(args)
	ports := `{"name": "http", "containerPort": 8080, "protocol": "TCP"}`
	if f.defect != "no container port" {
		ports += `, {"name": "review", "containerPort": 8082, "protocol": "TCP"}`
	}
	return `{"spec": {"template": {"spec": {"containers": [{"name": "controller", "args": ` + string(list) + `, "ports": [` + ports + `]}]}}}}`
}

// reply is what the dial pod prints for a script: the controller's answer to
// the request in it, as the real controller gives it, unless a defect says
// otherwise.
func (f *g19Cluster) reply(script string) string {
	if f.defect == "no reply" {
		return "rc=1\nnc: bad address 'access-controller.guacamole.svc.cluster.local'\n"
	}
	token := ""
	if m := g19Bearer.FindStringSubmatch(script); m != nil {
		token = m[1]
	}
	body := ""
	if m := g19Body.FindStringSubmatch(script); m != nil {
		body = m[1]
	}
	answer := func(status, auth, json string) string {
		head := "HTTP/1.0 " + status + "\r\nContent-Type: application/json\r\n"
		if auth != "" {
			head += "Www-Authenticate: " + auth + "\r\n"
		}
		return "rc=0\n" + head + "\r\n" + json + "\n"
	}
	isAgent := token == g19Agent || (token == "" && f.defect == "open without token") ||
		(token == g19Plain && f.defect == "default audience accepted") || (token == g19Other && f.defect == "other account accepted")
	switch {
	case !isAgent && token == "":
		return answer("401 Unauthorized", `Bearer realm="access-review"`, `{"error":"unauthenticated","message":"m"}`)
	case !isAgent && token == g19Plain:
		return answer("401 Unauthorized", `Bearer realm="access-review", error="invalid_token"`, `{"error":"unauthenticated","message":"m"}`)
	case !f.agent():
		return answer("403 Forbidden", "", `{"error":"no-agent","message":"m"}`)
	case !isAgent:
		return answer("403 Forbidden", "", `{"error":"not-agent","message":"m"}`)
	case strings.Contains(body, `"method":"tools/list"`):
		tools := slices.Clone(accG19Tools)
		if f.defect == "tool missing" {
			tools = tools[1:]
		}
		list := []string{}
		for _, t := range tools {
			list = append(list, `{"name":"`+t+`","description":"d","inputSchema":{}}`)
		}
		return answer("200 OK", "", `{"jsonrpc":"2.0","id":1,"result":{"tools":[`+strings.Join(list, ",")+`]}}`)
	case strings.Contains(body, `"method":"tools/call"`):
		open := f.defect != "no alias" && f.defect != "model kind not served" && f.defect != "model not there" && f.backend() == "selfhosted"
		switch f.defect {
		case "fence open on upstream":
			open = true
		case "fence closed on selfhosted":
			open = false
		}
		code := "model-not-in-sovereign"
		if open {
			code = "not-found"
		}
		text, _ := json.Marshal(map[string]string{"error": code, "message": "m"})
		result, _ := json.Marshal(map[string]any{"content": []map[string]string{{"type": "text", "text": string(text)}}, "isError": true})
		return answer("200 OK", "", `{"jsonrpc":"2.0","id":2,"result":`+string(result)+`}`)
	}
	return answer("200 OK", "", `{"jsonrpc":"2.0","id":null,"error":{"code":-32601,"message":"no method"}}`)
}

func TestAccG19Check(t *testing.T) {
	if _, ok := registry[accG19ID]; !ok || accG19ID != "ACC-G19" {
		t.Fatalf("check %s is not registered", accG19ID)
	}
	root := filepath.Join("..", "..", "..", "..", "..") // the fixtures of this repository
	for defect, want := range map[string]string{
		"":                           "",
		"no alias":                   "",
		"model kind not served":      "",
		"model not there":            "",
		"upstream model":             "",
		"no review address":          `ACC-G19.1: the controller's --review-address is "", want ":8082"`,
		"other review address":       `ACC-G19.1: the controller's --review-address is ":9090", want ":8082"`,
		"no container port":          "ACC-G19.1: the controller's container has no port named review",
		"load balancer":              `ACC-G19.2: the Service access-controller is of type "LoadBalancer", want ClusterIP`,
		"node port on review":        `ACC-G19.2: the port "review" of the Service access-controller has the node port 30080`,
		"open without token":         "ACC-G19.3: POST /mcp without a token gave HTTP 200",
		"default audience accepted":  "ACC-G19.3: POST /mcp with a token of the default audience gave HTTP 200",
		"other account accepted":     "ACC-G19.3: POST /mcp with a token of the audience access-review of acc-g19-",
		"no reply":                   "ACC-G19.3: the review port gave no HTTP reply (rc=1)",
		"no agent":                   "ACC-G19.4: no review agent is configured",
		"model read error":           "ACC-G19.4: read the model model-gateway/models-b: ",
		"tool missing":               "ACC-G19.4: tools/list gave [access_session_frame",
		"fence open on upstream":     `ACC-G19.4: a call of access_session_rule_matches on a session that does not exist gave isError true, error "not-found"; want the refusal "model-not-in-sovereign"`,
		"fence closed on selfhosted": `ACC-G19.4: a call of access_session_rule_matches on a session that does not exist gave isError true, error "model-not-in-sovereign"; want the refusal "not-found"`,
	} {
		f := &g19Cluster{defect: defect}
		c := accG19Check{kubectl: f.kubectl, now: func() time.Time { return time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC) }}
		r := runCheck(t, "none", c, &CheckContext{RepoRoot: root})
		got, failed := r.run.Checks[0], []string{}
		for _, s := range r.run.Steps {
			if s.Status == Fail {
				failed = append(failed, s.ID+": "+s.Error)
			}
		}
		calls := strings.Join(f.calls, "\n")
		record, _ := json.Marshal(r.run)
		switch {
		case want == "" && (got.Status != Pass || len(r.run.Steps) != 4):
			t.Errorf("%q: want PASS with 4 steps, got %s with %d steps: %v", defect, got.Status, len(r.run.Steps), failed)
		case want != "" && (got.Status != Fail || !slices.ContainsFunc(failed, func(s string) bool { return strings.HasPrefix(s, want) })):
			t.Errorf("%s: want a failed step %q, got %s: %v", defect, want, got.Status, failed)
		case strings.Contains(calls, "create namespace acc-g19-") && !strings.Contains(calls, "region-a: delete namespace acc-g19-"):
			t.Errorf("%s: the namespace of the check is not deleted: %s", defect, calls)
		case strings.Contains(calls, "-n guacamole create -f -") && !strings.Contains(calls, "region-a: -n guacamole delete pod pol-dial-"):
			t.Errorf("%s: the dial pod is not deleted: %s", defect, calls)
		case strings.Contains(calls, "eyJ0") || strings.Contains(string(record), "eyJ0"):
			t.Errorf("%s: a token is in an argument or in the record:\n%s\n%s", defect, calls, record)
		}
		if defect == "load balancer" && strings.Contains(calls, "create namespace") {
			t.Errorf("a Service that is not ClusterIP still let the check create objects: %s", calls)
		}
		if defect != "" {
			continue
		}
		if len(f.scripts) != 5 {
			t.Fatalf("a healthy cluster: want 5 requests, got %d", len(f.scripts))
		}
		for i, part := range []string{"", "Authorization: Bearer " + g19Plain, "Authorization: Bearer " + g19Other, "Authorization: Bearer " + g19Agent, "Authorization: Bearer " + g19Agent} {
			s := f.scripts[i]
			if !strings.Contains(s, part) || (part == "" && strings.Contains(s, "Authorization")) {
				t.Errorf("request %d lacks %q, or has a token it should not have:\n%s", i+1, part, s)
			}
			for _, need := range []string{"'POST /mcp HTTP/1.0'", "'Host: access-controller.guacamole.svc.cluster.local:8082'", "| nc -w 10 access-controller.guacamole.svc.cluster.local 8082 2>&1)"} {
				if !strings.Contains(s, need) {
					t.Errorf("request %d lacks %q:\n%s", i+1, need, s)
				}
			}
		}
		if !strings.Contains(f.scripts[4], `"name":"access_session_rule_matches","arguments":{"uid":"acc-g19-20261214t090000z-`) {
			t.Errorf("the tool call does not name a session of the run:\n%s", f.scripts[4])
		}
	}
}

// TestAccG19Parse reads the replies of the review port.
func TestAccG19Parse(t *testing.T) {
	r, err := accG19Parse("rc=0\nHTTP/1.0 401 Unauthorized\r\nWWW-Authenticate: Bearer realm=\"access-review\"\r\n\r\n{\"error\":\"unauthenticated\"}\n")
	if err != nil || r.Status != 401 || r.Auth != `Bearer realm="access-review"` || r.Code != "unauthenticated" {
		t.Errorf("a 401: got %+v, %v", r, err)
	}
	if r, err = accG19Parse("rc=0\nHTTP/1.1 200 OK\r\n\r\n{\"jsonrpc\":\"2.0\",\"error\":{\"code\":-32601}}\n"); err != nil || r.Status != 200 || r.Code != "" || r.Auth != "" {
		t.Errorf("a JSON-RPC error is not a refusal code: got %+v, %v", r, err)
	}
	if _, err = accG19Parse("rc=1\nnc: timed out\n"); err == nil || !strings.Contains(err.Error(), "no HTTP reply (rc=1)") {
		t.Errorf("no reply: got %v", err)
	}
	if _, err = accG19Script("eyJ0.a b", accG19List); err == nil {
		t.Error("a token with a space is put in the script")
	}
	if _, err = accG19Script("", `{"a":"'"}`); err == nil {
		t.Error("a body with a single quote is put in the script")
	}
	if code, isError, err := accG19Refusal(accG19Reply{Status: 200, Body: `{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"no tool"}}`}); err == nil || isError || code != "" {
		t.Errorf("a JSON-RPC error of the tool call: got %q %v %v", code, isError, err)
	}
	if got := accG19Redact("kubectl exec: eyJ0.x.y refused", "eyJ0.x.y"); got != "kubectl exec: <token> refused" {
		t.Errorf("redact: got %q", got)
	}
}

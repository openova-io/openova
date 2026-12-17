package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check ACC-G19, the review tools are fenced (ADR-0033). In the primary region
// it reads how the access controller serves the review tools: the flag
// --review-address=:8082 and the container port review of the Deployment
// access-controller, and the port review of its Service, which must be of type
// ClusterIP with no node port. Then, from a dial pod of namespace guacamole
// (the Dialer of NET-G06; namespace guacamole admits its own pods), it POSTs a
// tools/list request to /mcp on port 8082 three times, each of which must be
// refused: without a token (401, realm access-review), with a token of the
// default audience (401, invalid_token) and with a token of the audience
// access-review of an account the check makes in a namespace of its own, which
// is not the review agent's (403). Last, with a token of the audience
// access-review of the review agent's account, the six tools must be listed,
// and a call of access_session_rule_matches on a session that does not exist
// must be refused with model-not-in-sovereign unless the model alias of the
// review names a model of the model gateway whose back end keeps data inside
// the Sovereign (docs/contracts/model-contract.md), in which case the refusal
// is not-found. While no review agent is configured the fence is not measured
// and the step fails. Every object the check creates is deleted at its end;
// a token is minted for ten minutes and never leaves the exec's standard input.
const (
	accG19ID       = "ACC-G19"
	accG19NS       = "guacamole"
	accG19Service  = "access-controller"
	accG19Port     = 8082
	accG19Audience = "access-review"
	accG19Account  = "acc-g19"
	accG19Backend  = "catalyst.openova.io/model-backend"
	accG19Closed   = "model-not-in-sovereign"
	accG19Open     = "not-found"
	accG19List     = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
)

// accG19Tools are the six review tools, the frame tool among them (ACC-G20).
var accG19Tools = []string{"access_session_add_finding", "access_session_frame", "access_session_get", "access_session_rule_matches", "access_session_set_review", "access_session_text"}

// accG19InSovereign are the back ends of a model of the model gateway that
// keep a request inside the Sovereign; simulation and upstream send it out.
var accG19InSovereign = []string{"selfhosted", "stub", "embedding", "rerank", "transcription"}

var (
	accG19Token  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	accG19Status = regexp.MustCompile(`(?m)^HTTP/1\.[01] (\d{3})`)
	accG19Auth   = regexp.MustCompile(`(?im)^www-authenticate:[ \t]*(.*?)\r?$`)
)

type accG19Check struct {
	kubectl kubectlFunc
	now     func() time.Time
}

func init() { RegisterCheck(accG19Check{kubectl: kube.Region.Run, now: time.Now}) }

func (accG19Check) ID() string { return accG19ID }

// accG19Config is what the controller's flags say of the review tools.
type accG19Config struct {
	Alias          string `json:"modelAlias"`
	ModelNamespace string `json:"modelNamespace"`
	AgentNamespace string `json:"agentNamespace"`
	AgentAccount   string `json:"agentServiceAccount"`
}

// accG19Reply is one reply of the review port.
type accG19Reply struct {
	Status int    `json:"status"`
	Auth   string `json:"wwwAuthenticate,omitempty"`
	Code   string `json:"error,omitempty"`
	Body   string `json:"-"`
}

func (c accG19Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	run := strings.ToLower(NewRunID(c.now()))
	ns := "acc-g19-" + run
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	defer func() {
		_, _ = c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
	}()
	d := &Dialer{Kubectl: c.kubectl, Region: region, Run: run}
	from := DialSource{Namespace: accG19NS, Labels: map[string]string{"acc-check": "acc-g19"}}
	defer func() { _ = d.Stop(ctx) }()
	var cfg accG19Config
	if !checkStep(rec, accG19ID, 1, "the access controller serves the review tools on port 8082 (--review-address=:8082, container port review)", func(ev Evidence) error {
		var err error
		cfg, err = c.config(ctx, region, ev)
		return err
	}) {
		return nil
	}
	if !checkStep(rec, accG19ID, 2, "the Service access-controller is of type ClusterIP and has the port review 8082, with no node port", func(ev Evidence) error {
		return c.service(ctx, region, ev)
	}) {
		return nil
	}
	checkStep(rec, accG19ID, 3, "from a dial pod of namespace guacamole, POST /mcp on port 8082 is refused without a token (401), with a token of the default audience (401) and with a token of the audience access-review of another account (403)", func(ev Evidence) error {
		return c.refusals(ctx, region, d, from, ns, ev)
	})
	checkStep(rec, accG19ID, 4, "with the review agent's token the six tools are listed, and a tool call is refused with model-not-in-sovereign unless the model alias names a model of an in-Sovereign back end", func(ev Evidence) error {
		return c.fence(ctx, region, d, from, cfg, run, ev)
	})
	return nil
}

// config reads the flags and the port of the review tools from the container
// controller of the Deployment access-controller.
func (c accG19Check) config(ctx context.Context, region kube.Region, ev Evidence) (accG19Config, error) {
	var dep kube.Object
	if err := (accG13Check{kubectl: c.kubectl}).get(ctx, region, &dep, "deployment", accG19Service, "-n", accG19NS); err != nil {
		return accG19Config{}, err
	}
	var ct kube.Object
	for _, x := range dep.Objects("spec", "template", "spec", "containers") {
		if x.Str("name") == "controller" {
			ct = x
		}
	}
	if ct == nil {
		return accG19Config{}, errors.New("the Deployment access-controller has no container named controller")
	}
	flags := map[string]string{}
	list, _ := ct.Get("args").([]any)
	for _, x := range list {
		a, _ := x.(string)
		if k, v, ok := strings.Cut(a, "="); ok && strings.HasPrefix(k, "--review-") {
			flags[k] = v
		}
	}
	cfg := accG19Config{Alias: flags["--review-model-alias"], ModelNamespace: flags["--review-model-namespace"],
		AgentNamespace: flags["--review-agent-namespace"], AgentAccount: flags["--review-agent-service-account"]}
	if cfg.ModelNamespace == "" {
		cfg.ModelNamespace = "model-gateway" // the controller's default
	}
	ev["reviewAddress"], ev["config"] = flags["--review-address"], cfg
	if flags["--review-address"] != ":"+strconv.Itoa(accG19Port) {
		return cfg, fmt.Errorf("the controller's --review-address is %q, want %q", flags["--review-address"], ":"+strconv.Itoa(accG19Port))
	}
	for _, p := range ct.Objects("ports") {
		if p.Str("name") == "review" {
			ev["containerPort"] = p
			if p.Int("containerPort") != accG19Port || (p.Str("protocol") != "" && p.Str("protocol") != "TCP") {
				return cfg, fmt.Errorf("the controller's container port review is %d/%s, want %d/TCP", p.Int("containerPort"), p.Str("protocol"), accG19Port)
			}
			return cfg, nil
		}
	}
	return cfg, errors.New("the controller's container has no port named review")
}

// service reads the Service access-controller: of type ClusterIP, no port with
// a node port, and the port review 8082 to the container port review.
func (c accG19Check) service(ctx context.Context, region kube.Region, ev Evidence) error {
	var svc kube.Object
	if err := (accG13Check{kubectl: c.kubectl}).get(ctx, region, &svc, "service", accG19Service, "-n", accG19NS); err != nil {
		return err
	}
	ev["type"], ev["ports"] = svc.Str("spec", "type"), svc.Get("spec", "ports")
	if t := svc.Str("spec", "type"); t != "ClusterIP" {
		return fmt.Errorf("the Service access-controller is of type %q, want ClusterIP", t)
	}
	found := false
	for _, p := range svc.Objects("spec", "ports") {
		if p.Int("nodePort") != 0 {
			return fmt.Errorf("the port %q of the Service access-controller has the node port %d", p.Str("name"), p.Int("nodePort"))
		}
		if p.Str("name") != "review" {
			continue
		}
		target := p.Get("targetPort")
		if p.Int("port") != accG19Port || (target != "review" && target != float64(accG19Port)) {
			return fmt.Errorf("the Service's port review is %d to %v, want %d to the container port review", p.Int("port"), target, accG19Port)
		}
		found = true
	}
	if !found {
		return errors.New("the Service access-controller has no port named review")
	}
	return nil
}

// refusals makes an account of its own, starts the dial pod and POSTs to the
// review port without a token, with a token of the default audience and with
// a token of the audience access-review of that account.
func (c accG19Check) refusals(ctx context.Context, region kube.Region, d *Dialer, from DialSource, ns string, ev Evidence) error {
	if _, err := c.kubectl(region, ctx, nil, "create", "namespace", ns); err != nil {
		return err
	}
	if _, err := c.kubectl(region, ctx, nil, "-n", ns, "create", "serviceaccount", accG19Account); err != nil {
		return err
	}
	if err := d.Start(ctx, []DialSource{from}); err != nil {
		return err
	}
	ev["dialPods"] = d.Pods()
	plain, err := c.token(ctx, region, ns, accG19Account, false)
	if err != nil {
		return err
	}
	scoped, err := c.token(ctx, region, ns, accG19Account, true)
	if err != nil {
		return err
	}
	for _, tc := range []struct {
		key, what, token string
		status           int
		codes            []string
		auth             string
	}{
		{"noToken", "without a token", "", 401, []string{"unauthenticated"}, `Bearer realm="` + accG19Audience + `"`},
		{"defaultAudience", "with a token of the default audience", plain, 401, []string{"unauthenticated"}, `Bearer realm="` + accG19Audience + `", error="invalid_token"`},
		{"otherAccount", "with a token of the audience access-review of " + ns + "/" + accG19Account, scoped, 403, []string{"no-agent", "not-agent"}, ""},
	} {
		r, err := c.probe(ctx, d, from, tc.token, accG19List)
		if err != nil {
			return err
		}
		ev[tc.key] = r
		if r.Status != tc.status || !slices.Contains(tc.codes, r.Code) || !strings.Contains(r.Auth, tc.auth) {
			return fmt.Errorf("POST /mcp %s gave HTTP %d, error %q, WWW-Authenticate %q; want %d, error %s, WWW-Authenticate holding %q",
				tc.what, r.Status, r.Code, r.Auth, tc.status, strings.Join(tc.codes, " or "), tc.auth)
		}
	}
	return nil
}

// fence lists the tools and calls one with the review agent's token, and
// compares the call's refusal with the one the model alias calls for.
func (c accG19Check) fence(ctx context.Context, region kube.Region, d *Dialer, from DialSource, cfg accG19Config, run string, ev Evidence) error {
	if cfg.AgentNamespace == "" || cfg.AgentAccount == "" {
		return errors.New("no review agent is configured (--review-agent-namespace and --review-agent-service-account are empty), so the fence was not measured")
	}
	want, err := c.expected(ctx, region, cfg, ev)
	if err != nil {
		return err
	}
	ev["want"] = want
	token, err := c.token(ctx, region, cfg.AgentNamespace, cfg.AgentAccount, true)
	if err != nil {
		return err
	}
	r, err := c.probe(ctx, d, from, token, accG19List)
	if err != nil {
		return err
	}
	if r.Status != 200 {
		return fmt.Errorf("tools/list with the review agent's token gave HTTP %d (%s), want 200", r.Status, accG19Cut(r.Body))
	}
	var list struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(r.Body), &list); err != nil {
		return fmt.Errorf("the reply of tools/list is not JSON: %v", err)
	}
	names := []string{}
	for _, t := range list.Result.Tools {
		names = append(names, t.Name)
	}
	slices.Sort(names)
	ev["tools"] = names
	if !slices.Equal(names, accG19Tools) {
		return fmt.Errorf("tools/list gave %v, want %v", names, accG19Tools)
	}
	body := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"access_session_rule_matches","arguments":{"uid":"acc-g19-` + run + `"}}}`
	if r, err = c.probe(ctx, d, from, token, body); err != nil {
		return err
	}
	code, isError, err := accG19Refusal(r)
	ev["call"] = map[string]any{"status": r.Status, "isError": isError, "error": code}
	if err != nil {
		return err
	}
	if !isError || code != want {
		return fmt.Errorf("a call of access_session_rule_matches on a session that does not exist gave isError %v, error %q; want the refusal %q", isError, code, want)
	}
	return nil
}

// expected gives the refusal of a call on a session that does not exist:
// model-not-in-sovereign while the alias names no model of an in-Sovereign
// back end, not-found when it does. A read that fails for another reason
// than the model or its kind being really not there is returned.
func (c accG19Check) expected(ctx context.Context, region kube.Region, cfg accG19Config, ev Evidence) (string, error) {
	if cfg.Alias == "" {
		ev["model"] = "no alias is set"
		return accG19Closed, nil
	}
	name := cfg.ModelNamespace + "/" + cfg.Alias
	out, err := c.kubectl(region, ctx, nil, "-n", cfg.ModelNamespace, "get", "agentgatewaymodels.agentgateway.dev", cfg.Alias, "--ignore-not-found", "-o", "json")
	switch {
	case err != nil && strings.Contains(err.Error(), "doesn't have a resource type"):
		ev["model"] = "the kind AgentgatewayModel is not served"
		return accG19Closed, nil
	case err != nil:
		return "", fmt.Errorf("read the model %s: %w", name, err)
	case strings.TrimSpace(string(out)) == "":
		ev["model"] = name + " is not there"
		return accG19Closed, nil
	}
	var m kube.Object
	if err := json.Unmarshal(out, &m); err != nil {
		return "", fmt.Errorf("the model %s is not JSON: %v", name, err)
	}
	backend := m.Str("metadata", "labels", accG19Backend)
	ev["model"] = map[string]string{"name": name, "backend": backend}
	if slices.Contains(accG19InSovereign, backend) {
		return accG19Open, nil
	}
	return accG19Closed, nil
}

// token mints a token of the account ns/sa for ten minutes, of the audience
// access-review when scoped is true and of the default audience otherwise.
func (c accG19Check) token(ctx context.Context, region kube.Region, ns, sa string, scoped bool) (string, error) {
	args := []string{"-n", ns, "create", "token", sa, "--duration=10m"}
	if scoped {
		args = append(args, "--audience="+accG19Audience)
	}
	out, err := c.kubectl(region, ctx, nil, args...)
	if err != nil {
		return "", fmt.Errorf("mint a token of %s/%s: %w", ns, sa, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// probe POSTs body to /mcp on the review port from the dial pod, with the
// bearer token when one is given. The request goes over nc as HTTP/1.0, so
// the reply's status line, headers and body all come back: the token is in the
// script on the exec's standard input only, and never in an error.
func (c accG19Check) probe(ctx context.Context, d *Dialer, from DialSource, token, body string) (accG19Reply, error) {
	p, ok := d.pods[from.key()]
	if !ok {
		return accG19Reply{}, errors.New("no dial pod was started in namespace " + from.Namespace + ", so the review port was not measured")
	}
	script, err := accG19Script(token, body)
	if err != nil {
		return accG19Reply{}, err
	}
	out, err := d.Kubectl(d.Region, ctx, strings.NewReader(script), "-n", p.namespace, "exec", "-i", p.name, "-c", "dial", "--", "sh", "-s")
	if err != nil {
		return accG19Reply{}, fmt.Errorf("run the request in %s/%s: %s", p.namespace, p.name, accG19Redact(err.Error(), token))
	}
	return accG19Parse(accG19Redact(string(out), token))
}

// accG19Script is the shell script that sends the request with nc and prints
// nc's exit status and the reply; it always exits 0.
func accG19Script(token, body string) (string, error) {
	return accG19Request(accG19Service, accG19Port, "/mcp", token, body)
}

// accG19Request is the script of accG19Script for a POST of body to path on
// the port of the Service svc of namespace guacamole.
func accG19Request(svc string, p int, path, token, body string) (string, error) {
	if strings.Contains(body, "'") {
		return "", errors.New("the request body has a single quote")
	}
	host := DialTarget{Namespace: accG19NS, Service: svc, Port: p}.Host()
	port := strconv.Itoa(p)
	lines := []string{"POST " + path + " HTTP/1.0", "Host: " + host + ":" + port, "Content-Type: application/json", "Content-Length: " + strconv.Itoa(len(body))}
	if token != "" {
		if !accG19Token.MatchString(token) {
			return "", errors.New("the token has characters other than A-Z a-z 0-9 . _ -")
		}
		lines = append(lines, "Authorization: Bearer "+token)
	}
	var b strings.Builder
	b.WriteString(`out=$({ printf '%s\r\n'`)
	for _, l := range append(lines, "") {
		b.WriteString(" '" + l + "'")
	}
	b.WriteString("; printf '%s' '" + body + "'; } | nc -w 10 " + host + " " + port + " 2>&1)\n")
	b.WriteString("rc=$?\necho \"rc=$rc\"\nprintf '%s\\n' \"$out\"\n")
	return b.String(), nil
}

// accG19Parse reads the output of accG19Script.
func accG19Parse(out string) (accG19Reply, error) {
	rc, rest, _ := strings.Cut(out, "\n")
	head, body, _ := strings.Cut(rest, "\r\n\r\n")
	m := accG19Status.FindStringSubmatch(head)
	if m == nil {
		return accG19Reply{}, fmt.Errorf("the review port gave no HTTP reply (%s): %q", strings.TrimSpace(rc), accG19Cut(rest))
	}
	status, _ := strconv.Atoi(m[1])
	r := accG19Reply{Status: status, Body: strings.TrimSpace(body)}
	if a := accG19Auth.FindStringSubmatch(head); a != nil {
		r.Auth = a[1]
	}
	var v struct {
		Error any `json:"error"`
	}
	if json.Unmarshal([]byte(r.Body), &v) == nil {
		r.Code, _ = v.Error.(string)
	}
	return r, nil
}

// accG19Refusal reads the result of a tool call: the error code of its text
// and whether it is a refusal.
func accG19Refusal(r accG19Reply) (string, bool, error) {
	if r.Status != 200 {
		return "", false, fmt.Errorf("the tool call gave HTTP %d (%s), want 200", r.Status, accG19Cut(r.Body))
	}
	var resp struct {
		Result *struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(r.Body), &resp); err != nil {
		return "", false, fmt.Errorf("the reply of the tool call is not JSON: %v", err)
	}
	if resp.Error != nil {
		return "", false, fmt.Errorf("the tool call gave the JSON-RPC error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	if resp.Result == nil || len(resp.Result.Content) == 0 {
		return "", false, errors.New("the reply of the tool call has no content")
	}
	var text struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal([]byte(resp.Result.Content[0].Text), &text)
	return text.Error, resp.Result.IsError, nil
}

// accG19Redact replaces the token in s.
func accG19Redact(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "<token>")
}

// accG19Cut shortens s for an error message.
func accG19Cut(s string) string {
	if len(s) > 300 {
		return s[:300] + "..."
	}
	return s
}

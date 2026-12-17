package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check ACC-G20, the frame tool of the review agents. In the primary region it
// reads the frame renderer: the Deployment access-frame-renderer of namespace
// guacamole runs one ready replica of an image pinned by digest that answers
// the access controller's account alone (--caller), and the controller calls
// it on port 8090 with a projected token of the audience access-frame. The
// Service access-frame-renderer must be of type ClusterIP with no node port.
// From a dial pod of namespace guacamole (the Dialer of NET-G06) it POSTs a
// frame request to the renderer three times, each of which must be refused
// before a byte of a recording is read: without a token (401, realm
// access-frame), with a token of the default audience (401, invalid_token) and
// with a token of the audience access-frame of an account the check makes in a
// namespace of its own (403, forbidden, at the token review). Last, with the
// review agent's token, the review tools must list access_session_frame, and a
// frame of a session that does not exist must be refused as check ACC-G19 says
// a call of a review tool is. While the renderer's image is not published the
// chart renders no renderer and the check fails at its first step. Every object
// the check creates is deleted at its end; a token is minted for ten minutes
// and never leaves the exec's standard input.
const (
	accG20ID       = "ACC-G20"
	accG20Renderer = "access-frame-renderer"
	accG20Port     = 8090
	accG20Audience = "access-frame"
	accG20Account  = "acc-g20"
	accG20Caller   = "--caller=system:serviceaccount:" + accG19NS + ":" + accG19Service
	accG20Request  = `{"prefix":"acc-g20","digest":"sha256:00","stream":"screen-0","offsetMs":0}`
)

type accG20Check struct {
	kubectl kubectlFunc
	now     func() time.Time
}

func init() { RegisterCheck(accG20Check{kubectl: kube.Region.Run, now: time.Now}) }

func (accG20Check) ID() string { return accG20ID }

func (c accG20Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	run := strings.ToLower(NewRunID(c.now()))
	ns := "acc-g20-" + run
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	defer func() {
		_, _ = c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
	}()
	d := &Dialer{Kubectl: c.kubectl, Region: region, Run: run}
	from := DialSource{Namespace: accG19NS, Labels: map[string]string{"acc-check": "acc-g20"}}
	defer func() { _ = d.Stop(ctx) }()
	if !checkStep(rec, accG20ID, 1, "the Deployment access-frame-renderer runs one ready replica of an image pinned by digest that answers the access controller alone, and the controller calls it on port 8090 with a token of the audience access-frame", func(ev Evidence) error {
		return c.renderer(ctx, region, ev)
	}) {
		return nil
	}
	if !checkStep(rec, accG20ID, 2, "the Service access-frame-renderer is of type ClusterIP and has the port http 8090, with no node port", func(ev Evidence) error {
		return c.service(ctx, region, ev)
	}) {
		return nil
	}
	checkStep(rec, accG20ID, 3, "from a dial pod of namespace guacamole, POST /v1/frame on port 8090 is refused without a token (401), with a token of the default audience (401) and with a token of the audience access-frame of another account (403)", func(ev Evidence) error {
		return c.refusals(ctx, region, d, from, ns, ev)
	})
	checkStep(rec, accG20ID, 4, "with the review agent's token the review tools list access_session_frame, and a frame of a session that does not exist is refused as a call of check ACC-G19 is", func(ev Evidence) error {
		return c.tool(ctx, region, d, from, run, ev)
	})
	return nil
}

// renderer reads the Deployment access-frame-renderer and the controller's
// call of it: the flag --frame-renderer-url and the projected token of the
// audience access-frame that --frame-token-file names.
func (c accG20Check) renderer(ctx context.Context, region kube.Region, ev Evidence) error {
	g := accG13Check{kubectl: c.kubectl}
	var dep, ctl kube.Object
	if err := g.get(ctx, region, &dep, "deployment", accG20Renderer, "-n", accG19NS); err != nil {
		return err
	}
	ct := accG20Container(dep, "renderer")
	if ct == nil {
		return errors.New("the Deployment access-frame-renderer has no container named renderer")
	}
	args := accG20Args(ct)
	ev["image"], ev["args"] = ct.Str("image"), args
	ev["replicas"], ev["readyReplicas"] = dep.Int("spec", "replicas"), dep.Int("status", "readyReplicas")
	callers := slices.DeleteFunc(slices.Clone(args), func(a string) bool { return !strings.HasPrefix(a, "--caller=") })
	switch {
	case !strings.Contains(ct.Str("image"), "@sha256:"):
		return fmt.Errorf("the renderer's image %q is not pinned by digest", ct.Str("image"))
	case !slices.Equal(callers, []string{accG20Caller}):
		return fmt.Errorf("the renderer answers %v, want %s alone", callers, accG20Caller)
	case dep.Int("spec", "replicas") != 1 || dep.Int("status", "readyReplicas") != 1:
		return fmt.Errorf("the Deployment access-frame-renderer has %d ready of %d replicas, want 1 of 1", dep.Int("status", "readyReplicas"), dep.Int("spec", "replicas"))
	}
	if err := g.get(ctx, region, &ctl, "deployment", accG19Service, "-n", accG19NS); err != nil {
		return err
	}
	cc := accG20Container(ctl, "controller")
	if cc == nil {
		return errors.New("the Deployment access-controller has no container named controller")
	}
	url := "--frame-renderer-url=http://" + DialTarget{Namespace: accG19NS, Service: accG20Renderer, Port: accG20Port}.Host() + ":" + strconv.Itoa(accG20Port)
	file := ""
	for _, a := range accG20Args(cc) {
		if v, ok := strings.CutPrefix(a, "--frame-token-file="); ok {
			file = v
		}
	}
	ev["controllerTokenFile"] = file
	if !slices.Contains(accG20Args(cc), url) {
		return fmt.Errorf("the access controller's arguments do not hold %s", url)
	}
	if file == "" {
		return errors.New("the access controller has no --frame-token-file")
	}
	volume := ""
	for _, m := range cc.Objects("volumeMounts") {
		if m.Str("mountPath") == path.Dir(file) {
			volume = m.Str("name")
		}
	}
	for _, v := range ctl.Objects("spec", "template", "spec", "volumes") {
		if v.Str("name") != volume || volume == "" {
			continue
		}
		for _, s := range v.Objects("projected", "sources") {
			if s.Str("serviceAccountToken", "path") == path.Base(file) {
				ev["controllerTokenAudience"] = s.Str("serviceAccountToken", "audience")
				if a := s.Str("serviceAccountToken", "audience"); a != accG20Audience {
					return fmt.Errorf("the controller's token %s is of the audience %q, want %s", file, a, accG20Audience)
				}
				return nil
			}
		}
	}
	return fmt.Errorf("the controller's token %s is not a projected token of the audience %s", file, accG20Audience)
}

// service reads the Service access-frame-renderer: of type ClusterIP, no port
// with a node port, and the port http 8090 to the container port http.
func (c accG20Check) service(ctx context.Context, region kube.Region, ev Evidence) error {
	var svc kube.Object
	if err := (accG13Check{kubectl: c.kubectl}).get(ctx, region, &svc, "service", accG20Renderer, "-n", accG19NS); err != nil {
		return err
	}
	ev["type"], ev["ports"] = svc.Str("spec", "type"), svc.Get("spec", "ports")
	if t := svc.Str("spec", "type"); t != "ClusterIP" {
		return fmt.Errorf("the Service access-frame-renderer is of type %q, want ClusterIP", t)
	}
	found := false
	for _, p := range svc.Objects("spec", "ports") {
		if p.Int("nodePort") != 0 {
			return fmt.Errorf("the port %q of the Service access-frame-renderer has the node port %d", p.Str("name"), p.Int("nodePort"))
		}
		target := p.Get("targetPort")
		if p.Str("name") == "http" && p.Int("port") == accG20Port && (target == "http" || target == float64(accG20Port)) {
			found = true
		}
	}
	if !found {
		return errors.New("the Service access-frame-renderer has no port http 8090 to the container port http")
	}
	return nil
}

// refusals makes an account of its own, starts the dial pod and POSTs a frame
// request to the renderer without a token, with a token of the default
// audience and with a token of the audience access-frame of that account.
func (c accG20Check) refusals(ctx context.Context, region kube.Region, d *Dialer, from DialSource, ns string, ev Evidence) error {
	if _, err := c.kubectl(region, ctx, nil, "create", "namespace", ns); err != nil {
		return err
	}
	if _, err := c.kubectl(region, ctx, nil, "-n", ns, "create", "serviceaccount", accG20Account); err != nil {
		return err
	}
	if err := d.Start(ctx, []DialSource{from}); err != nil {
		return err
	}
	ev["dialPods"] = d.Pods()
	var tokens [2]string
	for i, audience := range []string{"", accG20Audience} {
		args := []string{"-n", ns, "create", "token", accG20Account, "--duration=10m"}
		if audience != "" {
			args = append(args, "--audience="+audience)
		}
		out, err := c.kubectl(region, ctx, nil, args...)
		if err != nil {
			return fmt.Errorf("mint a token of %s/%s: %w", ns, accG20Account, err)
		}
		tokens[i] = strings.TrimSpace(string(out))
	}
	for _, tc := range []struct {
		key, what, token, code, auth string
		status                       int
	}{
		{"noToken", "without a token", "", "unauthenticated", `Bearer realm="` + accG20Audience + `"`, 401},
		{"defaultAudience", "with a token of the default audience", tokens[0], "unauthenticated", `Bearer realm="` + accG20Audience + `", error="invalid_token"`, 401},
		{"otherAccount", "with a token of the audience access-frame of " + ns + "/" + accG20Account, tokens[1], "forbidden", "", 403},
	} {
		r, err := c.probe(ctx, d, from, tc.token)
		if err != nil {
			return err
		}
		ev[tc.key] = r
		if r.Status != tc.status || r.Code != tc.code || !strings.Contains(r.Auth, tc.auth) {
			return fmt.Errorf("POST /v1/frame %s gave HTTP %d, error %q, WWW-Authenticate %q; want %d, error %s, WWW-Authenticate holding %q",
				tc.what, r.Status, r.Code, r.Auth, tc.status, tc.code, tc.auth)
		}
	}
	return nil
}

// tool lists the review tools and asks for a frame of a session that does not
// exist with the review agent's token; the refusal is the one check ACC-G19
// expects of the model alias.
func (c accG20Check) tool(ctx context.Context, region kube.Region, d *Dialer, from DialSource, run string, ev Evidence) error {
	g := accG19Check{kubectl: c.kubectl}
	cfg, err := g.config(ctx, region, ev)
	if err != nil {
		return err
	}
	if cfg.AgentNamespace == "" || cfg.AgentAccount == "" {
		return errors.New("no review agent is configured (--review-agent-namespace and --review-agent-service-account are empty), so the frame tool was not measured")
	}
	want, err := g.expected(ctx, region, cfg, ev)
	if err != nil {
		return err
	}
	ev["want"] = want
	token, err := g.token(ctx, region, cfg.AgentNamespace, cfg.AgentAccount, true)
	if err != nil {
		return err
	}
	r, err := g.probe(ctx, d, from, token, accG19List)
	if err != nil {
		return err
	}
	var list struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if r.Status != 200 || json.Unmarshal([]byte(r.Body), &list) != nil {
		return fmt.Errorf("tools/list with the review agent's token gave HTTP %d (%s), want 200 and JSON", r.Status, accG19Cut(r.Body))
	}
	names := []string{}
	for _, t := range list.Result.Tools {
		names = append(names, t.Name)
	}
	ev["tools"] = names
	if !slices.Contains(names, "access_session_frame") {
		return fmt.Errorf("tools/list gave %v, without access_session_frame", names)
	}
	body := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"access_session_frame","arguments":{"uid":"acc-g20-` + run + `","stream":"screen-0","offsetSeconds":0}}}`
	if r, err = g.probe(ctx, d, from, token, body); err != nil {
		return err
	}
	code, isError, err := accG19Refusal(r)
	ev["call"] = map[string]any{"status": r.Status, "isError": isError, "error": code}
	if err != nil {
		return err
	}
	if !isError || code != want {
		return fmt.Errorf("a frame of a session that does not exist gave isError %v, error %q; want the refusal %q", isError, code, want)
	}
	return nil
}

// probe POSTs the frame request to the renderer from the dial pod, with the
// bearer token when one is given; the token is in the script on the exec's
// standard input only, and never in an error.
func (c accG20Check) probe(ctx context.Context, d *Dialer, from DialSource, token string) (accG19Reply, error) {
	p, ok := d.pods[from.key()]
	if !ok {
		return accG19Reply{}, errors.New("no dial pod was started in namespace " + from.Namespace + ", so the renderer was not measured")
	}
	script, err := accG19Request(accG20Renderer, accG20Port, "/v1/frame", token, accG20Request)
	if err != nil {
		return accG19Reply{}, err
	}
	out, err := d.Kubectl(d.Region, ctx, strings.NewReader(script), "-n", p.namespace, "exec", "-i", p.name, "-c", "dial", "--", "sh", "-s")
	if err != nil {
		return accG19Reply{}, fmt.Errorf("run the request in %s/%s: %s", p.namespace, p.name, accG19Redact(err.Error(), token))
	}
	r, err := accG19Parse(accG19Redact(string(out), token))
	if err != nil {
		return r, errors.New(strings.Replace(err.Error(), "the review port", "the renderer's port 8090", 1))
	}
	return r, nil
}

// accG20Container is the container name of the Deployment dep, nil if none.
func accG20Container(dep kube.Object, name string) kube.Object {
	for _, x := range dep.Objects("spec", "template", "spec", "containers") {
		if x.Str("name") == name {
			return x
		}
	}
	return nil
}

// accG20Args are the arguments of the container ct.
func accG20Args(ct kube.Object) []string {
	out := []string{}
	list, _ := ct.Get("args").([]any)
	for _, x := range list {
		if a, ok := x.(string); ok {
			out = append(out, a)
		}
	}
	return out
}

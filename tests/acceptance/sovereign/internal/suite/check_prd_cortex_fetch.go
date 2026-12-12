package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// Check PRD-G02, Ingestion fence. In the test Organization gate-prd-g02 the
// check installs bp-cortex with one git source, "fenced", whose remote is the
// cluster's own API Service (https://kubernetes.default.svc.cluster.local): an
// address in the service range, which the fetch must refuse by rule 3 before
// it connects. It makes the users and clients of check PRD-G01 in the realm of
// gate-prd-g02 (the helpers of check_prd_cortex.go), and then:
//
//   - the NetworkPolicy of the fetch pods (podSelector cortex.openova.io/role
//     fetch) admits no ingress and egress only to DNS (53), HTTPS (443) to
//     ipBlocks that except the private, link-local, shared and loopback ranges,
//     and the result route of the index pod (9091);
//   - the manager starts a sync of fenced (POST /v1/sources/fenced/sync, 202);
//   - the fetch Job it starts runs sandboxed: no retry, a deadline, no API token
//     mounted, no host path, network or namespace, non-root, a read-only root
//     filesystem, no capability, no privilege escalation, CPU and memory limits,
//     no environment variable, no URL with userinfo in its arguments, and a
//     projected token for the audience cortex-internal only;
//   - the source ends in state error, its last error names rule 3, and it holds
//     no document: a failed fetch is not an empty one;
//   - the result route (Service <release>-results, port 9091) refuses a caller
//     with no token and one with a token that is not a fetch Job's, 403 both.
//
// The users and clients are deleted, the forwards stopped and the Organization
// removed at the end, also when a step failed.
const (
	prdG02ID       = "PRD-G02"
	prdG02Org      = "gate-prd-g02"
	prdG02Source   = "fenced"
	prdG02Remote   = "https://kubernetes.default.svc.cluster.local/fence.git"
	prdG02Audience = "cortex-internal"
	prdG02Results  = "/internal/v1/fetch-results"
	prdG02Wait     = 5 * time.Minute
)

// prdG02Excepted are the ranges the HTTPS egress of the fetch pods must except.
var prdG02Excepted = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "100.64.0.0/10", "127.0.0.0/8"}

func init() { RegisterCheck(prdFetchCheck{kubectl: kube.Region.Run}) }

// prdFetchCheck is check PRD-G02; a nil fx is prdLive.
type prdFetchCheck struct {
	kubectl kubectlFunc
	fx      *prdFixture
}

func (prdFetchCheck) ID() string { return prdG02ID }

func (c prdFetchCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	fx := c.fx
	if fx == nil {
		fx = &prdLive
	}
	g, n := &prdG01{c: prdCortexCheck{kubectl: c.kubectl, fx: fx}, fx: fx, region: cc.Regions[0], org: prdG02Org, pass: map[string]string{}, docs: map[string]string{}}, 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, prdG02ID, n, name, fn)
	}
	defer step("the test Organization "+prdG02Org+" is removed", func(Evidence) error { return fx.remove(context.WithoutCancel(ctx), cc, prdG02Org) })
	if !step("the test Organization "+prdG02Org+" is done", func(Evidence) error { return fx.ensure(ctx, cc, prdG02Org) }) {
		return nil
	}
	up := step("the users and clients of the check exist in the realm of "+prdG02Org, func(ev Evidence) error {
		err := g.users(ctx, "up")
		ev["realm"] = g.realm
		return err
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
	var results string
	if !step("bp-cortex is installed in "+prdG02Org+" with the git source fenced, and cortex, its result route and Keycloak are forwarded", func(ev Evidence) error {
		dims, err := prdDeclaredDimensions(ctx, prdServingCheck{kubectl: c.kubectl}, g.region)
		if err != nil {
			return err
		}
		if err := fx.install(ctx, cc, prdG02Org, prdCortexBP, prdCortexApp, prdFetchValues(dims)); err != nil {
			return err
		}
		svc, port, err := g.cortexService(ctx)
		ev["service"], ev["port"] = svc, port
		if err != nil {
			return err
		}
		res := svc + "-results"
		ev["results"] = res
		for _, f := range []struct {
			ns, svc string
			port    int
			addr    *string
		}{{prdG02Org, svc, port, &g.base}, {prdG02Org, res, 9091, &results}, {prdKCNamespace, prdKCService, prdKCPort, &g.kc}} {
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
	step("the NetworkPolicy of the fetch pods admits DNS, HTTPS outside the private ranges and the result route only", func(ev Evidence) error {
		list, err := c.list(ctx, g.region, "networkpolicies")
		if err != nil {
			return err
		}
		for _, np := range list {
			if np.Str("spec", "podSelector", "matchLabels", "cortex.openova.io/role") == "fetch" {
				ev["policy"] = np.Name()
				return prdG02Fence(np)
			}
		}
		return fmt.Errorf("namespace %s holds no NetworkPolicy whose podSelector names cortex.openova.io/role fetch", prdG02Org)
	})
	var token string
	if !step("the manager starts a sync of "+prdG02Source+" and gets 202", func(ev Evidence) error {
		t, err := g.token(ctx, prdClients[0], "manager")
		if err != nil {
			return err
		}
		token = t
		status, out, err := prdCall(ctx, http.MethodPost, g.base+"/v1/sources/"+prdG02Source+"/sync", token, "", nil)
		ev["status"] = status
		if err == nil && status != http.StatusAccepted {
			err = fmt.Errorf("POST /v1/sources/%s/sync answered %d %s, want 202", prdG02Source, status, prdShort(out))
		}
		return err
	}) {
		return nil
	}
	step("the fetch Job runs sandboxed", func(ev Evidence) error {
		var jobs []kube.Object
		err := prdUntil(ctx, g.fx, 2*time.Minute, func() (bool, error) {
			var err error
			jobs, err = c.list(ctx, g.region, "jobs", "-l", "cortex.openova.io/role=fetch")
			return len(jobs) > 0, err
		})
		if err != nil {
			return fmt.Errorf("no fetch Job appeared in %s: %v", prdG02Org, err)
		}
		ev["job"] = jobs[0].Name()
		return prdG02Sandbox(jobs[0])
	})
	step("the source "+prdG02Source+" ends in state error naming rule 3, with no document", func(ev Evidence) error {
		var last error
		err := prdUntil(ctx, g.fx, prdG02Wait, func() (bool, error) {
			status, out, err := prdCall(ctx, http.MethodGet, g.base+"/v1/sources", token, "", nil)
			if err != nil || status != http.StatusOK {
				return false, err
			}
			var done bool
			done, last = prdG02Failed(out, prdG02Source)
			ev["sources"] = prdShort(out)
			return done, nil
		})
		switch {
		case err == nil:
			return last
		case last != nil:
			return fmt.Errorf("%v: %v", err, last)
		}
		return err
	})
	step("the result route refuses a caller without a fetch Job's token, 403 both", func(ev Evidence) error {
		got := map[string]int{}
		for name, bearer := range map[string]string{"no token": "", "the manager's token": token} {
			status, _, err := prdCall(ctx, http.MethodPost, results+prdG02Results, bearer, "application/json", strings.NewReader(`{"runId":"00000000-0000-0000-0000-000000000000","step":"done"}`))
			if err != nil {
				return err
			}
			got[name] = status
		}
		ev["status"] = got
		for name, status := range got {
			if status != http.StatusForbidden {
				return fmt.Errorf("POST %s with %s answered %d, want 403", prdG02Results, name, status)
			}
		}
		return nil
	})
	return nil
}

// prdFetchValues are the parameters of the cortex Application: the one git source, managed by the manager.
func prdFetchValues(dims int) map[string]any {
	return map[string]any{
		"models": map[string]any{"embed": map[string]any{"alias": prdEmbedAlias, "dimensions": dims}, "chat": map[string]any{"alias": modelcontract.ConformanceAlias}},
		"sources": []any{map[string]any{"id": prdG02Source, "title": "Gate check " + prdG02Source,
			"connector": map[string]any{"type": "git", "git": map[string]any{"url": prdG02Remote, "ref": "main"}},
			"access":    map[string]any{"readers": []string{}, "managers": []string{prdPrincipal("manager")}}}},
	}
}

// list reads the objects of resource in the Organization's namespace.
func (c prdFetchCheck) list(ctx context.Context, region kube.Region, resource string, extra ...string) ([]kube.Object, error) {
	out, err := c.kubectl(region, ctx, nil, append([]string{"-n", prdG02Org, "get", resource, "-o", "json"}, extra...)...)
	if err != nil {
		return nil, err
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("the %s of namespace %s are not JSON: %v", resource, prdG02Org, err)
	}
	return l.Items, nil
}

// prdUntil calls done every fx.every until it says true, fails, or within has passed.
func prdUntil(ctx context.Context, fx *prdFixture, within time.Duration, done func() (bool, error)) error {
	end := time.Now().Add(within)
	for {
		ok, err := done()
		switch {
		case err != nil:
			return err
		case ok:
			return nil
		case time.Now().After(end):
			return fmt.Errorf("not within %s", within)
		case ctx.Err() != nil:
			return ctx.Err()
		}
		fx.pause(ctx, fx.every)
	}
}

// prdShort is at most 300 bytes of a body, for an error.
func prdShort(b []byte) string {
	if len(b) > 300 {
		b = b[:300]
	}
	return string(b)
}

// prdG02Fence judges the NetworkPolicy of the fetch pods.
func prdG02Fence(np kube.Object) error {
	types, _ := np.Get("spec", "policyTypes").([]any)
	if !slices.Contains(types, any("Ingress")) || !slices.Contains(types, any("Egress")) {
		return fmt.Errorf("policyTypes %v, want Ingress and Egress", types)
	}
	if in := np.Objects("spec", "ingress"); len(in) > 0 {
		return fmt.Errorf("%d ingress rules, want none", len(in))
	}
	https := false
	for i, rule := range np.Objects("spec", "egress") {
		ports := rule.Objects("ports")
		if len(ports) == 0 {
			return fmt.Errorf("egress rule %d admits every port", i+1)
		}
		for _, p := range ports {
			switch p.Int("port") {
			case 53, 9091:
			case 443:
				https = true
				to := rule.Objects("to")
				if len(to) == 0 {
					return fmt.Errorf("egress rule %d admits 443 to every address", i+1)
				}
				for _, peer := range to {
					block, ok := peer.Get("ipBlock").(map[string]any)
					if !ok {
						return fmt.Errorf("egress rule %d admits 443 to a peer that is not an ipBlock", i+1)
					}
					except, _ := block["except"].([]any)
					for _, r := range prdG02Excepted {
						if !slices.Contains(except, any(r)) {
							return fmt.Errorf("egress rule %d admits 443 to %v without excepting %s", i+1, block["cidr"], r)
						}
					}
				}
			default:
				return fmt.Errorf("egress rule %d admits port %v", i+1, p.Get("port"))
			}
		}
	}
	if !https {
		return errors.New("no egress rule admits 443")
	}
	return nil
}

// prdG02Sandbox judges a fetch Job.
func prdG02Sandbox(job kube.Object) error {
	no := func(v any) bool {
		b, ok := v.(bool)
		return ok && !b
	}
	yes := func(v any) bool {
		b, ok := v.(bool)
		return ok && b
	}
	pod := kube.Object{}
	if m, ok := job.Get("spec", "template", "spec").(map[string]any); ok {
		pod = m
	}
	var bad []string
	if job.Get("spec", "backoffLimit") == nil || job.Int("spec", "backoffLimit") != 0 {
		bad = append(bad, "backoffLimit is not 0")
	}
	if job.Int("spec", "activeDeadlineSeconds") <= 0 {
		bad = append(bad, "no activeDeadlineSeconds")
	}
	if !no(pod.Get("automountServiceAccountToken")) {
		bad = append(bad, "the API token is mounted")
	}
	for _, f := range []string{"hostNetwork", "hostPID", "hostIPC"} {
		if yes(pod.Get(f)) {
			bad = append(bad, f)
		}
	}
	for _, v := range pod.Objects("volumes") {
		if v.Get("hostPath") != nil {
			bad = append(bad, "host path volume "+v.Str("name"))
		}
		for _, s := range v.Objects("projected", "sources") {
			if s.Get("serviceAccountToken") != nil && s.Str("serviceAccountToken", "audience") != prdG02Audience {
				bad = append(bad, "a projected token for audience "+fmt.Sprintf("%q", s.Str("serviceAccountToken", "audience")))
			}
		}
	}
	for _, ct := range pod.Objects("containers") {
		at := "container " + ct.Str("name") + ": "
		sc := kube.Object{}
		if m, ok := ct.Get("securityContext").(map[string]any); ok {
			sc = m
		}
		if !yes(sc.Get("runAsNonRoot")) && !yes(pod.Get("securityContext", "runAsNonRoot")) {
			bad = append(bad, at+"may run as root")
		}
		if !yes(sc.Get("readOnlyRootFilesystem")) {
			bad = append(bad, at+"the root filesystem is writable")
		}
		if !no(sc.Get("allowPrivilegeEscalation")) || yes(sc.Get("privileged")) {
			bad = append(bad, at+"may escalate")
		}
		drop, _ := sc.Get("capabilities", "drop").([]any)
		if add, _ := sc.Get("capabilities", "add").([]any); len(add) > 0 || !slices.Contains(drop, any("ALL")) {
			bad = append(bad, at+"capabilities are not dropped")
		}
		if ct.Str("resources", "limits", "cpu") == "" || ct.Str("resources", "limits", "memory") == "" {
			bad = append(bad, at+"no CPU or memory limit")
		}
		if len(ct.Objects("env")) > 0 || len(ct.Objects("envFrom")) > 0 {
			bad = append(bad, at+"environment variables")
		}
		args, _ := ct.Get("args").([]any)
		for _, a := range args {
			s, _ := a.(string)
			if u, err := url.Parse(strings.TrimPrefix(s[strings.Index(s, "=")+1:], " ")); err == nil && u.User != nil {
				bad = append(bad, at+"a URL with userinfo in the arguments")
			}
		}
	}
	if len(pod.Objects("containers")) == 0 {
		bad = append(bad, "no container")
	}
	if len(bad) > 0 {
		return fmt.Errorf("the fetch Job %s is not sandboxed: %s", job.Name(), strings.Join(bad, "; "))
	}
	return nil
}

// prdG02Failed reads GET /v1/sources: done once source is in state error, and then the error
// when its last error does not name rule 3 or it holds a document.
func prdG02Failed(body []byte, source string) (bool, error) {
	var v struct {
		Items []struct {
			ID        string  `json:"id"`
			State     string  `json:"state"`
			Documents int64   `json:"documents"`
			LastError *string `json:"lastError"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return false, fmt.Errorf("GET /v1/sources is not JSON: %v", err)
	}
	for _, s := range v.Items {
		if s.ID != source {
			continue
		}
		if s.State != "error" {
			return false, fmt.Errorf("source %s is in state %q, want error", source, s.State)
		}
		switch {
		case s.LastError == nil || !strings.Contains(*s.LastError, "rule 3"):
			return true, fmt.Errorf("source %s failed, but its last error %v does not name rule 3", source, s.LastError)
		case s.Documents != 0:
			return true, fmt.Errorf("source %s failed and holds %d documents, want none", source, s.Documents)
		}
		return true, nil
	}
	return false, fmt.Errorf("GET /v1/sources lists no source %s", source)
}

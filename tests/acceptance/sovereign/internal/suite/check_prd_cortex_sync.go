package suite

import (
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

// Check PRD-G11, Scheduled sync and refusals. In the test Organization
// gate-prd-g11 the check installs bp-cortex, by a commit, with one web source,
// "scheduled", whose one page is on the cluster's own API Service
// (https://kubernetes.default.svc.cluster.local/), an address in the service
// range, and whose connector.schedule is every minute. It makes the users and
// clients of check PRD-G01 in the realm of gate-prd-g11 and then, without ever
// calling a product route that starts a sync:
//
//   - the source has one CronJob that runs request-sync every minute in UTC,
//     one run at a time, with no retry, a deadline, no API token and a
//     projected token for the audience cortex-internal only;
//   - a Job of that CronJob ends successful (the index process took its call)
//     and a fetch Job appears in the namespace;
//   - the source ends in state error, its last error names address-not-public
//     (the fetch refused the address before it connected), and it holds no
//     document;
//   - the schedule route (Service <release>-results, port 9091) refuses a
//     caller with no token and one with the manager's token, 403 both.
//
// The users and clients are deleted, the forwards stopped and the Organization
// removed at the end, also when a step failed.
const (
	prdG11ID       = "PRD-G11"
	prdG11Org      = "gate-prd-g11"
	prdG11Source   = "scheduled"
	prdG11Page     = "https://kubernetes.default.svc.cluster.local/"
	prdG11Schedule = "* * * * *"
	prdG11Route    = "/internal/v1/sources/" + prdG11Source + "/sync"
	prdG11Refusal  = "address-not-public"
	prdG11Jobs     = 4 * time.Minute
	prdG11Wait     = 5 * time.Minute
)

func init() { RegisterCheck(prdSyncCheck{kubectl: kube.Region.Run}) }

// prdSyncCheck is check PRD-G11; a nil fx is prdLive.
type prdSyncCheck struct {
	kubectl kubectlFunc
	fx      *prdFixture
}

func (prdSyncCheck) ID() string { return prdG11ID }

func (c prdSyncCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	fx := c.fx
	if fx == nil {
		fx = &prdLive
	}
	g, n := &prdG01{c: prdCortexCheck{kubectl: c.kubectl, fx: fx}, fx: fx, region: cc.Regions[0], org: prdG11Org, pass: map[string]string{}, docs: map[string]string{}}, 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, prdG11ID, n, name, fn)
	}
	defer step("the test Organization "+prdG11Org+" is removed", func(Evidence) error { return fx.remove(context.WithoutCancel(ctx), cc, prdG11Org) })
	if !step("the test Organization "+prdG11Org+" is done", func(Evidence) error { return fx.ensure(ctx, cc, prdG11Org) }) {
		return nil
	}
	up := step("the users and clients of the check exist in the realm of "+prdG11Org, func(ev Evidence) error {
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
	if !step("bp-cortex is installed in "+prdG11Org+" with the web source "+prdG11Source+" synced every minute, and cortex, its schedule route and Keycloak are forwarded", func(ev Evidence) error {
		dims, err := prdDeclaredDimensions(ctx, prdServingCheck{kubectl: c.kubectl}, g.region)
		if err != nil {
			return err
		}
		if err := fx.install(ctx, cc, prdG11Org, prdCortexBP, prdCortexApp, prdSyncValues(dims)); err != nil {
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
		}{{prdG11Org, svc, port, &g.base}, {prdG11Org, res, 9091, &results}, {prdKCNamespace, prdKCService, prdKCPort, &g.kc}} {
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
	var cron string
	if !step("the CronJob of "+prdG11Source+" runs request-sync every minute in UTC, one run at a time, with no API token", func(ev Evidence) error {
		list, err := c.list(ctx, g.region, "cronjobs", "-l", "cortex.openova.io/source="+prdG11Source)
		if err != nil {
			return err
		}
		if len(list) != 1 {
			return fmt.Errorf("namespace %s holds %d CronJobs of source %s, want 1", prdG11Org, len(list), prdG11Source)
		}
		cron = list[0].Name()
		ev["cronjob"] = cron
		return prdG11CronJob(list[0])
	}) && cron == "" {
		return nil
	}
	step("a Job of the CronJob ends successful and a fetch Job runs, with no call of a product route", func(ev Evidence) error {
		var last error
		err := prdUntil(ctx, g.fx, prdG11Jobs, func() (bool, error) {
			jobs, err := c.list(ctx, g.region, "jobs", "-l", "cortex.openova.io/source="+prdG11Source)
			if err != nil {
				return false, err
			}
			job, err := prdG11Asked(jobs, cron)
			if last = err; err != nil {
				return false, nil
			}
			ev["job"] = job
			fetch, err := c.list(ctx, g.region, "jobs", "-l", "cortex.openova.io/role=fetch")
			if err != nil {
				return false, err
			}
			if last = fmt.Errorf("namespace %s holds no fetch Job", prdG11Org); len(fetch) == 0 {
				return false, nil
			}
			ev["fetch"], last = fetch[0].Name(), nil
			return true, nil
		})
		if err != nil && last != nil {
			return fmt.Errorf("%v: %v", err, last)
		}
		return err
	})
	var token string
	if !step("the manager gets a token", func(Evidence) error {
		var err error
		token, err = g.token(ctx, prdClients[0], "manager")
		return err
	}) {
		return nil
	}
	step("the source "+prdG11Source+" ends in state error naming "+prdG11Refusal+", with no document", func(ev Evidence) error {
		var last error
		err := prdUntil(ctx, g.fx, prdG11Wait, func() (bool, error) {
			status, out, err := prdCall(ctx, http.MethodGet, g.base+"/v1/sources", token, "", nil)
			if err != nil || status != http.StatusOK {
				return false, err
			}
			var done bool
			done, last = prdG11Failed(out, prdG11Source)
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
	step("the schedule route refuses a caller without the schedule's token, 403 both", func(ev Evidence) error {
		got := map[string]int{}
		for name, bearer := range map[string]string{"no token": "", "the manager's token": token} {
			status, _, err := prdCall(ctx, http.MethodPost, results+prdG11Route, bearer, "", nil)
			if err != nil {
				return err
			}
			got[name] = status
		}
		ev["status"] = got
		for name, status := range got {
			if status != http.StatusForbidden {
				return fmt.Errorf("POST %s with %s answered %d, want 403", prdG11Route, name, status)
			}
		}
		return nil
	})
	return nil
}

// prdSyncValues are the parameters of the cortex Application: the one web source, synced every
// minute and managed by the manager.
func prdSyncValues(dims int) map[string]any {
	return map[string]any{
		"models": map[string]any{"embed": map[string]any{"alias": prdEmbedAlias, "dimensions": dims}, "chat": map[string]any{"alias": modelcontract.ConformanceAlias}},
		"sources": []any{map[string]any{"id": prdG11Source, "title": "Gate check " + prdG11Source,
			"connector": map[string]any{"type": "web", "web": map[string]any{"urls": []string{prdG11Page}}, "schedule": prdG11Schedule},
			"access":    map[string]any{"readers": []string{}, "managers": []string{prdPrincipal("manager")}}}},
	}
}

// list reads the objects of resource in the Organization's namespace.
func (c prdSyncCheck) list(ctx context.Context, region kube.Region, resource string, extra ...string) ([]kube.Object, error) {
	out, err := c.kubectl(region, ctx, nil, append([]string{"-n", prdG11Org, "get", resource, "-o", "json"}, extra...)...)
	if err != nil {
		return nil, err
	}
	var l kube.List
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("the %s of namespace %s are not JSON: %v", resource, prdG11Org, err)
	}
	return l.Items, nil
}

// prdG11CronJob judges the CronJob of the scheduled source.
func prdG11CronJob(cj kube.Object) error {
	var bad []string
	for _, f := range []struct{ path, want string }{
		{"schedule", prdG11Schedule}, {"timeZone", "Etc/UTC"}, {"concurrencyPolicy", "Forbid"},
	} {
		if got := cj.Str("spec", f.path); got != f.want {
			bad = append(bad, fmt.Sprintf("%s is %q, want %q", f.path, got, f.want))
		}
	}
	job := kube.Object{}
	if m, ok := cj.Get("spec", "jobTemplate", "spec").(map[string]any); ok {
		job = m
	}
	if job.Get("backoffLimit") == nil || job.Int("backoffLimit") != 0 {
		bad = append(bad, "backoffLimit is not 0")
	}
	if job.Int("activeDeadlineSeconds") <= 0 {
		bad = append(bad, "no activeDeadlineSeconds")
	}
	pod := kube.Object{}
	if m, ok := job.Get("template", "spec").(map[string]any); ok {
		pod = m
	}
	if b, ok := pod.Get("automountServiceAccountToken").(bool); !ok || b {
		bad = append(bad, "the API token is mounted")
	}
	tokens := 0
	for _, v := range pod.Objects("volumes") {
		for _, s := range v.Objects("projected", "sources") {
			if s.Get("serviceAccountToken") == nil {
				continue
			}
			tokens++
			if a := s.Str("serviceAccountToken", "audience"); a != prdG02Audience {
				bad = append(bad, fmt.Sprintf("a projected token for audience %q", a))
			}
		}
	}
	if tokens == 0 {
		bad = append(bad, "no projected token for "+prdG02Audience)
	}
	cts := pod.Objects("containers")
	if len(cts) != 1 {
		bad = append(bad, fmt.Sprintf("%d containers, want 1", len(cts)))
	} else {
		args, _ := cts[0].Get("args").([]any)
		if !slices.Contains(args, any("request-sync")) || !slices.ContainsFunc(args, func(a any) bool {
			s, _ := a.(string)
			return strings.HasPrefix(s, "--url=") && strings.HasSuffix(s, prdG11Route)
		}) {
			bad = append(bad, fmt.Sprintf("the arguments %v do not ask the schedule route of %s", args, prdG11Source))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("the CronJob %s: %s", cj.Name(), strings.Join(bad, "; "))
	}
	return nil
}

// prdG11Asked is the name of a Job that the CronJob cron owns and that succeeded, or why there is none.
func prdG11Asked(jobs []kube.Object, cron string) (string, error) {
	owned := 0
	for _, j := range jobs {
		if !slices.ContainsFunc(j.Objects("metadata", "ownerReferences"), func(o kube.Object) bool {
			return o.Str("kind") == "CronJob" && o.Str("name") == cron
		}) {
			continue
		}
		owned++
		if j.Int("status", "succeeded") > 0 {
			return j.Name(), nil
		}
	}
	return "", fmt.Errorf("of %d Jobs of the CronJob %s none succeeded", owned, cron)
}

// prdG11Failed reads GET /v1/sources: done once source is in state error, and then the error
// when its last error does not name address-not-public or it holds a document.
func prdG11Failed(body []byte, source string) (bool, error) {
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
		last := ""
		if s.LastError != nil {
			last = *s.LastError
		}
		switch {
		case !strings.Contains(last, prdG11Refusal):
			return true, fmt.Errorf("source %s failed, but its last error %q does not name %s", source, last, prdG11Refusal)
		case s.Documents != 0:
			return true, fmt.Errorf("source %s failed and holds %d documents, want none", source, s.Documents)
		}
		return true, nil
	}
	return false, fmt.Errorf("GET /v1/sources lists no source %s", source)
}

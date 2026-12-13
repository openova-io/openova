package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// Check PRD-G11, Scheduled sync and refusals. In the test Organization
// gate-prd-g11 the check installs bp-cortex, by a commit, with three web
// sources:
//
//   - "scheduled", whose one page is on the cluster's own API Service
//     (https://kubernetes.default.svc.cluster.local/), an address in the
//     service range, synced every minute;
//   - "public", whose one page is the public page https://example.com/,
//     synced every minute;
//   - "held", whose one page is https://example.org/, synced at midnight of
//     the first of January, so never while the check runs.
//
// It makes the users and clients of check PRD-G01 in the realm of
// gate-prd-g11 and then, without ever calling a product route that starts a
// sync:
//
//   - each source has one CronJob that runs request-sync on its schedule in
//     UTC, one run at a time, with no retry, a deadline, no API token, the
//     service account <release>-schedule and a projected token for the
//     audience cortex-internal only that expires after 600 seconds;
//   - a Job of the CronJob of scheduled ends successful (the index process
//     took its call) and a fetch Job appears in the namespace;
//   - scheduled ends in state error, its last error names address-not-public
//     (the fetch refused the address before it connected), and it holds no
//     document;
//   - public is synced at its time by its CronJob: a Job of that CronJob ends
//     successful, the source ends idle with a time of its last sync, no error
//     and documents, and a search in public for "Example Domain" finds a
//     passage of the page's text with no markup in it;
//   - a Job named <the CronJob of scheduled>-cross, made from that CronJob's
//     job template and so run as <release>-schedule with the projected token
//     of its own pod, posts to the schedule route of held instead: its call is
//     answered 403 and held is left untouched (idle, never synced, no error,
//     no document, no fetch Job of its page);
//   - the schedule route (Service <release>-results, port 9091) refuses a
//     caller with no token and one with the manager's token, 403 both.
//
// The users and clients are deleted, the forwards stopped and the Organization
// removed at the end, also when a step failed.
const (
	prdG11ID         = "PRD-G11"
	prdG11Org        = "gate-prd-g11"
	prdG11Source     = "scheduled"
	prdG11Page       = "https://kubernetes.default.svc.cluster.local/"
	prdG11Public     = "public"
	prdG11PublicPage = "https://example.com/"
	prdG11Phrase     = "Example Domain"
	prdG11Held       = "held"
	prdG11HeldPage   = "https://example.org/"
	prdG11Schedule   = "* * * * *"
	prdG11Yearly     = "0 0 1 1 *"
	prdG11Refusal    = "address-not-public"
	prdG11Expiry     = 600
	prdG11Jobs       = 4 * time.Minute
	prdG11Wait       = 5 * time.Minute
)

// prdG11Sources are the sources of the check: id, its one page and its schedule.
var prdG11Sources = []struct{ id, page, schedule string }{
	{prdG11Source, prdG11Page, prdG11Schedule},
	{prdG11Public, prdG11PublicPage, prdG11Schedule},
	{prdG11Held, prdG11HeldPage, prdG11Yearly},
}

// prdG11Markup is the start of a tag, a comment or a declaration in a passage.
var prdG11Markup = regexp.MustCompile(`<[a-zA-Z/!?]`)

// prdG11Route is the path of the schedule route of source.
func prdG11Route(source string) string { return "/internal/v1/sources/" + source + "/sync" }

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
	var results, release string
	if !step("bp-cortex is installed in "+prdG11Org+" with the web sources "+prdG11Source+" and "+prdG11Public+" synced every minute and "+prdG11Held+" once a year, and cortex, its schedule route and Keycloak are forwarded", func(ev Evidence) error {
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
		release = svc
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
	var crons map[string]kube.Object
	if !step("each source has one CronJob that runs request-sync on its schedule in UTC, one run at a time, as "+release+"-schedule with no API token", func(ev Evidence) error {
		list, err := c.list(ctx, g.region, "cronjobs", "-l", "cortex.openova.io/source")
		if err != nil {
			return err
		}
		crons, err = prdG11Crons(list, release)
		names := map[string]string{}
		for id, cj := range crons {
			names[id] = cj.Name()
		}
		ev["cronjobs"] = names
		return err
	}) && len(crons) != len(prdG11Sources) {
		return nil
	}
	cron := crons[prdG11Source].Name()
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
	step("the source "+prdG11Public+" is synced at its time by its CronJob from "+prdG11PublicPage+", and a search finds the page's text "+prdG11Phrase+" with no markup", func(ev Evidence) error {
		var last error
		err := prdUntil(ctx, g.fx, prdG11Wait, func() (bool, error) {
			jobs, err := c.list(ctx, g.region, "jobs", "-l", "cortex.openova.io/source="+prdG11Public)
			if err != nil {
				return false, err
			}
			job, err := prdG11Asked(jobs, crons[prdG11Public].Name())
			if last = err; err != nil {
				return false, nil
			}
			ev["job"] = job
			status, out, err := prdCall(ctx, http.MethodGet, g.base+"/v1/sources", token, "", nil)
			if err != nil || status != http.StatusOK {
				last = fmt.Errorf("GET /v1/sources answered %d: %v", status, err)
				return false, nil
			}
			ev["sources"] = prdShort(out)
			done, err := prdG11Synced(out, prdG11Public)
			if last = err; !done || err != nil {
				return done, nil
			}
			body, _ := json.Marshal(map[string]any{"query": prdG11Phrase, "sources": []string{prdG11Public}, "topK": 5, "rerank": false})
			status, out, err = prdCall(ctx, http.MethodPost, g.base+"/v1/search", token, "application/json", bytes.NewReader(body))
			if err != nil || status != http.StatusOK {
				last = fmt.Errorf("POST /v1/search answered %d: %v", status, err)
				return false, nil
			}
			ev["search"] = prdShort(out)
			last = prdG11Text(out, prdG11Public, prdG11Phrase)
			return last == nil, nil
		})
		switch {
		case err == nil:
			return last
		case last != nil:
			return fmt.Errorf("%v: %v", err, last)
		}
		return err
	})
	cross := cron + "-cross"
	step("a Job "+cross+" of the template of the CronJob of "+prdG11Source+", run as its service account with its own pod's token, asks the schedule route of "+prdG11Held+" and is refused 403, and "+prdG11Held+" is untouched", func(ev Evidence) error {
		manifest, err := prdG11Cross(crons[prdG11Source], cross, prdG11Source, prdG11Held)
		if err != nil {
			return err
		}
		if _, err := c.kubectl(g.region, ctx, strings.NewReader(manifest), "-n", prdG11Org, "create", "-f", "-"); err != nil {
			return err
		}
		ev["job"] = cross
		var last error
		err = prdUntil(ctx, g.fx, prdG11Jobs, func() (bool, error) {
			jobs, err := c.list(ctx, g.region, "jobs", "--field-selector", "metadata.name="+cross)
			if err != nil {
				return false, err
			}
			if len(jobs) != 1 {
				last = fmt.Errorf("namespace %s holds %d Jobs named %s, want 1", prdG11Org, len(jobs), cross)
				return false, nil
			}
			var done bool
			done, last = prdG11Ended(jobs[0])
			return done, nil
		})
		switch {
		case err != nil && last != nil:
			return fmt.Errorf("%v: %v", err, last)
		case err != nil:
			return err
		case last != nil:
			return last
		}
		log, err := c.kubectl(g.region, ctx, nil, "-n", prdG11Org, "logs", "job/"+cross)
		ev["log"] = prdShort(log)
		if err != nil {
			return err
		}
		if !strings.Contains(string(log), "answered 403") {
			return fmt.Errorf("the Job %s failed, but its log %q does not say the call was answered 403", cross, prdShort(log))
		}
		status, out, err := prdCall(ctx, http.MethodGet, g.base+"/v1/sources", token, "", nil)
		if err != nil || status != http.StatusOK {
			return fmt.Errorf("GET /v1/sources answered %d: %v", status, err)
		}
		ev["sources"] = prdShort(out)
		if err := prdG11Untouched(out, prdG11Held); err != nil {
			return err
		}
		fetch, err := c.list(ctx, g.region, "jobs", "-l", "cortex.openova.io/role=fetch")
		if err != nil {
			return err
		}
		if names := prdG11Fetches(fetch, prdG11HeldPage); len(names) > 0 {
			return fmt.Errorf("the fetch Jobs %v fetch %s, the page of %s", names, prdG11HeldPage, prdG11Held)
		}
		return nil
	})
	step("the schedule route refuses a caller without the schedule's token, 403 both", func(ev Evidence) error {
		got := map[string]int{}
		for name, bearer := range map[string]string{"no token": "", "the manager's token": token} {
			status, _, err := prdCall(ctx, http.MethodPost, results+prdG11Route(prdG11Source), bearer, "", nil)
			if err != nil {
				return err
			}
			got[name] = status
		}
		ev["status"] = got
		for name, status := range got {
			if status != http.StatusForbidden {
				return fmt.Errorf("POST %s with %s answered %d, want 403", prdG11Route(prdG11Source), name, status)
			}
		}
		return nil
	})
	return nil
}

// prdSyncValues are the parameters of the cortex Application: the web sources of prdG11Sources,
// each with its one page and its schedule and managed by the manager.
func prdSyncValues(dims int) map[string]any {
	sources := []any{}
	for _, s := range prdG11Sources {
		sources = append(sources, map[string]any{"id": s.id, "title": "Gate check " + s.id,
			"connector": map[string]any{"type": "web", "web": map[string]any{"urls": []string{s.page}}, "schedule": s.schedule},
			"access":    map[string]any{"readers": []string{}, "managers": []string{prdPrincipal("manager")}}})
	}
	return map[string]any{
		"models":  map[string]any{"embed": map[string]any{"alias": prdEmbedAlias, "dimensions": dims}, "chat": map[string]any{"alias": modelcontract.ConformanceAlias}},
		"sources": sources,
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

// prdG11Crons maps each source of prdG11Sources to its one CronJob, read by the label
// cortex.openova.io/source, and judges each; a source with none or more than one is left out.
func prdG11Crons(list []kube.Object, release string) (map[string]kube.Object, error) {
	by := map[string][]kube.Object{}
	for _, cj := range list {
		id := cj.Str("metadata", "labels", "cortex.openova.io/source")
		by[id] = append(by[id], cj)
	}
	crons := map[string]kube.Object{}
	var bad []string
	for _, s := range prdG11Sources {
		if n := len(by[s.id]); n != 1 {
			bad = append(bad, fmt.Sprintf("source %s has %d CronJobs, want 1", s.id, n))
			continue
		}
		crons[s.id] = by[s.id][0]
		if err := prdG11CronJob(by[s.id][0], release, s.id, s.schedule); err != nil {
			bad = append(bad, err.Error())
		}
		delete(by, s.id)
	}
	for id, l := range by {
		bad = append(bad, fmt.Sprintf("%d CronJobs of source %q, which the check did not define", len(l), id))
	}
	slices.Sort(bad)
	if len(bad) > 0 {
		return crons, errors.New(strings.Join(bad, "; "))
	}
	return crons, nil
}

// prdG11CronJob judges the CronJob of source: its schedule, one run at a time, no retry, a
// deadline, the service account <release>-schedule with no API token, one projected token for
// cortex-internal that expires after 600 seconds, and request-sync asking source's schedule route.
func prdG11CronJob(cj kube.Object, release, source, schedule string) error {
	var bad []string
	for _, f := range []struct{ path, want string }{
		{"schedule", schedule}, {"timeZone", "Etc/UTC"}, {"concurrencyPolicy", "Forbid"},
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
	if sa := pod.Str("serviceAccountName"); sa != release+"-schedule" {
		bad = append(bad, fmt.Sprintf("serviceAccountName is %q, want %q", sa, release+"-schedule"))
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
			if e := s.Int("serviceAccountToken", "expirationSeconds"); e != prdG11Expiry {
				bad = append(bad, fmt.Sprintf("a projected token that expires after %d seconds, want %d", e, prdG11Expiry))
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
			return strings.HasPrefix(s, "--url=") && strings.HasSuffix(s, prdG11Route(source))
		}) {
			bad = append(bad, fmt.Sprintf("the arguments %v do not ask the schedule route of %s", args, source))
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

// prdG11State is a source as GET /v1/sources lists it.
type prdG11State struct {
	ID         string  `json:"id"`
	State      string  `json:"state"`
	Documents  int64   `json:"documents"`
	LastSyncAt *string `json:"lastSyncAt"`
	LastError  *string `json:"lastError"`
}

// prdG11Read is source in the answer of GET /v1/sources, or why it is not there.
func prdG11Read(body []byte, source string) (prdG11State, error) {
	var v struct {
		Items []prdG11State `json:"items"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return prdG11State{}, fmt.Errorf("GET /v1/sources is not JSON: %v", err)
	}
	for _, s := range v.Items {
		if s.ID == source {
			return s, nil
		}
	}
	return prdG11State{}, fmt.Errorf("GET /v1/sources lists no source %s", source)
}

// prdG11Failed reads GET /v1/sources: done once source is in state error, and then the error
// when its last error does not name address-not-public or it holds a document.
func prdG11Failed(body []byte, source string) (bool, error) {
	s, err := prdG11Read(body, source)
	if err != nil {
		return false, err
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

// prdG11Synced reads GET /v1/sources: done once source is idle with a time of its last sync or
// in state error, and then the error when it failed or holds no document.
func prdG11Synced(body []byte, source string) (bool, error) {
	s, err := prdG11Read(body, source)
	if err != nil {
		return false, err
	}
	last := ""
	if s.LastError != nil {
		last = *s.LastError
	}
	switch {
	case s.State == "error":
		return true, fmt.Errorf("source %s failed: %q", source, last)
	case s.State != "idle" || s.LastSyncAt == nil:
		return false, fmt.Errorf("source %s is in state %q and has not been synced yet", source, s.State)
	case s.LastError != nil:
		return true, fmt.Errorf("source %s is synced, but holds the last error %q", source, last)
	case s.Documents == 0:
		return true, fmt.Errorf("source %s is synced with no document", source)
	}
	return true, nil
}

// prdG11Untouched is nil when GET /v1/sources lists source idle, never synced, with no error
// and no document.
func prdG11Untouched(body []byte, source string) error {
	s, err := prdG11Read(body, source)
	if err != nil {
		return err
	}
	var bad []string
	if s.State != "idle" {
		bad = append(bad, fmt.Sprintf("is in state %q, want idle", s.State))
	}
	if s.LastSyncAt != nil {
		bad = append(bad, "was synced at "+*s.LastSyncAt)
	}
	if s.LastError != nil {
		bad = append(bad, fmt.Sprintf("holds the last error %q", *s.LastError))
	}
	if s.Documents != 0 {
		bad = append(bad, fmt.Sprintf("holds %d documents", s.Documents))
	}
	if len(bad) > 0 {
		return fmt.Errorf("source %s %s", source, strings.Join(bad, ", "))
	}
	return nil
}

// prdG11Text reads POST /v1/search: nil when every result is of source and a passage holds
// phrase with no markup in it.
func prdG11Text(body []byte, source, phrase string) error {
	var v struct {
		Results []struct {
			SourceID string `json:"sourceId"`
			Chunk    struct {
				Text string `json:"text"`
			} `json:"chunk"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return fmt.Errorf("POST /v1/search is not JSON: %v", err)
	}
	found := false
	for _, r := range v.Results {
		if r.SourceID != source {
			return fmt.Errorf("POST /v1/search in source %s answered a result of source %q", source, r.SourceID)
		}
		if !strings.Contains(r.Chunk.Text, phrase) {
			continue
		}
		if m := prdG11Markup.FindString(r.Chunk.Text); m != "" {
			return fmt.Errorf("the passage %q of source %s holds markup %q", prdShort([]byte(r.Chunk.Text)), source, m)
		}
		found = true
	}
	if !found {
		return fmt.Errorf("no passage of source %s holds %q", source, phrase)
	}
	return nil
}

// prdG11Cross is the manifest of a Job name made from the job template of the CronJob cj, with
// its labels, whose request-sync asks the schedule route of source to instead of from.
func prdG11Cross(cj kube.Object, name, from, to string) (string, error) {
	raw, err := json.Marshal(cj.Get("spec", "jobTemplate"))
	if err != nil {
		return "", err
	}
	var tpl struct {
		Metadata struct {
			Labels map[string]any `json:"labels"`
		} `json:"metadata"`
		Spec kube.Object `json:"spec"`
	}
	if err := json.Unmarshal(raw, &tpl); err != nil || tpl.Spec == nil {
		return "", fmt.Errorf("the CronJob %s has no job template", cj.Name())
	}
	urls := 0
	for _, ct := range tpl.Spec.Objects("template", "spec", "containers") {
		args, _ := ct.Get("args").([]any)
		for i, a := range args {
			if s, _ := a.(string); strings.HasPrefix(s, "--url=") && strings.HasSuffix(s, prdG11Route(from)) {
				args[i] = strings.TrimSuffix(s, prdG11Route(from)) + prdG11Route(to)
				urls++
			}
		}
	}
	if urls != 1 {
		return "", fmt.Errorf("the job template of the CronJob %s has %d arguments --url= of the schedule route of %s, want 1", cj.Name(), urls, from)
	}
	meta := map[string]any{"name": name}
	if len(tpl.Metadata.Labels) > 0 {
		meta["labels"] = tpl.Metadata.Labels
	}
	out, err := json.Marshal(map[string]any{"apiVersion": "batch/v1", "kind": "Job", "metadata": meta, "spec": tpl.Spec})
	return string(out), err
}

// prdG11Ended reads a Job that must be refused: done once it failed or succeeded, and then the
// error when it succeeded.
func prdG11Ended(job kube.Object) (bool, error) {
	switch {
	case job.Int("status", "failed") > 0:
		return true, nil
	case job.Int("status", "succeeded") > 0:
		return true, fmt.Errorf("the Job %s succeeded: the schedule route took its call", job.Name())
	}
	return false, fmt.Errorf("the Job %s has not ended", job.Name())
}

// prdG11Fetches are the names of the fetch Jobs whose container fetches page.
func prdG11Fetches(jobs []kube.Object, page string) []string {
	var names []string
	for _, j := range jobs {
		if slices.ContainsFunc(j.Objects("spec", "template", "spec", "containers"), func(ct kube.Object) bool {
			args, _ := ct.Get("args").([]any)
			return slices.Contains(args, any("--url="+page))
		}) {
			names = append(names, j.Name())
		}
	}
	return names
}

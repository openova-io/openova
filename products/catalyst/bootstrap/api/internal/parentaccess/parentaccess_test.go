package parentaccess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentcall"
)

var testNow = time.Date(2026, 12, 6, 13, 0, 0, 0, time.UTC)

// cluster is a stand-in API server of one region.
type cluster struct {
	t       *testing.T
	mu      sync.Mutex
	account bool
	vars    map[string]string
	units   map[string]string // ConfigMap name -> its inputs
	secret  map[string]any    // metadata of the pull Secret; nil without one
	node    time.Time         // the time on its node's state
	peer    bool              // the first login of the hand-over account is there
	log     string
	started time.Time // the API's container was started again then
	before  string    // the log of the container before it; empty when the kubelet has none
	noPod   bool
	noAPI   bool          // no Deployment of the API either
	status  int           // an answer for everything
	hang    chan struct{} // answers wait for it
	calls   int
}

func quietLog(from time.Time, minutes int, extra ...string) string {
	var b strings.Builder
	for m := range minutes + 1 {
		at := from.Add(time.Duration(m) * time.Minute)
		fmt.Fprintf(&b, "%s %s INFO http method=GET path=/healthz proto=HTTP/1.1 status=200 bytes=2\n", at.Format(time.RFC3339Nano), at.Format("2006/01/02 15:04:05"))
	}
	return b.String() + strings.Join(extra, "")
}

// routes are the four that the parent calls at the hand-over.
var routes = []string{
	"/api/v1/internal/deployments/import",
	"/api/v1/internal/jobs/import",
	"/api/v1/handover/tofu-archive",
	"/api/v1/sovereign/secondary-kubeconfig",
}

// call is what the API writes for a call with the parent's signature: its access
// line and the signed one.
func call(at time.Time, path string, status int) string {
	outcome := map[int]parentcall.Outcome{2: parentcall.LetIn, 4: parentcall.Refused, 5: parentcall.NotServed}[status/100]
	return fmt.Sprintf(`%s {"level":"INFO","msg":%q,"caller":"parent","route":%q,"status":%d,"outcome":%q}`+"\n", at.Format(time.RFC3339Nano), parentcall.LineMessage, path, status, outcome) +
		anybody(at, http.MethodPost, path, status)
}

// anybody is the access line of a request that carried no signature of the parent.
func anybody(at time.Time, method, path string, status int) string {
	return fmt.Sprintf("%s %s INFO http method=%s path=%s proto=HTTP/1.1 status=%d bytes=30\n", at.Format(time.RFC3339Nano), at.Format("2006/01/02 15:04:05"), method, path, status)
}

func dropped(at, written time.Time) map[string]any {
	return map[string]any{"name": "pull", "annotations": map[string]any{DroppedAnnotation: stamp(at)},
		"managedFields": []any{
			map[string]any{"manager": "first", "time": stamp(at.Add(-time.Hour)), "fieldsV1": map[string]any{"f:data": map[string]any{}}},
			map[string]any{"manager": "last", "time": stamp(written), "fieldsV1": map[string]any{"f:data": map[string]any{}}},
			map[string]any{"manager": "other", "time": stamp(testNow), "fieldsV1": map[string]any{"f:metadata": map[string]any{}}}}}
}

func released(t *testing.T, key string) *cluster {
	return &cluster{t: t, node: testNow.Add(-2 * time.Minute),
		vars:   map[string]string{"SOVEREIGN_REGION_KEY": key, "ORIGIN_REGISTRY_HOST": "origin.test", "REGISTRY_PULL_SECRET": "pull", "HANDOVER_HOLD_SECONDS": "900"},
		units:  map[string]string{"provisioner-access-inputs": `{"provisioner_cidrs":[]}`},
		secret: dropped(testNow.Add(-10*time.Minute), testNow.Add(-10*time.Minute)),
		log:    quietLog(testNow.Add(-31*time.Minute), 30)}
}

func (c *cluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.calls++
	hang := c.hang
	c.mu.Unlock()
	if hang != nil {
		select {
		case <-hang:
		case <-r.Context().Done():
			return
		}
	}
	answer := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	refuse := func(code int, reason string) {
		answer(code, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": reason, "code": code, "message": "at 192.0.2.9"})
	}
	if c.status != 0 {
		refuse(c.status, "Forbidden")
		return
	}
	object := func(kind string, there bool, rest map[string]any) {
		if !there {
			refuse(http.StatusNotFound, "NotFound")
			return
		}
		rest["kind"], rest["apiVersion"] = kind, "v1"
		answer(http.StatusOK, rest)
	}
	switch p := strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/"); {
	case p == "/api/v1/nodes":
		answer(http.StatusOK, map[string]any{"kind": "NodeList", "apiVersion": "v1", "items": []any{map[string]any{
			"metadata": map[string]any{"name": "n", "uid": "node-" + c.vars["SOVEREIGN_REGION_KEY"], "creationTimestamp": stamp(testNow.Add(-24 * time.Hour))},
			"status":   map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "lastHeartbeatTime": stamp(c.node)}}}}}})
	case p == "kube-system/serviceaccounts/parent-bootstrap":
		object("ServiceAccount", c.account, map[string]any{})
	case p == "flux-system/configmaps/sovereign-variables":
		object("ConfigMap", c.vars != nil, map[string]any{"data": c.vars})
	case strings.HasPrefix(p, "catalyst-infra/configmaps/"):
		in, ok := c.units[strings.TrimPrefix(p, "catalyst-infra/configmaps/")]
		object("ConfigMap", ok, map[string]any{"data": map[string]string{unitKey: in}, "metadata": map[string]any{"managedFields": []any{
			map[string]any{"manager": "flux", "time": stamp(testNow.Add(-40 * time.Minute)), "fieldsType": "FieldsV1", "fieldsV1": map[string]any{"f:data": map[string]any{}}},
			map[string]any{"manager": "other", "time": stamp(testNow), "fieldsType": "FieldsV1", "fieldsV1": map[string]any{"f:metadata": map[string]any{}}}}}})
	case strings.Contains(p, "/secrets/"):
		if r.Header.Get("Accept") != metadataOnly || p != "flux-system/secrets/pull" && p != "kube-system/secrets/handover-peer-token" {
			c.t.Errorf("a Secret was asked for with its data, or another one: %s, Accept %q", p, r.Header.Get("Accept"))
		}
		if strings.HasPrefix(p, "kube-system/") {
			object("PartialObjectMetadata", c.peer, map[string]any{"metadata": map[string]any{"name": "handover-peer-token"}})
			return
		}
		object("PartialObjectMetadata", c.secret != nil, map[string]any{"metadata": c.secret})
	case p == "catalyst-system/pods":
		items := []any{}
		status := map[string]any{"phase": "Running"}
		if !c.started.IsZero() {
			status["containerStatuses"] = []any{map[string]any{"name": "catalyst-api", "restartCount": 1, "state": map[string]any{"running": map[string]any{"startedAt": stamp(c.started)}}}}
		}
		if !c.noPod && !c.noAPI {
			items = append(items, map[string]any{"metadata": map[string]any{"name": "old", "creationTimestamp": stamp(testNow.Add(-time.Hour))}, "status": map[string]any{"phase": "Succeeded"}},
				map[string]any{"metadata": map[string]any{"name": "api-1", "creationTimestamp": stamp(testNow.Add(-2 * time.Hour))}, "status": status})
		}
		answer(http.StatusOK, map[string]any{"kind": "PodList", "apiVersion": "v1", "items": items})
	case p == "/apis/apps/v1/namespaces/catalyst-system/deployments/catalyst-api":
		if c.noAPI {
			refuse(http.StatusNotFound, "NotFound")
			return
		}
		answer(http.StatusOK, map[string]any{"kind": "Deployment", "apiVersion": "apps/v1", "metadata": map[string]any{"name": "catalyst-api"}})
	case p == "catalyst-system/pods/api-1/log":
		if q := r.URL.Query(); q.Get("container") != "catalyst-api" || q.Get("timestamps") != "true" || q.Get("sinceTime") == "" {
			c.t.Errorf("the log was asked for with %s", r.URL.RawQuery)
		} else if q.Get("previous") == "true" {
			if c.started.IsZero() {
				c.t.Error("the log of a container before the first one was asked for")
			}
			if c.before == "" {
				refuse(http.StatusBadRequest, "BadRequest")
				return
			}
			_, _ = w.Write([]byte(c.before))
			return
		}
		_, _ = w.Write([]byte(c.log))
	default:
		c.t.Errorf("unexpected read: %s %s", r.Method, r.URL.Path)
		refuse(http.StatusNotFound, "NotFound")
	}
}

func (c *cluster) source(name string) Source {
	srv := httptest.NewServer(c)
	c.t.Cleanup(srv.Close)
	return Source{Name: name, Core: kubernetes.NewForConfigOrDie(&rest.Config{Host: srv.URL, QPS: -1})}
}

func releasedStatus() map[string]string {
	return map[string]string{"cutoverStartedAt": stamp(testNow.Add(-3 * time.Hour)), unitsKey: `["provisioner-access"]`,
		"step.parent-release.result": "success", "step.parent-release.finishedAt": stamp(testNow.Add(-30 * time.Minute))}
}

type world struct {
	a, b    *cluster
	status  map[string]string
	missing []string
	copied  map[types.UID]time.Time // the API's copy of the nodes
	writes  int
	refuse  bool // the record takes no write
}

// cutover is the cutover's record of the world.
func (w *world) cutover() cutoverreconcile.Ops {
	return cutoverreconcile.Ops{
		Read: func(context.Context) (map[string]string, error) { return maps.Clone(w.status), nil },
		Record: func(_ context.Context, m map[string]string) error {
			if w.refuse {
				return errors.New("refused")
			}
			w.writes++
			maps.Copy(w.status, m)
			return nil
		},
	}
}

func (w *world) installation() Installation {
	srcs := []Source{w.a.source("primary"), w.b.source("rb-file")}
	return Installation{Cutover: w.cutover(), Regions: func(context.Context) ([]Source, []string) { return srcs, w.missing }, Nodes: func() map[types.UID]time.Time { return w.copied }}
}

// newWorld is a released installation of two regions as the kit installs them:
// the API runs in the first one alone.
func newWorld(t *testing.T) *world {
	b := released(t, "rb")
	b.noAPI, b.log = true, ""
	return &world{a: released(t, "ra"), b: b, status: releasedStatus(),
		copied: map[types.UID]time.Time{"node-ra": testNow.Add(-2 * time.Minute), "node-rb": testNow.Add(-7 * time.Minute)}}
}

func (w *world) report(t *testing.T) *Report {
	t.Helper()
	c := &Cache{now: func() time.Time { return testNow }}
	return c.Report(context.Background(), maps.Clone(w.status), w.installation())
}

func TestReport(t *testing.T) {
	at := func(min int) time.Time { return testNow.Add(time.Duration(min) * time.Minute) }
	for _, c := range []struct {
		name   string
		change func(*world)
		state  string
		look   func(*Report) (got, want any)
	}{
		{"released everywhere", func(*world) {}, Out, func(r *Report) (any, any) {
			return fmt.Sprint(r.Regions[0].Region, r.Regions[1].Region, r.Regions[0].Primary, r.Regions[1].Primary, r.Regions[1].Addresses == nil, r.EgressHold.Seconds, r.ReadAt, r.AgeSeconds),
				fmt.Sprint("ra", "rb", true, false, true, 900, "2026-12-06T13:00:00Z", 0)
		}},
		{"the parent's account is there in the second region", func(w *world) { w.b.account = true }, In, func(r *Report) (any, any) {
			return r.Regions[1].Account.State + r.Regions[0].Account.State, In + Out
		}},
		{"the first login of a further region's hand-over account is there", func(w *world) { w.b.peer = true }, In, func(r *Report) (any, any) {
			return fmt.Sprint(r.Regions[0].HandoverAccount == nil, r.Regions[1].HandoverAccount.State), "truein"
		}},
		{"the settings say when they were set and the pull Secret which it is", func(*world) {}, Out, func(r *Report) (any, any) {
			return r.Regions[0].Addresses.SetAt + " " + r.Regions[1].PullSecrets.Secret, stamp(at(-40)) + " flux-system/pull"
		}},
		{"a unit still lets an address in", func(w *world) {
			w.a.units["provisioner-access-inputs"] = `{"provisioner_cidrs":["192.0.2.1/32"]}`
		}, In, func(r *Report) (any, any) { return r.Regions[0].Addresses.Units["provisioner-access"], 1 }},
		{"a unit has no list", func(w *world) { w.a.units["provisioner-access-inputs"] = `{}` }, NotRead, func(r *Report) (any, any) {
			return r.Regions[0].Addresses.Why, "the address list of the unit provisioner-access could not be read: its content is not the expected one"
		}},
		{"a unit's settings are gone", func(w *world) { w.a.units = nil }, NotRead, nil},
		{"an unknown unit", func(w *world) { w.status[unitsKey] = `["another"]` }, NotRead, nil},
		{"no list of units is recorded", func(w *world) { delete(w.status, unitsKey) }, NotRead, nil},
		{"no removal is recorded on the pull Secret", func(w *world) { w.b.secret = map[string]any{"name": "pull"} }, In, func(r *Report) (any, any) {
			return fmt.Sprint(r.Regions[1].PullSecrets.Count, r.Regions[1].PullSecrets.Names), "1 [pull]"
		}},
		{"the pull Secret was written after the removal", func(w *world) { w.b.secret = dropped(at(-10), at(-5)) }, NotRead, func(r *Report) (any, any) {
			return r.Regions[1].PullSecrets.Why, "the pull Secret pull was written again at 2026-12-06T12:55:00Z, after the login of the parent's registry was removed"
		}},
		{"nothing dates the pull Secret's data", func(w *world) { delete(w.b.secret, "managedFields") }, NotRead, nil},
		{"the record on the pull Secret is no time", func(w *world) {
			w.b.secret["annotations"] = map[string]any{DroppedAnnotation: "yes"}
		}, NotRead, nil},
		{"no pull Secret", func(w *world) { w.b.secret = nil }, Out, nil},
		{"an installation without an origin", func(w *world) {
			w.b.vars["ORIGIN_REGISTRY_HOST"], w.b.vars["SOVEREIGN_CONSUME"], w.b.secret = "", "local", map[string]any{"name": "pull"}
		}, Out, nil},
		{"nothing names the origin", func(w *world) { delete(w.b.vars, "ORIGIN_REGISTRY_HOST") }, NotRead, nil},
		{"the parent called after the release", func(w *world) { w.a.log += call(at(-1), routes[1], 201) }, In, func(r *Report) (any, any) {
			q := r.Regions[0].Requests
			return fmt.Sprint(q.Count, q.Accepted, " ", q.Last, " ", q.Released), "1 1 2026-12-06T12:59:00Z true"
		}},
		{"a call that failed inside is counted and lets nobody in", func(w *world) {
			w.a.log += call(at(-1), routes[0], 500) + call(at(-1), routes[0], 503)
		}, Out, func(r *Report) (any, any) {
			return fmt.Sprint(r.Regions[0].Requests.Count, r.Regions[0].Requests.Accepted), "2 0"
		}},
		{"what anybody sends to the parent's routes is no call of the parent", func(w *world) {
			for _, route := range routes {
				w.a.log += anybody(at(-1), http.MethodGet, route, 405) + anybody(at(-1), http.MethodPost, route, 401) + anybody(at(-1), http.MethodPost, route, 503)
			}
		}, Out, func(r *Report) (any, any) {
			return fmt.Sprint(r.Regions[0].Requests.Count, " ", r.Regions[0].Requests.Last), "0 "
		}},
		{"a refused call is counted and lets nobody in", func(w *world) { w.a.log += call(at(-1), routes[3], 401) }, Out, func(r *Report) (any, any) {
			return fmt.Sprint(r.Regions[0].Requests.Count, r.Regions[0].Requests.Accepted), "1 0"
		}},
		{"a call before the release is not counted", func(w *world) { w.a.log = call(at(-31), routes[0], 201) + w.a.log }, Out, nil},
		{"a line longer than the buffer is passed over", func(w *world) { w.a.log = strings.Repeat("x", 200_000) + "\n" + w.a.log }, Out, nil},
		{"the log covers too little", func(w *world) {
			w.status[releaseStep+"finishedAt"] = stamp(at(-9))
		}, NotRead, func(r *Report) (any, any) {
			return r.Regions[0].Requests.Why, "the log covers 8m0s since the release, less than 10m0s"
		}},
		{"the log begins after the release", func(w *world) { w.a.log = quietLog(at(-12), 11) }, NotRead, func(r *Report) (any, any) {
			return r.Regions[0].Requests.Why, "the log of the API begins at 2026-12-06T12:48:00Z, after the release at 2026-12-06T12:30:00Z: what came between is not known"
		}},
		{"the log ends before the release", func(w *world) { w.a.log = quietLog(at(-45), 5) }, NotRead, nil},
		{"the log is empty", func(w *world) { w.a.log = "" }, NotRead, nil},
		{"the second region runs no API of its own", func(*world) {}, Out, func(r *Report) (any, any) {
			q := r.Regions[1].Requests
			return fmt.Sprint(q.State, " ", q.Why, q.Count, q.Proof == nil, q.SinceThen == nil, r.Regions[0].Requests.Proof != nil, proven(r)),
				NoAPI + " this region runs no API of its own, another region's API answers its requests: there is no log to read here0 true true true true"
		}},
		{"the API of the second region is down", func(w *world) { w.b.noAPI, w.b.noPod = false, true }, NotRead, func(r *Report) (any, any) {
			return fmt.Sprint(r.Regions[1].Requests.State, " ", r.Regions[1].Requests.Why, proven(r)), NotRead + " the log of the API could not be read: the API of this region does not runfalse"
		}},
		{"the log of the second region's API is empty", func(w *world) { w.b.noAPI = false }, NotRead, nil},
		{"both regions run an API", func(w *world) { w.b.noAPI, w.b.log = false, w.a.log }, Out, func(r *Report) (any, any) {
			return fmt.Sprint(r.Regions[1].Requests.State, r.Regions[1].Requests.Proof != nil, proven(r)), "outtrue true"
		}},
		{"no region runs an API", func(w *world) { w.a.noAPI = true }, NotRead, func(r *Report) (any, any) {
			return fmt.Sprint(r.Regions[0].Requests.State, r.Regions[1].Requests.State, proven(r)), NoAPI + NoAPI + "false"
		}},
		{"the only API is down", func(w *world) { w.a.noPod = true }, NotRead, func(r *Report) (any, any) { return proven(r), false }},
		{"the parent is not released yet", func(w *world) { delete(w.status, "step.parent-release.result") }, In, func(r *Report) (any, any) {
			return fmt.Sprint(r.Regions[0].Requests.Since, " ", r.Regions[0].Requests.Released), "2026-12-06T10:00:00Z false"
		}},
		{"a region refuses every read", func(w *world) { w.b.status = http.StatusForbidden }, NotRead, func(r *Report) (any, any) {
			return r.Regions[1].Account.Why, "the account that the parent signs in with could not be read: the region refused the read"
		}},
		{"a region is not listed", func(w *world) { w.missing = []string{"followers: 2 declared, 1 named"} }, NotRead, func(r *Report) (any, any) {
			return r.NotRead[0], "followers: 2 declared, 1 named"
		}},
		{"the console's lists follow both regions", func(*world) {}, Out, func(r *Report) (any, any) {
			return []any{r.Regions[0].Rows.State, r.Regions[1].Rows.State, r.Regions[1].Rows.Newest}, []any{Current, Current, stamp(at(-7))}
		}},
		{"the console's lists have lost a region", func(w *world) { w.copied["node-rb"] = at(-362) }, Out, func(r *Report) (any, any) {
			return []any{r.Regions[0].Rows.State, r.Regions[1].Rows.State, r.Regions[1].Rows.Why}, []any{Current, Behind, "the console's lists of this region are 6h0m0s behind it"}
		}},
		{"the console has no list of a region", func(w *world) { delete(w.copied, "node-rb") }, Out, func(r *Report) (any, any) {
			return r.Regions[1].Rows.State, NotRead
		}},
		{"an error's text stays inside", func(w *world) {
			w.missing = []string{"followers: 1 declared, the kubeconfig Secret a/b cannot be read: dial tcp 192.0.2.7:6443"}
		}, NotRead, func(r *Report) (any, any) {
			return r.NotRead[0], "followers: 1 declared, the kubeconfig Secret a/b cannot be read"
		}},
		{"in is said before not read", func(w *world) { w.b.status, w.a.account = http.StatusForbidden, true }, In, nil},
		{"the hold is no number", func(w *world) { w.a.vars["HANDOVER_HOLD_SECONDS"] = "long" }, Out, func(r *Report) (any, any) {
			return r.EgressHold.NotRead, "HANDOVER_HOLD_SECONDS is not a number of seconds"
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			c.change(w)
			rep := w.report(t)
			text, _ := json.Marshal(rep)
			if rep.State != c.state {
				t.Errorf("state %q, want %q: %s", rep.State, c.state, text)
			}
			if strings.Contains(string(text), "192.0.2.") {
				t.Errorf("the report names an address: %s", text)
			}
			if c.look != nil {
				if got, want := c.look(rep); fmt.Sprint(got) != fmt.Sprint(want) {
					t.Errorf("got %v, want %v", got, want)
				}
			}
			// Whatever is not Out says why.
			for _, r := range rep.Regions {
				facts := []Fact{r.Account, r.PullSecrets.Fact, r.Requests.Fact}
				if r.Addresses != nil {
					facts = append(facts, r.Addresses.Fact)
				}
				if r.HandoverAccount != nil {
					facts = append(facts, *r.HandoverAccount)
				}
				if r.Primary == (r.HandoverAccount != nil) {
					t.Errorf("region %s: the hand-over account is a fact of each further region, and of no other", r.Region)
				}
				for _, f := range facts {
					if f.ReadAt == "" || (f.State != Out) != (f.Why != "") {
						t.Errorf("a fact without its time or its reason: %+v", f)
					}
				}
			}
		})
	}
}

func TestReportWithoutACutover(t *testing.T) {
	if rep := new(Cache).Report(context.Background(), map[string]string{}, Installation{}); rep != nil {
		t.Errorf("a report without a cutover: %+v", rep)
	}
}

func TestCacheAgesAndRenews(t *testing.T) {
	a := released(t, "ra")
	src := a.source("primary")
	var mu sync.Mutex
	now := testNow
	c := &Cache{now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }}
	report := func(later time.Duration) *Report {
		mu.Lock()
		now = now.Add(later)
		mu.Unlock()
		return c.Report(context.Background(), releasedStatus(), Installation{Regions: func(context.Context) ([]Source, []string) { return []Source{src}, nil }})
	}
	report(0)
	a.mu.Lock()
	first := a.calls
	a.mu.Unlock()
	if rep := report(40 * time.Second); rep.AgeSeconds != 40 || rep.ReadAt != stamp(testNow) {
		t.Errorf("a young reading was renewed or lost its age: %+v", rep)
	}
	a.mu.Lock()
	if a.calls != first {
		t.Errorf("%d reads more for a young reading", a.calls-first)
	}
	a.mu.Unlock()
	if rep := report(30 * time.Second); rep.AgeSeconds != 0 || rep.ReadAt != stamp(testNow.Add(70*time.Second)) {
		t.Errorf("an old reading was not renewed: %+v", rep)
	}
}

func TestAHangingRegionIsNotRead(t *testing.T) {
	a := released(t, "ra")
	a.hang = make(chan struct{})
	src := a.source("primary")
	c := &Cache{now: func() time.Time { return testNow }}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	rep := c.Report(ctx, releasedStatus(), Installation{Regions: func(context.Context) ([]Source, []string) { return []Source{src}, nil }})
	close(a.hang)
	if rep.State != NotRead || len(rep.NotRead) != 1 || rep.EgressHold.NotRead == "" {
		t.Errorf("a reading that has not ended says %+v", rep)
	}
}

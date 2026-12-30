package suite

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// regionsAPI answers routes R18 and R1 of two regions c1 and c2 (the API's
// own cluster and the run's region c2): reliability 3 of 4 and 1 of 2,
// exposure 8 of 8 and 0 of 0, so the Sovereign's is 4 of 6 and 8 of 8; fault
// breaks one rule of the check.
type regionsAPI struct {
	sync.Mutex
	fault  string
	wholes int // reads of the unfiltered posture
}

func (a *regionsAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.Lock()
	defer a.Unlock()
	producer := func(name, state, reason string) map[string]any {
		return map[string]any{"producer": name, "state": state, "reason": reason}
	}
	conformance := map[string]any{"group": "Platform conformance", "state": "reporting", "counts": map[string]any{"pass": 1}, "results": []any{map[string]any{"check": "FND-G01", "result": "pass"}}}
	item := func(c string) map[string]any {
		return map[string]any{"cluster": c, "state": "delivered", "reason": "", "conformance": conformance, "producers": []any{
			producer("engine", "reporting", ""), producer("scanner", "stale", "The scanner has not reported in 24 hours"),
			producer("sensor", "not-known", "Runtime detections are not delivered from this region"), producer("backup", "reporting", ""),
			producer("machines", "not-reporting", "No machine report was received from this region")}}
	}
	axes := func(rel, relDen, exp, expDen int) []any {
		return []any{map[string]any{"id": "reliability", "num": rel, "den": relDen}, map[string]any{"id": "exposure", "num": exp, "den": expDen}}
	}
	second := map[string]string{"suffix": "dep-c2", "other names": "c3"}[a.fault]
	if second == "" {
		second = "c2"
	}
	delivered := []any{map[string]any{"cluster": "c1", "state": "delivered"}, map[string]any{"cluster": second, "state": "delivered"}}
	var body any
	switch {
	case strings.HasSuffix(r.URL.Path, "/clusters"):
		items := []any{item("c1"), item(second)}
		c2 := items[1].(map[string]any)
		switch a.fault {
		case "refused":
			w.WriteHeader(http.StatusInternalServerError)
			body = map[string]string{"error": "internal"}
		case "one region":
			items = items[:1]
		case "twice":
			items[1] = item("c1")
		case "not delivered":
			c2["state"], c2["reason"] = "not-delivered", "The API holds no cache of this region: its data is not delivered"
		case "no backup":
			c2["producers"] = []any{producer("engine", "reporting", ""), producer("scanner", "stale", "The scanner has not reported in 24 hours"),
				producer("sensor", "not-known", "Runtime detections are not delivered from this region"), producer("machines", "not-reporting", "No machine report was received from this region")}
		case "no machines":
			c2["producers"] = c2["producers"].([]any)[:4]
		case "reporting with a reason":
			c2["producers"].([]any)[0].(map[string]any)["reason"] = "why"
		case "unknown state":
			c2["producers"].([]any)[0].(map[string]any)["state"] = "fine"
		case "none reporting":
			c2["producers"] = []any{producer("engine", "not-reporting", "The policy engine is not ready: 0 of 1 ready"), producer("scanner", "stale", "The scanner has not reported in 24 hours"),
				producer("sensor", "not-known", "Runtime detections are not delivered from this region"), producer("backup", "not-reporting", "The backup tool is not installed in this region"),
				producer("machines", "not-reporting", "No machine report was received from this region")}
		case "conformance without counts":
			c2["conformance"] = map[string]any{"group": "Platform conformance", "state": "reporting", "counts": nil, "results": conformance["results"]}
		case "conformance without results":
			c2["conformance"] = map[string]any{"group": "Platform conformance", "state": "reporting", "counts": map[string]any{"pass": 3}, "results": []any{}}
		case "no conformance":
			delete(c2, "conformance")
		}
		if body == nil {
			body = map[string]any{"items": items}
		}
	case r.URL.Query().Get("region") == "c1":
		body = map[string]any{"cluster": "c1", "axes": axes(3, 4, 8, 8)}
	case r.URL.Query().Get("region") == second:
		cluster := second
		if a.fault == "wrong cluster" {
			cluster = "c1"
		}
		body = map[string]any{"cluster": cluster, "axes": axes(1, 2, 0, 0)}
	default:
		a.wholes++
		p := map[string]any{"cluster": "c1", "axes": axes(4, 6, 8, 8), "regions": delivered}
		switch {
		case a.fault == "no sum":
			p["axes"] = axes(4, 7, 8, 8)
		case a.fault == "always changing", a.fault == "changed once" && a.wholes == 2:
			p["axes"] = axes(4+a.wholes, 6+a.wholes, 8, 8)
		case a.fault == "region left out":
			p["regions"] = delivered[:1]
		}
		body = p
	}
	_ = json.NewEncoder(w).Encode(body)
}

func TestRegionsCheck(t *testing.T) {
	for fault, want := range map[string]string{
		"":                            "",
		"changed once":                "",
		"suffix":                      "",
		"refused":                     "GET /api/v1/sovereigns/dep/compliance/clusters: HTTP 500",
		"one region":                  "R18 lists the regions [c1], which do not name the regions [c2] of the run",
		"other names":                 "R18 lists the regions [c1 c3], which do not name the regions [c2] of the run",
		"twice":                       "R18 lists the region c1 twice",
		"not delivered":               "the findings of region c2 are not-delivered: The API holds no cache of this region",
		"no backup":                   "region c2 lists the producers [engine machines scanner sensor], want [backup engine machines scanner sensor]",
		"no machines":                 "region c2 lists the producers [backup engine scanner sensor], want [backup engine machines scanner sensor]",
		"reporting with a reason":     `region c2: the producer engine has the state "reporting" and the reason "why"`,
		"unknown state":               `region c2: the producer engine has the state "fine"`,
		"none reporting":              "region c2: no producer is reporting: the region is not equipped",
		"conformance without counts":  "region c2: the group Platform conformance is",
		"conformance without results": "region c2: the group Platform conformance is",
		"no conformance":              "region c2: the group Platform conformance is <nil>",
		"wrong cluster":               `the posture of region c2 names the cluster "c1"`,
		"no sum":                      "the Sovereign's num and den by axis are map[exposure:[8 8] reliability:[4 7]]; the regions sum to map[exposure:[8 8] reliability:[4 6]]",
		"always changing":             "the posture changed in each of 5 rounds: c1, c2",
		"region left out":             "the posture lists the delivered regions [c1], R18 the regions [c1 c2]",
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			a := &regionsAPI{fault: fault}
			srv := httptest.NewServer(a)
			defer srv.Close()
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}, {ID: "c2"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(regionsID, StateExpectedFail)}}, []Check{regionsCheck{}}, cc, true)
			res := r.run.Checks[0]
			if (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
		})
	}
}

// The API names its own cluster by the deployment id and a further region by
// "<deployment>-<cloud region>-<position>"; the run names both by region label.
func TestRegionsNamedByTheRegistrationKey(t *testing.T) {
	run := []kube.Region{{ID: "hw-me-east-1-rtz-prod"}, {ID: "aws-eu-west-1-rtz-prod"}}
	for name, c := range map[string]struct {
		clusters []string
		missing  []string
	}{
		"both named":                          {[]string{"dep", "dep-eu-west-1-1"}, []string{}},
		"named by its label":                  {[]string{"dep", "dep-aws-eu-west-1-rtz-prod"}, []string{}},
		"the second is absent":                {[]string{"dep"}, []string{"aws-eu-west-1-rtz-prod"}},
		"another cloud region":                {[]string{"dep", "dep-eu-west-2-1"}, []string{"aws-eu-west-1-rtz-prod"}},
		"the same cloud region, not position": {[]string{"dep", "dep-eu-west-1-2"}, []string{"aws-eu-west-1-rtz-prod"}},
		"without a position":                  {[]string{"dep", "dep-eu-west-1"}, []string{"aws-eu-west-1-rtz-prod"}},
		"no cluster":                          {nil, []string{"hw-me-east-1-rtz-prod", "aws-eu-west-1-rtz-prod"}},
	} {
		if got := regionsNamed(run, c.clusters); !reflect.DeepEqual(got, c.missing) {
			t.Errorf("%s: missing %v, want %v", name, got, c.missing)
		}
	}
}

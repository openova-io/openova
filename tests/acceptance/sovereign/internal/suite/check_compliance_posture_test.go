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
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// postureModelJSON: replicas weighs 2 (its severity), probes 3 (its own),
// nodeport 8 and is mandatory; kube-system is exempt from every check,
// monitoring from probes.
const postureModelJSON = `{"spec": {"severityWeights": {"critical": 8, "high": 4, "medium": 2, "low": 1},
  "mandatoryCap": {"value": 74, "environmentTypes": ["prod"]},
  "groups": [{"id": "run", "weight": 1}, {"id": "security", "weight": 1}],
  "axes": [{"id": "reliability", "group": "run", "type": "checks"}, {"id": "exposure", "group": "security", "type": "checks"},
    {"id": "runtime", "group": "security", "type": "measure"}],
  "checks": [{"id": "replicas", "severity": "medium"}, {"id": "probes", "severity": "high", "weight": 3},
    {"id": "nodeport", "severity": "critical", "mandatory": true}],
  "exemptions": [{"namespace": "kube-system", "checks": ["*"]}, {"namespace": "monitoring", "checks": ["probes"]}]}}`

// postureAPI answers the posture routes for one fault; the seed exists once applied.
type postureAPI struct {
	sync.Mutex
	fault  string
	seeded string // the namespace of the seed once it is applied
	frames chan string
}

func (a *postureAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/sovereigns/dep/compliance")
	if path == "/stream" {
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			w.(http.Flusher).Flush()
			select {
			case text := <-a.frames:
				_, _ = io.WriteString(w, "id: 7\nevent: change\ndata: "+text+"\n\n")
			case <-r.Context().Done():
				return
			}
		}
	}
	a.Lock()
	defer a.Unlock()
	q := r.URL.Query()
	row := func(check, result, ns string) map[string]any {
		return map[string]any{"check": check, "result": result, "subject": map[string]any{"namespace": ns, "name": "x"}}
	}
	var body any
	switch {
	case path == "/posture" && q.Get("scope") == "":
		cluster, rel, overall := "c1", 75, 71 // reliability 9/12, exposure 16/24 = 66: round((75 + 66) / 2) = 71
		switch a.fault {
		case "nocluster":
			cluster = ""
		case "axis":
			rel = 74
		case "overall":
			overall = 70
		}
		body = map[string]any{"cluster": cluster, "overall": overall, "axes": []any{
			map[string]any{"id": "reliability", "value": rel, "num": 9, "den": 12}, map[string]any{"id": "exposure", "value": 66, "num": 16, "den": 24},
			map[string]any{"id": "runtime", "value": nil}}}
	case path == "/posture" && q.Get("scopeId") == "c1/"+a.seeded:
		var overall any = 80 // reliability 3/5 = 60, exposure 8/8 = 100
		rel, exp := map[string]any{"id": "reliability", "value": 60, "num": 3, "den": 5}, map[string]any{"id": "exposure", "value": 100, "num": 8, "den": 8}
		if a.fault == "nooverall" { // nothing measured: no axis has a value, and so no overall
			overall, rel, exp = nil, map[string]any{"id": "reliability", "value": nil}, map[string]any{"id": "exposure", "value": nil}
		}
		body = map[string]any{"cluster": "c1", "overall": overall, "axes": []any{rel, exp, map[string]any{"id": "runtime", "value": nil}}}
	case path == "/subjects/c1/"+a.seeded+"/Deployment/cmp-bad" && a.seeded != "" && a.fault != "silent":
		rows := []any{row("replicas", "fail", a.seeded), row("probes", "pass", a.seeded), row("nodeport", "pass", a.seeded)}
		var score any = 84 // (3 + 8) / 13
		switch a.fault {
		case "rows":
			rows = rows[:2]
		case "twice":
			rows[2] = row("replicas", "fail", a.seeded)
		case "score":
			score = 85
		case "unjudged":
			rows, score = []any{row("replicas", "not-measured", a.seeded), row("probes", "not-measured", a.seeded), row("nodeport", "not-measured", a.seeded)}, nil
		}
		body = map[string]any{"subject": map[string]any{"score": score, "environment": ""}, "findings": rows, "decisions": []any{}}
	case path == "/findings" && q.Get("result") == "exempt":
		items := []any{row("replicas", "exempt", "kube-system"), row("probes", "exempt", "monitoring")}
		switch a.fault {
		case "noexempt":
			items = []any{}
		case "wrongexempt":
			items = append(items, row("replicas", "exempt", "monitoring"))
		}
		body = map[string]any{"items": items, "nextCursor": ""}
	case path == "/subjects" && q.Get("cursor") == "":
		next := "cGFnZTI"
		if a.fault == "unpaged" {
			next = ""
		}
		body = map[string]any{"items": []any{map[string]any{"subject": map[string]any{"namespace": "kube-system", "name": "coredns"}, "score": nil}}, "nextCursor": next}
	case path == "/subjects" && q.Get("cursor") == "cGFnZTI":
		items := []any{map[string]any{"subject": map[string]any{"kind": "Deployment", "namespace": a.seeded, "name": "cmp-bad"}, "score": 84, "counts": map[string]int{"pass": 2}}}
		if a.fault == "hundred" {
			items = append(items, map[string]any{"subject": map[string]any{"kind": "Deployment", "namespace": "acme", "name": "web"}, "score": 100, "counts": map[string]int{"pass": 0}})
		}
		body = map[string]any{"items": items, "nextCursor": ""}
	default:
		w.WriteHeader(http.StatusNotFound)
		body = map[string]string{"error": "scope-not-found"}
	}
	_ = json.NewEncoder(w).Encode(body)
}

func TestCompliancePosture(t *testing.T) {
	for fault, want := range map[string]string{
		"":            "",
		"nocluster":   "the Sovereign posture names no cluster",
		"silent":      "the subject route answers 404 for the seed",
		"rows":        "the seed has 2 finding rows, the model 3 checks",
		"twice":       "the seed's row of check replicas is of no check of the model, or a second row of it",
		"score":       "the seed's score is 85; rule 2 over its rows gives 84",
		"unjudged":    "no row of the seed is pass, fail or warn yet",
		"axis":        "the axis reliability has the value 74 with num 9 and den 12; floor(100 num / den) is 75",
		"overall":     "overall is 70; rule 4 over the axis values gives 71",
		"nooverall":   "overall is null; rule 4 over the axis values gives null",
		"noexempt":    "no finding has the result exempt",
		"wrongexempt": "the model does not exempt the namespace monitoring for it",
		"hundred":     "the subject Deployment acme/web has score 100 and no pass",
		"unpaged":     "the 1 subjects listed do not hold the seed",
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			a := &postureAPI{fault: fault, frames: make(chan string, 8)}
			var calls []string
			kubectl := func(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
				a.Lock()
				defer a.Unlock()
				calls = append(calls, strings.Join(args, " "))
				switch {
				case args[0] == "get":
					return []byte(postureModelJSON), nil
				case len(args) > 2 && args[2] == "get":
					return []byte("registry.example/kyverno:v1\n"), nil
				case len(args) > 2 && args[2] == "apply":
					a.seeded = args[1]
					a.frames <- `{"kinds":["finding"]}`
				}
				return nil, nil
			}
			srv := httptest.NewServer(a)
			defer srv.Close()
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(compliancePostureID, StateExpectedFail)}},
				[]Check{compliancePostureCheck{kubectl: kubectl, wait: 300 * time.Millisecond}}, cc, true)
			if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
			if fault != "nocluster" { // the seed is applied once, and its namespace is always deleted
				ns := strings.TrimPrefix(calls[2], "create namespace ")
				wantCalls := []string{"get compliancemodels.compliance.openova.io default -o json",
					"-n kyverno get deploy -o jsonpath={.items[0].spec.template.spec.containers[0].image}",
					"create namespace " + ns, "-n " + ns + " apply -f -", "delete namespace " + ns + " --wait=false --ignore-not-found"}
				if !reflect.DeepEqual(calls, wantCalls) {
					t.Errorf("kubectl calls %q, want %q", calls, wantCalls)
				}
			}
		})
	}
}

// TestPostureRules: rule 2 caps a score while a mandatory check fails in an
// environment type of the cap, and only then; rule 4 leaves out a group with
// no value.
func TestPostureRules(t *testing.T) {
	m := postureModel{checks: map[string]postureModelCheck{"a": {weight: 9}, "m": {weight: 1, mandatory: true}},
		groupOf: map[string]string{"x": "run", "y": "security"}, groups: []postureGroup{{"run", 1}, {"security", 3}},
		capValue: 74, capTypes: map[string]bool{"prod": true}}
	rows := []postureFinding{{Check: "a", Result: "pass"}, {Check: "m", Result: "fail"}} // 9 of 10: 90
	for env, want := range map[string]string{"acme-prod": "74", "acme-dev": "90", "": "90"} {
		if got := show(m.ruleTwo(env, rows)); got != want {
			t.Errorf("rule 2 in environment %q: %s, want %s", env, got, want)
		}
	}
	one, three := 50, 90
	p := posturePosture{Axes: []postureAxis{{ID: "x", Value: &one}, {ID: "y", Value: &three}}}
	if got := show(m.ruleFour(p)); got != "80" { // (1 * 50 + 3 * 90) / 4
		t.Errorf("rule 4: %s, want 80", got)
	}
	p.Axes = p.Axes[:1]
	if got := show(m.ruleFour(p)); got != "50" {
		t.Errorf("rule 4 with the group security left out: %s, want 50", got)
	}
}

func TestCompliancePostureRegistered(t *testing.T) {
	c, ok := registry[compliancePostureID].(compliancePostureCheck)
	if !ok || c.kubectl == nil || c.wait != 120*time.Second {
		t.Fatalf("the registry must hold %s with kube.Region.Run and a wait of 120 seconds", compliancePostureID)
	}
}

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

// vulnModelJSON: replicas weighs 2, probes 4, the two checks of rule V 8 and 4.
const vulnModelJSON = `{"spec": {"severityWeights": {"critical": 8, "high": 4, "medium": 2, "low": 1},
  "mandatoryCap": {"value": 74, "environmentTypes": ["prod"]}, "groups": [{"id": "run", "weight": 1}],
  "checks": [{"id": "replicas", "severity": "medium"}, {"id": "probes", "severity": "high"},
    {"id": "vuln-critical-within-deadline", "severity": "critical", "mandatory": true}, {"id": "vuln-high-within-deadline", "severity": "high"}]}}`

// vulnReportsJSON: the ReplicaSet web-1 of the Deployment web has two reports
// (2 critical, 2 high), the StatefulSet db one (1 critical), the DaemonSet
// agent one with a medium entry only.
const (
	vulnWebNginx = `{"metadata": {"namespace": "ns", "name": "replicaset-web-1-nginx", "labels": {"trivy-operator.resource.kind": "ReplicaSet", "trivy-operator.resource.name": "web-1"}},
   "report": {"vulnerabilities": [{"severity": "CRITICAL"}, {"severity": "CRITICAL"}, {"severity": "HIGH"}, {"severity": "LOW"}]}},`
	vulnWebSidecar = `{"metadata": {"namespace": "ns", "name": "replicaset-web-1-sidecar", "labels": {"trivy-operator.resource.kind": "ReplicaSet", "trivy-operator.resource.name": "web-1"}},
   "report": {"vulnerabilities": [{"severity": "HIGH"}]}},`
	vulnDB = `{"metadata": {"namespace": "ns", "name": "statefulset-db-redis", "labels": {"trivy-operator.resource.kind": "StatefulSet", "trivy-operator.resource.name": "db"}},
   "report": {"vulnerabilities": [{"severity": "CRITICAL"}]}},`
	vulnAgent = `{"metadata": {"namespace": "ns", "name": "daemonset-agent-a", "labels": {"trivy-operator.resource.kind": "DaemonSet", "trivy-operator.resource.name": "agent"}},
   "report": {"vulnerabilities": [{"severity": "MEDIUM"}]}}`
)

var vulnReportsJSON = `{"items": [` + vulnWebNginx + vulnWebSidecar + vulnDB + vulnAgent + `]}`

const vulnReplicaSetsJSON = `{"items": [{"metadata": {"namespace": "ns", "name": "web-1",
  "ownerReferences": [{"kind": "Deployment", "name": "web", "controller": true}]}}]}`

// vulnAPI answers the routes the check reads, for one fault.
type vulnAPI struct {
	sync.Mutex
	fault, seeded string
	frames        chan string
}

func (a *vulnAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/sovereigns/dep/compliance")
	if path == "/stream" {
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			w.(http.Flusher).Flush()
			select {
			case text := <-a.frames:
				_, _ = io.WriteString(w, "id: 1\nevent: change\ndata: "+text+"\n\n")
			case <-r.Context().Done():
				return
			}
		}
	}
	a.Lock()
	defer a.Unlock()
	q := r.URL.Query()
	counts := func(critical, high int, scanned bool) map[string]any {
		return map[string]any{"critical": critical, "high": high, "scanned": scanned}
	}
	var body any
	switch {
	case path == "/posture":
		body = map[string]any{"cluster": "c1"}
	case path == "/subjects" && q.Get("scope") == "workload":
		byID := map[string]map[string]any{"c1/ns/Deployment/web": counts(2, 2, true), "c1/ns/StatefulSet/db": counts(1, 0, true), "c1/ns/DaemonSet/agent": counts(0, 0, true)}
		if a.fault == "count" {
			byID["c1/ns/StatefulSet/db"] = counts(2, 0, true)
		}
		body = map[string]any{"items": []any{map[string]any{"vulnerabilities": byID[q.Get("scopeId")]}}}
	case path == "/subjects/c1/"+a.seeded+"/Deployment/cmp-bad" && a.seeded != "":
		score, result, scanned := 66, "not-measured", false // probes 4 of 6
		switch a.fault {
		case "score":
			score = 40
		case "measured":
			result = "pass"
		case "scanned":
			scanned = true
		}
		row := func(check, result string) map[string]any { return map[string]any{"check": check, "result": result} }
		body = map[string]any{"subject": map[string]any{"score": score, "vulnerabilities": counts(0, 0, scanned)},
			"findings": []any{row("replicas", "fail"), row("probes", "pass"), row("vuln-critical-within-deadline", result), row("vuln-high-within-deadline", "not-measured")}}
	case path == "/vulnerabilities" && q.Get("scopeId") == "c1/"+a.seeded:
		notScanned := 1
		if a.fault == "notscanned" {
			notScanned = 0
		}
		body = map[string]any{"summary": map[string]any{"notScanned": notScanned},
			"items": []any{map[string]any{"subject": map[string]any{"name": "cmp-bad"}, "scanned": false}}}
	default:
		w.WriteHeader(http.StatusNotFound)
		body = map[string]any{"error": "scope-not-found"}
	}
	_ = json.NewEncoder(w).Encode(body)
}

func TestVulnerabilities(t *testing.T) {
	for fault, want := range map[string]string{
		"":           "",
		"nocheck":    "the model of region-a has no check vuln-high-within-deadline",
		"fewreports": "nothing was measured: 2 workloads of region-a have vulnerability reports, the check needs 3",
		"count":      "the workload c1/ns/StatefulSet/db: its 1 reports hold 1 critical and 0 high entries; the route gives critical 2",
		"scanned":    "the seed has no Pod and no report, yet its row is scanned true",
		"measured":   "want not-measured for both",
		"score":      "the seed's score is 40; rule 2 over its rows less those of rule V gives 66",
		"notscanned": "summary.notScanned 0 and 1 rows",
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			a := &vulnAPI{fault: fault, frames: make(chan string, 8)}
			var calls []string
			kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
				a.Lock()
				defer a.Unlock()
				calls = append(calls, strings.Join(args, " "))
				switch {
				case args[0] == "get" && args[1] == modelResource && fault == "nocheck":
					return []byte(strings.Replace(vulnModelJSON, `, {"id": "vuln-high-within-deadline", "severity": "high"}`, "", 1)), nil
				case args[0] == "get" && args[1] == modelResource:
					return []byte(vulnModelJSON), nil
				case args[0] == "get" && args[1] == vulnerabilityReports && fault == "fewreports":
					return []byte(`{"items": [` + vulnDB + vulnAgent + `]}`), nil
				case args[0] == "get" && args[1] == vulnerabilityReports:
					return []byte(vulnReportsJSON), nil
				case args[0] == "get" && args[1] == "replicasets":
					return []byte(vulnReplicaSetsJSON), nil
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
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(vulnerabilitiesID, StateExpectedFail)}},
				[]Check{vulnerabilitiesCheck{kubectl: kubectl, wait: 300 * time.Millisecond}}, cc, true)
			if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
			if fault == "" || fault == "score" { // the seed is applied once, and its namespace is always deleted
				ns := strings.TrimPrefix(calls[4], "create namespace ")
				wantCalls := []string{"get compliancemodels.compliance.openova.io default -o json",
					"get vulnerabilityreports.aquasecurity.github.io -A -o json", "get replicasets -A -o json",
					"-n kyverno get deploy -o jsonpath={.items[0].spec.template.spec.containers[0].image}",
					"create namespace " + ns, "-n " + ns + " apply -f -", "delete namespace " + ns + " --wait=false --ignore-not-found"}
				if !reflect.DeepEqual(calls, wantCalls) {
					t.Errorf("kubectl calls %q, want %q", calls, wantCalls)
				}
			}
		})
	}
}

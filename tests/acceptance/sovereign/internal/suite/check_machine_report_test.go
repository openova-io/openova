package suite

import (
	"context"
	"encoding/json"
	"errors"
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

// machineReportJSON returns the two vulnerability reports of the controller
// in namespace fleet, edited by fault. Report m-1 holds critical 2 (one in
// upper case), high 2 (one with result Fail), fixable 2; the pass of a fixed
// advisory, a medium fail and the database age do not count. Report m-2 is
// cut and holds high 1, fixable 1.
func machineReportJSON(fault string) string {
	scope := func(name string) obj {
		return obj{"apiVersion": "machines.openova.io/v1alpha1", "kind": "Machine", "namespace": "fleet", "name": name, "uid": "u-" + name}
	}
	row := func(policy, result, severity, fixed string) obj {
		r := obj{"source": "machine-vulnerability", "policy": policy, "rule": "openssl", "result": result,
			"properties": obj{"fixedVersion": fixed, "publishedAt": "2026-11-01T00:00:00Z", "exposure": "internet"}}
		if severity != "" {
			r["severity"] = severity
		}
		return r
	}
	m1 := obj{"metadata": obj{"namespace": "fleet", "name": "machine-m-1-vulnerability"}, "scope": scope("m-1"),
		"results": []obj{{"source": "machine-vulnerability", "policy": "vulnerability-database", "result": "pass"},
			row("CVE-1", "fail", "critical", "1.2"), row("CVE-2", "fail", "CRITICAL", ""), row("CVE-3", "fail", "high", "2"),
			row("CVE-4", "pass", "high", "3"), row("CVE-5", "fail", "medium", "1"), row("CVE-6", "Fail", "high", "")}}
	m2 := obj{"metadata": obj{"namespace": "fleet", "name": "machine-m-2-vulnerability", "annotations": obj{machineReportTruncated: "true"}},
		"scope": scope("m-2"), "results": []obj{row("CVE-7", "fail", "high", "9")}}
	switch fault {
	case "none":
		return kubeList()
	case "scope":
		m2["scope"] = obj{"apiVersion": "v1", "kind": "Node", "namespace": "fleet", "name": "m-2"}
	case "otherns":
		m2["scope"].(obj)["namespace"] = "elsewhere"
	case "group":
		m2["scope"].(obj)["apiVersion"] = "cluster.x-k8s.io/v1beta1"
	case "machinepool":
		m2["scope"].(obj)["kind"] = "MachinePool"
	case "noname":
		m2["scope"].(obj)["name"] = ""
	}
	return kubeList(m2, m1)
}

// machineAPI answers the routes the check reads, for one fault.
type machineAPI struct {
	sync.Mutex
	fault string
	paths []string
}

func (a *machineAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.Lock()
	defer a.Unlock()
	a.paths = append(a.paths, r.URL.RequestURI())
	finding := func(check, result, report string) obj {
		return obj{"check": check, "result": result, "reportedResult": result,
			"evidence": obj{"apiVersion": "wgpolicyk8s.io/v1alpha2", "kind": "PolicyReport", "namespace": "fleet", "name": report}}
	}
	var body any
	switch strings.TrimPrefix(r.URL.Path, "/api/v1/sovereigns/dep/compliance") {
	case "/posture":
		body = obj{"cluster": "c1"}
		if a.fault == "nocluster" {
			body = obj{"cluster": ""}
		}
	case "/subjects/c1/fleet/Machine/m-1":
		v := obj{"critical": 2, "high": 2, "criticalOverdue": 1, "fixable": 2, "scanned": true}
		switch a.fault {
		case "high":
			v["high"] = 3
		case "critical":
			v["critical"] = 1
		case "fixable":
			v["fixable"] = 4
		}
		critical, high := finding(machineVulnCritical, "fail", "machine-m-1-vulnerability"), finding(machineVulnHigh, "pass", "machine-m-1-vulnerability")
		switch a.fault {
		case "uncut":
			high["reportedResult"] = "not-measured"
		case "evidence":
			high["evidence"].(obj)["name"] = "machine-m-2-vulnerability"
		case "evidencens":
			high["evidence"].(obj)["namespace"] = "elsewhere"
		case "noevidence":
			high["evidence"] = nil
		case "kind":
			critical["evidence"].(obj)["kind"] = "VulnerabilityReport"
		}
		findings := []obj{critical, high, finding("machine-hardening-passes", "fail", "machine-m-1-hardening")}
		if a.fault == "missing" {
			findings = []obj{critical}
		}
		body = obj{"subject": obj{"vulnerabilities": v}, "findings": findings}
	case "/subjects/c1/fleet/Machine/m-2":
		if a.fault == "lag" && len(a.paths) < 4 { // the read model holds the subject from the second round on
			w.WriteHeader(http.StatusNotFound)
			body = obj{"error": "scope-not-found"}
			break
		}
		v := obj{"critical": 0, "high": 1, "criticalOverdue": 0, "fixable": 1, "scanned": a.fault != "unscanned"}
		high := finding(machineVulnHigh, "not-measured", "machine-m-2-vulnerability")
		switch a.fault {
		case "cutpass":
			high["reportedResult"] = "pass"
		case "cutfail": // a cut report with an overdue vulnerability fails: a fact, not an estimate
			high["result"], high["reportedResult"] = "fail", "fail"
		}
		body = obj{"subject": obj{"vulnerabilities": v}, "findings": []obj{finding(machineVulnCritical, "not-measured", "machine-m-2-vulnerability"), high}}
	default:
		w.WriteHeader(http.StatusNotFound)
		body = obj{"error": "scope-not-found"}
	}
	_ = json.NewEncoder(w).Encode(body)
}

func TestMachineReport(t *testing.T) {
	for _, c := range []struct {
		fault string
		wait  time.Duration
		want  string // empty: PASS
	}{
		{fault: ""},
		{fault: "lag", wait: 400 * time.Millisecond},
		{fault: "lag", want: "the Machine fleet/m-2: GET /api/v1/sovereigns/dep/compliance/subjects/c1/fleet/Machine/m-2: HTTP 404"},
		{fault: "none", want: "nothing was measured: no Machine in region region-a has a vulnerability report of the machine controller"},
		{fault: "kubectl", want: "[region-a] the vulnerability reports of the machine controller: the server is unreachable"},
		{fault: "nocluster", want: "the Sovereign posture names no cluster"},
		{fault: "high", want: "the Machine fleet/m-1: the subject counts {Critical:2 High:3 Fixable:2 Scanned:true}; report machine-m-1-vulnerability holds {Critical:2 High:2 Fixable:2 Scanned:true}"},
		{fault: "critical", want: "the subject counts {Critical:1 High:2 Fixable:2 Scanned:true}"},
		{fault: "fixable", want: "the subject counts {Critical:2 High:2 Fixable:4 Scanned:true}"},
		{fault: "unscanned", want: "the Machine fleet/m-2: the subject counts {Critical:0 High:1 Fixable:1 Scanned:false}"},
		{fault: "cutpass", want: `the Machine fleet/m-2: the finding machine-vuln-high-within-deadline answers "pass" for a report the controller cut=true`},
		{fault: "uncut", want: `the Machine fleet/m-1: the finding machine-vuln-high-within-deadline answers "not-measured" for a report the controller cut=false`},
		{fault: "evidence", want: "the Machine fleet/m-1: the finding machine-vuln-high-within-deadline does not name report machine-m-1-vulnerability as its evidence"},
		{fault: "evidencens", want: "the Machine fleet/m-1: the finding machine-vuln-high-within-deadline does not name report machine-m-1-vulnerability as its evidence"},
		{fault: "noevidence", want: "the finding machine-vuln-high-within-deadline does not name report machine-m-1-vulnerability as its evidence: <nil>"},
		{fault: "kind", want: "the finding machine-vuln-critical-within-deadline does not name report machine-m-1-vulnerability as its evidence"},
		{fault: "missing", want: "the Machine fleet/m-1: the subject has no finding machine-vuln-high-within-deadline"},
		{fault: "scope", want: "[region-a] PolicyReport fleet/machine-m-2-vulnerability is labelled a vulnerability report but its scope is not a Machine of its namespace"},
		{fault: "otherns", want: "PolicyReport fleet/machine-m-2-vulnerability is labelled a vulnerability report but its scope is not a Machine of its namespace"},
		{fault: "group", want: "PolicyReport fleet/machine-m-2-vulnerability is labelled a vulnerability report but its scope is not a Machine of its namespace"},
		{fault: "machinepool", want: "PolicyReport fleet/machine-m-2-vulnerability is labelled a vulnerability report but its scope is not a Machine of its namespace"},
		{fault: "noname", want: "PolicyReport fleet/machine-m-2-vulnerability is labelled a vulnerability report but its scope is not a Machine of its namespace"},
		{fault: "cutfail"},
	} {
		t.Run("fault="+c.fault+"/wait="+c.wait.String(), func(t *testing.T) {
			a := &machineAPI{fault: c.fault}
			var calls []string
			kubectl := func(region kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
				calls = append(calls, region.ID+": "+strings.Join(args, " "))
				if c.fault == "kubectl" {
					return nil, errors.New("the server is unreachable")
				}
				return []byte(machineReportJSON(c.fault)), nil
			}
			srv := httptest.NewServer(a)
			defer srv.Close()
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(machineReportID, StateExpectedFail)}},
				[]Check{machineReportCheck{kubectl: kubectl, wait: c.wait}}, cc, true)
			if res := r.run.Checks[0]; (c.want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, c.want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, c.want)
			}
			if c.fault == "nocluster" {
				if len(calls) != 0 {
					t.Errorf("the check read the cluster with no posture cluster: %q", calls)
				}
				return
			}
			// The reports are read in the first region only, once per round.
			rounds := 1
			if c.fault == "lag" && c.wait > 0 {
				rounds = 2
			}
			want := []string{}
			for range rounds {
				want = append(want, "region-a: get policyreports.wgpolicyk8s.io -A -l machines.openova.io/report=vulnerability -o json")
			}
			if !reflect.DeepEqual(calls, want) {
				t.Errorf("kubectl calls %q, want %q", calls, want)
			}
			if c.fault == "" { // the subject of each Machine is read, under the cluster of the posture
				wantPaths := []string{"/api/v1/sovereigns/dep/compliance/posture",
					"/api/v1/sovereigns/dep/compliance/subjects/c1/fleet/Machine/m-1", "/api/v1/sovereigns/dep/compliance/subjects/c1/fleet/Machine/m-2"}
				if !reflect.DeepEqual(a.paths, wantPaths) {
					t.Errorf("the check read %q, want %q", a.paths, wantPaths)
				}
			}
		})
	}
}

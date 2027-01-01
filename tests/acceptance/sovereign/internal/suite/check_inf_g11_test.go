package suite

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

func fakeMachine(name, class string) obj {
	return obj{"metadata": kubeMeta("catalyst-infra", name), "spec": obj{"class": class}}
}

func fakeMachineRun(name, kind, phase, finished string) obj {
	return obj{"metadata": kubeMeta("catalyst-infra", name), "spec": obj{"kind": kind, "policyRef": obj{"kind": "ScanPolicy", "name": "nodes"}},
		"status": obj{"phase": phase, "finishedAt": finished}}
}

// fakeVulnReport is a vulnerability report: the rule database-age with the given
// result, and one fail result; version "" leaves databaseVersion out of the fail result.
func fakeVulnReport(node, age, version string) obj {
	fail := obj{"source": "machine-vulnerability", "policy": "CVE-2020-8203", "rule": "lodash", "result": "fail", "properties": obj{"fixedVersion": "4.17.19"}}
	if version != "" {
		fail["properties"].(obj)["databaseVersion"] = version
	}
	return obj{"metadata": kubeMeta("catalyst-infra", "machine-"+node+"-vulnerability"), "results": []obj{
		{"source": "machine-vulnerability", "policy": "vulnerability-database", "rule": "database-age", "result": age, "properties": obj{"databaseVersion": "2026-11-30T06:00:00Z"}}, fail}}
}

// g11Console is the console of an installation of two regions, ra and rb. change
// alters the rows of rb, by kind; a kind it deletes answers 404.
func g11Console(t *testing.T, change func(rb map[string][]obj)) *CheckContext {
	t.Helper()
	const db = "2026-11-30T06:00:00Z"
	region := func() map[string][]obj {
		return map[string][]obj{
			g11Machines: {fakeMachine("cp-1", "node"), fakeMachine("cp-2", "node"), fakeMachine("vm-1", "virtual-machine")},
			g11Runs: {fakeMachineRun("nodes-a", "scan", "Failed", "2026-12-01T02:40:00Z"), fakeMachineRun("nodes-b", "scan", "Succeeded", "2026-11-30T02:40:00Z"),
				fakeMachineRun("nodes-c", "rematch", "Succeeded", "2026-12-01T03:40:00Z")},
			g11Reports: {fakeVulnReport("cp-1", "pass", db), fakeVulnReport("cp-2", "pass", db)},
		}
	}
	ra, rb := region(), region()
	change(rb)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := strings.TrimPrefix(r.URL.Path, "/api/v1/sovereigns/dep/k8s/")
		if _, served := rb[kind]; !served {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		items, clusters := []obj{}, []string{"home"}
		for _, o := range ra[kind] {
			o["cluster"] = "home"
			items = append(items, o)
		}
		if rb[kind] != nil { // nil: the console lost the region and says nothing of it
			clusters = append(clusters, "dep-rb")
		}
		for _, o := range rb[kind] {
			o["cluster"] = "dep-rb"
			items = append(items, o)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "clusters": clusters, "ageSeconds": 3})
	}))
	t.Cleanup(srv.Close)
	return &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "ra"}, {ID: "rb"}}}
}

func runG11(cc *CheckContext) *runner {
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(infG11ID, StateRequired)}}, []Check{vulnReportsCheck{}}, cc, true)
	return r
}

func TestVulnReportsCheck(t *testing.T) {
	if _, ok := registry[infG11ID]; !ok || infG11ID != "INF-G11" {
		t.Fatalf("check %s is not registered", infG11ID)
	}
	const db = "2026-11-30T06:00:00Z"
	set := func(kind string, rows ...obj) func(map[string][]obj) {
		return func(rb map[string][]obj) { rb[kind] = rows }
	}
	noAge := fakeVulnReport("cp-2", "pass", db)
	noAge["results"] = noAge["results"].([]obj)[1:]
	elsewhere := fakeMachineRun("nodes-b", "scan", "Succeeded", "2026-11-30T02:40:00Z")
	elsewhere["metadata"] = kubeMeta("app", "nodes-b")
	for name, c := range map[string]struct {
		change func(map[string][]obj)
		want   string
	}{
		"good":       {func(map[string][]obj) {}, ""},
		"no node":    {set(g11Machines, fakeMachine("vm-1", "virtual-machine")), "no Machine of class node in catalyst-infra"},
		"no scan":    {set(g11Runs, fakeMachineRun("nodes-a", "scan", "Failed", "2026-12-01T02:40:00Z")), "no MachineRun of kind scan of the policy nodes has the phase Succeeded"},
		"too young":  {func(rb map[string][]obj) { rb[g11Runs] = []obj{} }, "no MachineRun of kind scan of the policy nodes has the phase Succeeded"},
		"other scan": {set(g11Runs, elsewhere), "no MachineRun of kind scan of the policy nodes has the phase Succeeded"},
		"no report":  {set(g11Reports, fakeVulnReport("cp-1", "pass", db)), "node cp-2 has no PolicyReport machine-cp-2-vulnerability"},
		"no version": {set(g11Reports, fakeVulnReport("cp-1", "pass", db), fakeVulnReport("cp-2", "pass", "")), "1 results of machine-cp-2-vulnerability have no databaseVersion"},
		"stale":      {set(g11Reports, fakeVulnReport("cp-1", "pass", db), fakeVulnReport("cp-2", "warn", db)), "the rule database-age of machine-cp-2-vulnerability is warn"},
		"no age":     {set(g11Reports, fakeVulnReport("cp-1", "pass", db), noAge), "machine-cp-2-vulnerability has no result of the rule database-age"},
	} {
		r := runG11(g11Console(t, c.change))
		got, steps := r.run.Checks[0], r.run.Steps
		switch {
		case len(steps) != 2 || steps[0].Status != Pass:
			t.Errorf("%s: region ra is not judged for itself: %d steps, the first %+v", name, len(steps), steps[0])
		case c.want == "" && got.Status != Pass:
			t.Errorf("%s: want PASS in two regions, got %+v", name, got)
		case c.want != "" && (steps[1].Status != Fail || !strings.Contains(steps[1].Error, c.want)):
			t.Errorf("%s: want FAIL of region rb with %q, got %+v", name, c.want, steps[1])
		}
	}
	// An answer that is missing, or that leaves a region out, fails every region.
	for name, c := range map[string]struct {
		change func(map[string][]obj)
		want   string
	}{
		"not served":  {func(rb map[string][]obj) { delete(rb, g11Machines) }, "HTTP 404"},
		"region lost": {func(rb map[string][]obj) { rb[g11Runs] = nil }, "no rows can be tied to the regions"},
	} {
		if got := runG11(g11Console(t, c.change)).run.Checks[0]; got.Status != Fail || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: want FAIL with %q, got %+v", name, c.want, got)
		}
	}
	if got := runG11(&CheckContext{Regions: []kube.Region{{ID: "ra"}}}).run.Checks[0]; got.Status != Fail || !strings.Contains(got.Reason, "needs a console session") {
		t.Errorf("without a session: %+v", got)
	}
	ev := runG11(g11Console(t, func(map[string][]obj) {})).run.Steps[0].Evidence
	if ev["scan_run"] != "nodes-b" || strings.Join(ev["nodes"].([]string), ",") != "cp-1,cp-2" || ev["database_versions"].(map[string]string)["cp-2"] != db {
		t.Errorf("the evidence is %+v", ev)
	}
}

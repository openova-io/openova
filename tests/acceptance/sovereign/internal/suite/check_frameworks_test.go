package suite

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The model of the fake region: a native framework on the report bench that
// does not assess the controls under 1., and a mapped framework of five
// controls of which it lists three.
const frameworksModelJSON = `{"spec": {"frameworks": [
  {"id": "cis", "type": "native", "nativeReport": "bench", "notAssessed": [{"prefix": "1.", "reason": "node files"}]},
  {"id": "nist", "type": "mapped", "controlCount": 5, "controls": [
    {"id": "AC-6", "checks": ["a", "b"]}, {"id": "CM-6", "checks": ["c"]}, {"id": "SC-7", "checks": ["d"]}]}]}}`

// The report bench: 1.1.1 under the prefix and 5.4.1 with no count are not
// assessed; 5.1.1 fails and 5.2.1 passes.
const benchReportJSON = `{"metadata": {"name": "bench", "resourceVersion": "7"}, "status": {"summaryReport": {"controlCheck": [
  {"id": "1.1.1", "totalFail": 0}, {"id": "5.1.1", "totalFail": 2}, {"id": "5.2.1", "totalFail": 0}, {"id": "5.4.1"}]}}}`

// frameworksAPI answers routes R2 and R15 by hand: route R2 counts a pass 2 not
// measured 1, b pass 1 warn 1, c pass 3, d not measured 4. So AC-6 fails (b
// warns), CM-6 passes and SC-7 is not measured: score floor(100*1/2) = 50,
// coverage floor(100*2/3) = 66, notAssessed 5-3 = 2. The report gives cis one
// pass and one fail: score 50, coverage 100, notAssessed 2.
type frameworksAPI struct {
	sync.Mutex
	fault string
	reads int
}

func (a *frameworksAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.Lock()
	defer a.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/sovereigns/dep/compliance")
	if strings.HasPrefix(path, "/frameworks") && r.URL.Query().Get("drafts") != "true" {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error": "framework-not-found"}`)
		return
	}
	nothing := a.fault == "nothing"
	cisRow := `{"id": "cis", "type": "native", "draft": false, "score": 50, "coverage": 100, "controls": {"pass": 1, "fail": 1, "notMeasured": 0}, "notAssessed": 2}`
	cisControls := `[{"id": "5.1.1", "status": "fail", "checks": []}, {"id": "5.2.1", "status": "pass", "checks": []}]`
	switch a.fault {
	case "local":
		cisRow = `{"id": "cis", "type": "native", "draft": false, "score": null, "coverage": null, "controls": {"pass": 0, "fail": 0, "notMeasured": 0}, "notAssessed": 0, "reason": "The benchmark report bench cannot be read: kind not registered"}`
		cisControls = `[]`
	case "localscore":
		cisRow = `{"id": "cis", "type": "native", "draft": false, "score": 50, "coverage": null, "controls": {"pass": 0, "fail": 0, "notMeasured": 0}, "notAssessed": 0, "reason": "The benchmark report bench cannot be read"}`
		cisControls = `[]`
	case "nativestatus":
		cisControls = `[{"id": "5.1.1", "status": "pass", "checks": []}, {"id": "5.2.1", "status": "pass", "checks": []}]`
	}
	nistRow := `{"id": "nist", "type": "mapped", "draft": true, "score": 50, "coverage": 66, "controls": {"pass": 1, "fail": 1, "notMeasured": 1}, "notAssessed": 2}`
	nistControls := `[{"id": "AC-6", "status": "fail", "checks": [{"id": "a", "fail": 0, "pass": 2, "notMeasured": 1}, {"id": "b", "fail": 1, "pass": 1, "notMeasured": 0}]},
	  {"id": "CM-6", "status": "pass", "checks": [{"id": "c", "fail": 0, "pass": 3, "notMeasured": 0}]},
	  {"id": "SC-7", "status": "not-measured", "checks": [{"id": "d", "fail": 0, "pass": 0, "notMeasured": 4}]}]`
	switch a.fault {
	case "score":
		nistRow = strings.Replace(nistRow, `"score": 50`, `"score": 66`, 1)
	case "status":
		nistControls = strings.Replace(nistControls, `"id": "CM-6", "status": "pass"`, `"id": "CM-6", "status": "not-measured"`, 1)
	case "checkcounts":
		nistControls = strings.Replace(nistControls, `{"id": "a", "fail": 0, "pass": 2,`, `{"id": "a", "fail": 0, "pass": 3,`, 1)
	case "nothing":
		nistRow = `{"id": "nist", "type": "mapped", "draft": true, "score": null, "coverage": 0, "controls": {"pass": 0, "fail": 0, "notMeasured": 3}, "notAssessed": 2}`
		nistControls = `[{"id": "AC-6", "status": "not-measured", "checks": [{"id": "a", "fail": 0, "pass": 0, "notMeasured": 1}, {"id": "b", "fail": 0, "pass": 0, "notMeasured": 1}]},
		  {"id": "CM-6", "status": "not-measured", "checks": [{"id": "c", "fail": 0, "pass": 0, "notMeasured": 1}]},
		  {"id": "SC-7", "status": "not-measured", "checks": [{"id": "d", "fail": 0, "pass": 0, "notMeasured": 4}]}]`
	}
	listNist := nistRow
	switch a.fault {
	case "listrow":
		listNist = strings.Replace(nistRow, `"coverage": 66`, `"coverage": 70`, 1)
	case "nonotassessed":
		listNist = strings.Replace(nistRow, `, "notAssessed": 2`, ``, 1)
	}
	var body string
	switch path {
	case "/checks":
		a.reads++
		d := `{"id": "d", "counts": {"pass": 0, "fail": 0, "warn": 0, "notMeasured": 4}}`
		if a.fault == "unstable" {
			d = strings.Replace(d, `"notMeasured": 4`, `"notMeasured": `+itoaJSON(a.reads), 1)
		}
		if nothing {
			body = `{"items": [{"id": "a", "counts": {"notMeasured": 1}}, {"id": "b", "counts": {"notMeasured": 1}}, {"id": "c", "counts": {"notMeasured": 1}}, ` + d + `]}`
		} else {
			body = `{"items": [{"id": "a", "counts": {"pass": 2, "notMeasured": 1}}, {"id": "b", "counts": {"pass": 1, "warn": 1}}, {"id": "c", "counts": {"pass": 3}}, ` + d + `]}`
		}
	case "/frameworks":
		if a.fault == "missing" {
			body = `{"items": [` + listNist + `]}`
		} else {
			body = `{"items": [` + cisRow + `, ` + listNist + `]}`
		}
	case "/frameworks/cis":
		body = `{"framework": ` + cisRow + `, "controls": ` + cisControls + `}`
	case "/frameworks/nist":
		body = `{"framework": ` + nistRow + `, "controls": ` + nistControls + `}`
	default:
		w.WriteHeader(http.StatusNotFound)
		body = `{"error": "not-found"}`
	}
	_, _ = io.WriteString(w, body)
}

func itoaJSON(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestFrameworks(t *testing.T) {
	for fault, want := range map[string]string{
		"":              "",
		"local":         "",
		"localscore":    "cis: the region serves no benchmark report, yet route R15 says score 50",
		"score":         "nist: route R15 says type mapped, controls {Pass:1 Fail:1 NotMeasured:1}, score 66, coverage 66, notAssessed 2; the recomputation mapped, {Pass:1 Fail:1 NotMeasured:1}, 50, 66, 2",
		"status":        "nist: route R15 lists the controls",
		"checkcounts":   "nist: route R15 lists the controls",
		"nativestatus":  "cis: route R15 lists the controls",
		"missing":       "route R15 lists [nist mapped], the model [cis native nist mapped]",
		"nonotassessed": "the row of nist has no notAssessed",
		"listrow":       "nist: the row of the list",
		"nothing":       "nothing was measured: no control of a mapped framework passes or fails",
		"unstable":      "nist: route R2 changed between each of 5 pairs of reads",
		"noresults":     "cis: the benchmark report bench has no results after 50ms",
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			a := &frameworksAPI{fault: fault}
			var calls []string
			kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
				a.Lock()
				defer a.Unlock()
				calls = append(calls, strings.Join(args, " "))
				switch {
				case args[0] == "get" && args[1] == modelResource:
					return []byte(frameworksModelJSON), nil
				case args[0] == "api-resources" && (fault == "local" || fault == "localscore"):
					return []byte("vulnerabilityreports." + benchmarkGroup + "\n"), nil
				case args[0] == "api-resources":
					return []byte("vulnerabilityreports." + benchmarkGroup + "\n" + benchmarkResource + "\n"), nil
				case args[0] == "get" && args[1] == benchmarkResource && args[2] == "bench" && fault == "noresults":
					return []byte(`{"metadata": {"name": "bench"}, "status": {}}`), nil
				case args[0] == "get" && args[1] == benchmarkResource && args[2] == "bench":
					return []byte(benchReportJSON), nil
				}
				t.Errorf("unexpected kubectl %q", args)
				return nil, nil
			}
			srv := httptest.NewServer(a)
			defer srv.Close()
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(frameworksID, StateExpectedFail)}},
				[]Check{frameworksCheck{kubectl: kubectl, wait: 50 * time.Millisecond, poll: 10 * time.Millisecond}}, cc, true)
			if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
			read := strings.Join(calls, "\n")
			if fault == "" && !strings.Contains(read, "get "+benchmarkResource+" bench --ignore-not-found -o json") {
				t.Errorf("the check never read the report object; kubectl %q", calls)
			}
			for _, c := range calls { // the check only reads
				if verb := strings.Fields(c)[0]; verb != "get" && verb != "api-resources" {
					t.Errorf("kubectl %q writes", c)
				}
			}
		})
	}
}

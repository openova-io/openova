package suite

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// oscalAPI answers route R15 and route R17 from one posture as the API does:
// the mapped framework iso judges A.1 pass, A.2 fail and A.3 not measured;
// the native framework cis judges 1.1 pass; the draft framework draft lists no
// control. fault makes it answer otherwise; "row-not-list" makes the row of iso
// count one pass more than its list holds, in R15 and in the export's props.
type oscalAPI struct {
	sync.Mutex
	fault string
	reads int // the reads of a detail of R15
	asked []string
}

type oscalControl struct{ id, status string }

var oscalPosture = []struct {
	id, typ     string
	notAssessed int
	controls    []oscalControl
}{
	{"iso", "mapped", 90, []oscalControl{{"A.1", "pass"}, {"A.2", "fail"}, {"A.3", "not-measured"}}},
	{"cis", "native", 0, []oscalControl{{"1.1", "pass"}}},
	{"draft", "mapped", 4, nil},
}

func oscalProps(kv ...string) []map[string]string {
	var out []map[string]string
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, map[string]string{"name": kv[i], "ns": "https://openova.io/ns/oscal/catalyst", "value": kv[i+1]})
	}
	return out
}

func (a *oscalAPI) row(i int) (fwRow, []fwControl) {
	f := oscalPosture[i]
	notAssessed := f.notAssessed
	row := fwRow{ID: f.id, Type: f.typ, Draft: f.id == "draft", NotAssessed: &notAssessed}
	controls := []fwControl{}
	for _, c := range f.controls {
		switch c.status {
		case "pass":
			row.Controls.Pass++
		case "fail":
			row.Controls.Fail++
		default:
			row.Controls.NotMeasured++
		}
		controls = append(controls, fwControl{ID: c.id, Status: c.status, Checks: []fwCheck{}})
	}
	if a.fault == "row-not-list" && f.id == "iso" {
		row.Controls.Pass++
	}
	row.Score, row.Coverage = fwScore(row.Controls)
	return row, controls
}

func (a *oscalAPI) results(i int, base string) map[string]any {
	row, controls := a.row(i)
	ps := oscalProps("framework", row.ID, "framework-type", row.Type, "framework-status", "published",
		"controls-pass", strconv.Itoa(row.Controls.Pass), "controls-fail", strconv.Itoa(row.Controls.Fail),
		"controls-not-measured", strconv.Itoa(row.Controls.NotMeasured), "controls-not-assessed", oscalCount(row.NotAssessed),
		"score", oscalCount(row.Score), "coverage", oscalCount(row.Coverage))
	switch {
	case a.fault == "pass" && row.ID == "iso":
		ps[3]["value"] = "2"
	case a.fault == "fail" && row.ID == "iso":
		ps[4]["value"] = "0"
	case a.fault == "unmeasured-as-zero" && row.ID == "iso":
		ps[5]["value"] = "0"
	case a.fault == "unassessed-as-zero" && row.ID == "iso":
		ps[6]["value"] = "0"
	case a.fault == "score" && row.ID == "iso":
		ps[7]["value"] = "51"
	case a.fault == "none-as-zero" && row.ID == "draft":
		ps[8]["value"] = "0"
	case a.fault == "dup-prop" && row.ID == "iso":
		ps = append(ps, oscalProps("controls-pass", "1")...)
	}
	finding := func(id, state, reason string) map[string]any {
		return map[string]any{"props": oscalProps("label", id),
			"target": map[string]any{"type": "objective-id", "target-id": strings.ToLower(id), "status": map[string]string{"state": state, "reason": reason}}}
	}
	findings := []map[string]any{}
	for _, c := range controls {
		state := oscalStateOf(c.Status)
		switch {
		case a.fault == "state" && c.ID == "A.1":
			state = "not-satisfied"
		case a.fault == "missing" && c.ID == "A.2":
			continue
		case a.fault == "unmeasured" && c.ID == "A.3":
			state = "not-satisfied"
		case state == "":
			continue
		}
		findings = append(findings, finding(c.ID, state, c.Status))
		if a.fault == "twice" && c.ID == "A.1" {
			findings = append(findings, finding(c.ID, state, c.Status))
		}
	}
	if a.fault == "unlisted" && row.ID == "iso" {
		findings = append(findings, finding("Z.9", "satisfied", "pass"))
	}
	result := map[string]any{"props": ps, "findings": findings}
	results := []map[string]any{result}
	if a.fault == "results-two" && row.ID == "cis" {
		results = append(results, result)
	}
	href := base + "/frameworks/" + row.ID
	if a.fault == "import" && row.ID == "cis" {
		href = base + "/frameworks/iso"
	}
	return map[string]any{"assessment-results": map[string]any{"import-ap": map[string]string{"href": href}, "results": results}}
}

func (a *oscalAPI) component() map[string]any {
	var impls []map[string]any
	for i, f := range oscalPosture {
		_, controls := a.row(i)
		switch {
		case a.fault == "component-none" && f.id == "iso":
			continue
		case a.fault == "component-native" && f.id == "cis":
		case f.typ == "native" || len(controls) == 0:
			continue
		}
		var reqs []map[string]any
		for _, c := range controls {
			if a.fault == "component-missing" && c.ID == "A.2" {
				continue
			}
			reqs = append(reqs, map[string]any{"props": oscalProps("label", c.ID, "title", c.ID, "Rule_Id", "chk")})
		}
		impls = append(impls, map[string]any{"props": oscalProps("framework", f.id, "framework-status", "published"), "implemented-requirements": reqs})
	}
	if a.fault == "component-stray" {
		impls = append(impls, map[string]any{"props": oscalProps("framework", "ghost"), "implemented-requirements": []any{}})
	}
	return map[string]any{"component-definition": map[string]any{"components": []any{map[string]any{"control-implementations": impls}}}}
}

func (a *oscalAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.Lock()
	defer a.Unlock()
	a.asked = append(a.asked, r.URL.RequestURI())
	const base = "/api/v1/sovereigns/dep/compliance"
	write := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	q := r.URL.Query()
	switch path := r.URL.Path; {
	case q.Get("drafts") != "true":
		write(http.StatusBadRequest, map[string]string{"error": "invalid-parameter", "parameter": "drafts"})
	case path == base+"/frameworks":
		items := []fwRow{}
		for i := range oscalPosture {
			if a.fault != "empty" {
				row, _ := a.row(i)
				items = append(items, row)
			}
		}
		write(http.StatusOK, map[string]any{"items": items})
	case strings.HasPrefix(path, base+"/frameworks/"):
		for i, f := range oscalPosture {
			if path == base+"/frameworks/"+f.id {
				a.reads++
				row, controls := a.row(i)
				if a.fault == "moving" || a.fault == "moved-once" && a.reads == 1 {
					row.Reason = "read " + strconv.Itoa(a.reads)
				}
				write(http.StatusOK, map[string]any{"framework": row, "controls": controls})
				return
			}
		}
		write(http.StatusNotFound, map[string]string{"error": "framework-not-found"})
	case path == base+"/export/oscal" && a.fault == "not-wired":
		write(http.StatusServiceUnavailable, map[string]string{"error": "not-wired", "detail": "the export names the Sovereign by its FQDN, which the API is not given"})
	case path == base+"/export/oscal" && q.Get("document") == "component-definition":
		write(http.StatusOK, a.component())
	case path == base+"/export/oscal" && q.Get("document") == "assessment-results":
		for i, f := range oscalPosture {
			if q.Get("framework") == f.id {
				write(http.StatusOK, a.results(i, base))
				return
			}
		}
		write(http.StatusNotFound, map[string]string{"error": "framework-not-found"})
	default:
		write(http.StatusNotFound, map[string]string{"error": "not-found"})
	}
}

// The check passes when R17 exports what R15 judges, also when the posture
// moves once between two reads, and fails, naming why, on each way an export
// differs from the framework route or the route does not hold still.
func TestOSCALExportCheck(t *testing.T) {
	for fault, want := range map[string]string{
		"":                   "",
		"moved-once":         "",
		"pass":               `iso: R17 gives controls-pass "2", R15 "1"`,
		"fail":               `iso: R17 gives controls-fail "0", R15 "1"`,
		"unmeasured-as-zero": `iso: R17 gives controls-not-measured "0", R15 "1"`,
		"unassessed-as-zero": `iso: R17 gives controls-not-assessed "0", R15 "90"`,
		"row-not-list":       "iso: R17 has 1 satisfied and 1 not-satisfied findings, the row of R15 counts 2 pass and 1 fail",
		"score":              `iso: R17 gives score "51", R15 "50"`,
		"none-as-zero":       `draft: R17 gives coverage "0", R15 ""`,
		"dup-prop":           "iso: the result of R17 has no single prop controls-pass",
		"state":              "iso: R17 gives the control A.1 the state not-satisfied (pass), R15 judges it pass (want satisfied)",
		"unmeasured":         "iso: R17 has a finding for the control A.3, which R15 judges not-measured: it has none",
		"missing":            "iso: R15 judges the control A.2 fail and R17 has no finding for it",
		"twice":              "iso: R17 has two findings for the control A.1",
		"unlisted":           "iso: R17 has a finding for the control Z.9, which R15 does not list",
		"results-two":        "cis: R17 holds 2 results, want the one assessment of the framework",
		"import":             `cis: R17 points its import-ap at "/api/v1/sovereigns/dep/compliance/frameworks/iso", not at the framework route of cis`,
		"moving":             "iso: the posture of the framework moved between the two reads of R15 in each of 3 attempts",
		"not-wired":          "HTTP 503",
		"empty":              "R15 lists no framework: the export has no row to be compared with",
		"component-missing":  "iso: R17 implements the controls [A.1 A.3], R15 lists [A.1 A.2 A.3]",
		"component-native":   "cis: R17 has a control implementation of the framework, which maps no control R15 lists to a check (type native)",
		"component-none":     "iso: R15 lists 3 controls of the mapped framework and R17 has no control implementation of it",
		"component-stray":    "ghost: R17 has a control implementation of a framework that R15 does not list",
	} {
		t.Run("fault="+fault, func(t *testing.T) {
			a := &oscalAPI{fault: fault}
			srv := httptest.NewServer(a)
			defer srv.Close()
			cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}}}
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(oscalExportID, StateExpectedFail)}}, []Check{oscalExportCheck{}}, cc, true)
			if res := r.run.Checks[0]; (want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, want)
			}
			if fault == "" {
				const base = "/api/v1/sovereigns/dep/compliance"
				wantAsked := []string{base + "/frameworks?drafts=true"}
				for _, id := range []string{"iso", "cis", "draft"} {
					wantAsked = append(wantAsked, base+"/frameworks/"+id+"?drafts=true",
						base+"/export/oscal?document=assessment-results&framework="+id+"&drafts=true", base+"/frameworks/"+id+"?drafts=true")
				}
				wantAsked = append(wantAsked, base+"/export/oscal?document=component-definition&drafts=true")
				if strings.Join(a.asked, "\n") != strings.Join(wantAsked, "\n") {
					t.Errorf("asked %q, want %q", a.asked, wantAsked)
				}
			}
		})
	}
}

// A finding of each state of R15 against each state of R17: only pass with
// satisfied and fail with not-satisfied hold; a control not measured has none.
func TestOSCALFindingStates(t *testing.T) {
	for _, status := range []string{"pass", "fail", "not-measured"} {
		for _, state := range []string{"satisfied", "not-satisfied", ""} {
			n := 0
			if status != "not-measured" {
				n = 1
			}
			row := fwRow{ID: "f", Controls: fwCounts{}}
			switch status {
			case "pass":
				row.Controls.Pass = 1
			case "fail":
				row.Controls.Fail = 1
			default:
				row.Controls.NotMeasured = 1
			}
			row.Score, row.Coverage = fwScore(row.Controls)
			d := fwDetail{Framework: row, Controls: []fwControl{{ID: "C.1", Status: status}}}
			var doc oscalDocResults
			body := `{"assessment-results":{"import-ap":{"href":"/x/frameworks/f"},"results":[{"props":[` +
				`{"name":"framework","value":"f"},{"name":"controls-pass","value":"` + strconv.Itoa(row.Controls.Pass) + `"},` +
				`{"name":"controls-fail","value":"` + strconv.Itoa(row.Controls.Fail) + `"},{"name":"controls-not-measured","value":"` + strconv.Itoa(row.Controls.NotMeasured) + `"},` +
				`{"name":"controls-not-assessed","value":""},{"name":"score","value":"` + oscalCount(row.Score) + `"},{"name":"coverage","value":"` + oscalCount(row.Coverage) + `"}],"findings":[`
			if state != "" {
				body += `{"props":[{"name":"label","value":"C.1"}],"target":{"type":"objective-id","target-id":"c.1","status":{"state":"` + state + `","reason":"` + status + `"}}}`
			}
			body += `]}]}}`
			if err := json.Unmarshal([]byte(body), &doc); err != nil {
				t.Fatal(err)
			}
			err := compareOSCALResults("f", d, doc)
			holds := state == oscalStateOf(status)
			if (err == nil) != holds {
				t.Errorf("R15 %s, R17 %q: err %v, want held %v (findings wanted %d)", status, state, err, holds, n)
			}
		}
	}
}

package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G20, framework statuses and scores equal their recomputation
// (CMP-121). In the first region, the region the API runs in:
//
//  1. The model default of the region names one or more frameworks, and route
//     R15 asked for drafts (the session of the suite is a sovereign-admin's)
//     lists exactly those, in the model's order, each with its type and the
//     key notAssessed.
//  2. Every mapped framework: the detail of route R15 equals its recomputation
//     from route R2, read just before and just after it (a pair of reads of R2
//     that differ is read again, at most five times; a difference with a
//     stable R2 fails at once): each control of the model object, in its
//     order, with the counts of each check it names (fail is fail and warn),
//     its status (fail when a check has a fail or warn; pass when every check
//     has a pass, fail or warn and none fails; not-measured otherwise), the
//     counts of the controls, score floor(100 pass / (pass + fail)), coverage
//     floor(100 (pass + fail) / controls) and notAssessed, controlCount less
//     the controls; the row of the list equals the row of the detail. One or
//     more controls of the mapped frameworks pass or fail: a route that
//     measures nothing does not pass.
//  3. Every native framework: when the region serves the scanner's benchmark
//     reports, its report has results within 12 minutes (the platform's
//     scanner summarises every ten minutes) and the detail of route R15
//     equals the recomputation from the report object read just before and
//     just after it: a control under a prefix of the framework's notAssessed,
//     or with no count of failures, is not assessed; one with a count of 0
//     passes and one above fails; the controls in the order of the report,
//     their counts, score, coverage and notAssessed. When the region does not
//     serve the kind (the local provider pack installs no scanner), the detail
//     has no score, no coverage, no control, notAssessed 0 and a reason that
//     names the report: what it states is then the measured absence.
const frameworksID = "CMP-G20"

const (
	benchmarkGroup    = "aquasecurity.github.io"
	benchmarkResource = "clustercompliancereports." + benchmarkGroup
	benchmarkWait     = 12 * time.Minute
	benchmarkPoll     = 30 * time.Second
	frameworkReads    = 5
)

type frameworksCheck struct {
	kubectl kubectlFunc
	wait    time.Duration // the longest wait for a benchmark report's results
	poll    time.Duration // the interval of the reads of a report while it has none
}

func init() {
	RegisterCheck(frameworksCheck{kubectl: kube.Region.Run, wait: benchmarkWait, poll: benchmarkPoll})
}

func (frameworksCheck) ID() string { return frameworksID }

// modelFramework is one framework of the model object.
type modelFramework struct {
	id, typ, report string
	controlCount    int
	prefixes        []string
	controls        []modelControl
}

type modelControl struct {
	id     string
	checks []string
}

// fwCounts, fwRow, fwCheck and fwControl are the rows of route R15.
type fwCounts struct {
	Pass        int `json:"pass"`
	Fail        int `json:"fail"`
	NotMeasured int `json:"notMeasured"`
}

type fwRow struct {
	ID          string   `json:"id"`
	Type        string   `json:"type"`
	Draft       bool     `json:"draft"`
	Score       *int     `json:"score"`
	Coverage    *int     `json:"coverage"`
	Controls    fwCounts `json:"controls"`
	NotAssessed *int     `json:"notAssessed"`
	Reason      string   `json:"reason"`
}

type fwCheck struct {
	ID          string `json:"id"`
	Fail        int    `json:"fail"`
	Pass        int    `json:"pass"`
	NotMeasured int    `json:"notMeasured"`
}

type fwControl struct {
	ID     string    `json:"id"`
	Status string    `json:"status"`
	Checks []fwCheck `json:"checks"`
}

type fwDetail struct {
	Framework fwRow       `json:"framework"`
	Controls  []fwControl `json:"controls"`
}

// r2Counts is the counts of one row of route R2.
type r2Counts struct {
	Pass        int `json:"pass"`
	Fail        int `json:"fail"`
	Warn        int `json:"warn"`
	NotMeasured int `json:"notMeasured"`
}

func (c frameworksCheck) readModelFrameworks(ctx context.Context, r kube.Region) ([]modelFramework, error) {
	out, err := c.kubectl(r, ctx, nil, "get", modelResource, modelObject, "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("%s: %s %s: %w", r.ID, modelResource, modelObject, err)
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return nil, fmt.Errorf("%s: %s %s: %w", r.ID, modelResource, modelObject, err)
	}
	var list []modelFramework
	for _, f := range o.Objects("spec", "frameworks") {
		mf := modelFramework{id: f.Str("id"), typ: f.Str("type"), report: f.Str("nativeReport"), controlCount: f.Int("controlCount")}
		for _, p := range f.Objects("notAssessed") {
			mf.prefixes = append(mf.prefixes, p.Str("prefix"))
		}
		for _, ctl := range f.Objects("controls") {
			mc := modelControl{id: ctl.Str("id")}
			named, _ := ctl.Get("checks").([]any)
			for _, x := range named {
				s, _ := x.(string)
				mc.checks = append(mc.checks, s)
			}
			mf.controls = append(mf.controls, mc)
		}
		list = append(list, mf)
	}
	return list, nil
}

// score and coverage of a framework from the counts of its controls.
func fwScore(n fwCounts) (score, coverage *int) {
	if judged := n.Pass + n.Fail; judged > 0 {
		s := 100 * n.Pass / judged
		score = &s
	}
	if listed := n.Pass + n.Fail + n.NotMeasured; listed > 0 {
		cv := 100 * (n.Pass + n.Fail) / listed
		coverage = &cv
	}
	return score, coverage
}

// recomputeMapped is the detail of a mapped framework by the score rule, from
// the counts of route R2 by check id.
func recomputeMapped(f modelFramework, counts map[string]r2Counts) (fwRow, []fwControl, error) {
	notAssessed := f.controlCount - len(f.controls)
	row := fwRow{ID: f.id, Type: f.typ, NotAssessed: &notAssessed}
	controls := []fwControl{}
	for _, ctl := range f.controls {
		fc := fwControl{ID: ctl.id, Status: "pass", Checks: []fwCheck{}}
		failing, measured := false, true
		for _, id := range ctl.checks {
			n, ok := counts[id]
			if !ok {
				return row, nil, fmt.Errorf("the control %s of %s names the check %s, which route R2 does not list", ctl.id, f.id, id)
			}
			failing = failing || n.Fail+n.Warn > 0
			measured = measured && n.Pass+n.Fail+n.Warn > 0
			fc.Checks = append(fc.Checks, fwCheck{ID: id, Fail: n.Fail + n.Warn, Pass: n.Pass, NotMeasured: n.NotMeasured})
		}
		switch {
		case failing:
			fc.Status = "fail"
			row.Controls.Fail++
		case !measured:
			fc.Status = "not-measured"
			row.Controls.NotMeasured++
		default:
			row.Controls.Pass++
		}
		controls = append(controls, fc)
	}
	row.Score, row.Coverage = fwScore(row.Controls)
	return row, controls, nil
}

// recomputeNative is the detail of a native framework from its report object.
func recomputeNative(f modelFramework, report kube.Object) (fwRow, []fwControl) {
	notAssessed := 0
	row := fwRow{ID: f.id, Type: f.typ, NotAssessed: &notAssessed}
	controls := []fwControl{}
	for _, ctl := range report.Objects("status", "summaryReport", "controlCheck") {
		id := ctl.Str("id")
		failures, counted := ctl.Get("totalFail").(float64)
		under := false
		for _, p := range f.prefixes {
			under = under || strings.HasPrefix(id, p)
		}
		switch {
		case under || !counted:
			notAssessed++
		case failures == 0:
			row.Controls.Pass++
			controls = append(controls, fwControl{ID: id, Status: "pass", Checks: []fwCheck{}})
		default:
			row.Controls.Fail++
			controls = append(controls, fwControl{ID: id, Status: "fail", Checks: []fwCheck{}})
		}
	}
	row.NotAssessed = &notAssessed
	row.Score, row.Coverage = fwScore(row.Controls)
	return row, controls
}

func intText(p *int) string {
	if p == nil {
		return "null"
	}
	return fmt.Sprint(*p)
}

// sameFramework compares the detail of route R15 with the recomputation; the
// draft flag and the reason are the route's own.
func sameFramework(id string, got fwDetail, row fwRow, controls []fwControl) error {
	g := got.Framework
	switch {
	case g.NotAssessed == nil:
		return fmt.Errorf("%s: the detail has no notAssessed", id)
	case g.Type != row.Type || g.Controls != row.Controls || intText(g.Score) != intText(row.Score) ||
		intText(g.Coverage) != intText(row.Coverage) || *g.NotAssessed != *row.NotAssessed:
		return fmt.Errorf("%s: route R15 says type %s, controls %+v, score %s, coverage %s, notAssessed %d; the recomputation %s, %+v, %s, %s, %d",
			id, g.Type, g.Controls, intText(g.Score), intText(g.Coverage), *g.NotAssessed,
			row.Type, row.Controls, intText(row.Score), intText(row.Coverage), *row.NotAssessed)
	case got.Controls == nil:
		return fmt.Errorf("%s: the detail has no list controls", id)
	case !reflect.DeepEqual(got.Controls, controls):
		return fmt.Errorf("%s: route R15 lists the controls %+v; the recomputation %+v", id, got.Controls, controls)
	}
	return nil
}

func (c frameworksCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	region := cc.Regions[0]
	var model []modelFramework
	if !checkStep(rec, frameworksID, 1, "route R15 lists the frameworks of the model "+modelObject+" of region "+region.ID, func(ev Evidence) error {
		if model, err = c.readModelFrameworks(ctx, region); err != nil {
			return err
		}
		if len(model) == 0 {
			return fmt.Errorf("the model of %s names no framework", region.ID)
		}
		rows, err := c.list(ctx, cc, base)
		if err != nil {
			return err
		}
		var want, got []string
		for _, f := range model {
			want = append(want, f.id+" "+f.typ)
		}
		for _, r := range rows {
			got = append(got, r.ID+" "+r.Type)
			if r.NotAssessed == nil {
				return fmt.Errorf("the row of %s has no notAssessed", r.ID)
			}
		}
		ev["frameworks"] = got
		if !reflect.DeepEqual(got, want) {
			return fmt.Errorf("route R15 lists %v, the model %v", got, want)
		}
		return nil
	}) {
		return nil
	}
	checkStep(rec, frameworksID, 2, "every mapped framework equals its recomputation from route R2", func(ev Evidence) error {
		judged := 0
		for _, f := range model {
			if f.typ != "mapped" {
				continue
			}
			row, err := c.mapped(ctx, cc, base, f)
			if err != nil {
				return err
			}
			ev[f.id] = fmt.Sprintf("score %s, coverage %s, controls %+v, notAssessed %d", intText(row.Score), intText(row.Coverage), row.Controls, *row.NotAssessed)
			judged += row.Controls.Pass + row.Controls.Fail
		}
		if judged == 0 {
			return errors.New("nothing was measured: no control of a mapped framework passes or fails")
		}
		return nil
	})
	checkStep(rec, frameworksID, 3, "every native framework equals its recomputation from its benchmark report", func(ev Evidence) error {
		out, err := c.kubectl(region, ctx, nil, "api-resources", "--api-group="+benchmarkGroup, "-o", "name")
		if err != nil {
			return err
		}
		served := false
		for _, l := range strings.Fields(string(out)) {
			served = served || l == benchmarkResource
		}
		ev["benchmark_reports_served"] = served
		for _, f := range model {
			if f.typ != "native" {
				continue
			}
			var err error
			if served {
				err = c.native(ctx, cc, base, region, f, ev)
			} else {
				err = c.nativeAbsent(ctx, cc, base, f, ev)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	return nil
}

func (c frameworksCheck) list(ctx context.Context, cc *CheckContext, base string) ([]fwRow, error) {
	var body struct {
		Items []fwRow `json:"items"`
	}
	_, err := cc.API.Get(ctx, base+"/frameworks?drafts=true", &body)
	return body.Items, err
}

// detail reads the detail of one framework of route R15 and the framework's
// row of the list, read just before it.
func (c frameworksCheck) detail(ctx context.Context, cc *CheckContext, base, id string) (fwDetail, fwRow, error) {
	rows, err := c.list(ctx, cc, base)
	if err != nil {
		return fwDetail{}, fwRow{}, err
	}
	var row *fwRow
	for i := range rows {
		if rows[i].ID == id {
			row = &rows[i]
		}
	}
	if row == nil {
		return fwDetail{}, fwRow{}, fmt.Errorf("%s: route R15 no longer lists it", id)
	}
	var d fwDetail
	_, err = cc.API.Get(ctx, base+"/frameworks/"+url.PathEscape(id)+"?drafts=true", &d)
	return d, *row, err
}

func (c frameworksCheck) checkCounts(ctx context.Context, cc *CheckContext, base string) (map[string]r2Counts, error) {
	var body struct {
		Items []struct {
			ID     string   `json:"id"`
			Counts r2Counts `json:"counts"`
		} `json:"items"`
	}
	if _, err := cc.API.Get(ctx, base+"/checks", &body); err != nil {
		return nil, err
	}
	out := map[string]r2Counts{}
	for _, r := range body.Items {
		out[r.ID] = r.Counts
	}
	return out, nil
}

// mapped judges one mapped framework on a stable pair of reads of route R2.
func (c frameworksCheck) mapped(ctx context.Context, cc *CheckContext, base string, f modelFramework) (fwRow, error) {
	for n := 0; n < frameworkReads; n++ {
		before, err := c.checkCounts(ctx, cc, base)
		if err != nil {
			return fwRow{}, err
		}
		got, row, err := c.detail(ctx, cc, base, f.id)
		if err != nil {
			return fwRow{}, err
		}
		after, err := c.checkCounts(ctx, cc, base)
		if err != nil {
			return fwRow{}, err
		}
		if !reflect.DeepEqual(before, after) {
			continue // a finding changed between the reads: read again
		}
		want, controls, err := recomputeMapped(f, before)
		if err == nil {
			err = sameFramework(f.id, got, want, controls)
		}
		if err == nil && !reflect.DeepEqual(row, got.Framework) {
			err = fmt.Errorf("%s: the row of the list %+v is not the row of the detail %+v", f.id, row, got.Framework)
		}
		return want, err
	}
	return fwRow{}, fmt.Errorf("%s: route R2 changed between each of %d pairs of reads", f.id, frameworkReads)
}

// report reads the benchmark report of a native framework: nil while the
// region has none, or it has no results.
func (c frameworksCheck) report(ctx context.Context, r kube.Region, name string) (kube.Object, error) {
	out, err := c.kubectl(r, ctx, nil, "get", benchmarkResource, name, "--ignore-not-found", "-o", "json")
	if err != nil || strings.TrimSpace(string(out)) == "" {
		return nil, err
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return nil, fmt.Errorf("%s %s: %w", benchmarkResource, name, err)
	}
	if _, ok := o.Get("status", "summaryReport", "controlCheck").([]any); !ok {
		return nil, nil
	}
	return o, nil
}

// native judges one native framework of a region that serves the reports.
func (c frameworksCheck) native(ctx context.Context, cc *CheckContext, base string, r kube.Region, f modelFramework, ev Evidence) error {
	deadline := time.Now().Add(c.wait)
	for n := 0; n < frameworkReads; {
		before, err := c.report(ctx, r, f.report)
		if err != nil {
			return err
		}
		if before == nil {
			if time.Now().After(deadline) {
				return fmt.Errorf("%s: the benchmark report %s has no results after %s", f.id, f.report, c.wait)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(c.poll):
			}
			continue
		}
		n++
		got, row, err := c.detail(ctx, cc, base, f.id)
		if err != nil {
			return err
		}
		after, err := c.report(ctx, r, f.report)
		if err != nil {
			return err
		}
		if after == nil || before.Str("metadata", "resourceVersion") != after.Str("metadata", "resourceVersion") {
			continue // the scanner wrote the report between the reads: read again
		}
		want, controls := recomputeNative(f, before)
		ev[f.id] = fmt.Sprintf("report %s: score %s, coverage %s, controls %+v, notAssessed %d", f.report, intText(want.Score), intText(want.Coverage), want.Controls, *want.NotAssessed)
		if err := sameFramework(f.id, got, want, controls); err != nil {
			return err
		}
		if !reflect.DeepEqual(row, got.Framework) {
			return fmt.Errorf("%s: the row of the list %+v is not the row of the detail %+v", f.id, row, got.Framework)
		}
		return nil
	}
	return fmt.Errorf("%s: the report %s changed between each of %d pairs of reads", f.id, f.report, frameworkReads)
}

// nativeAbsent judges a native framework of a region that does not serve the
// scanner's reports: the route states that it has no result, and why.
func (c frameworksCheck) nativeAbsent(ctx context.Context, cc *CheckContext, base string, f modelFramework, ev Evidence) error {
	got, _, err := c.detail(ctx, cc, base, f.id)
	if err != nil {
		return err
	}
	g := got.Framework
	ev[f.id] = "no scanner in the region: " + g.Reason
	switch {
	case g.Score != nil || g.Coverage != nil || g.Controls != (fwCounts{}) || len(got.Controls) != 0:
		return fmt.Errorf("%s: the region serves no benchmark report, yet route R15 says score %s, coverage %s, controls %+v and lists %d", f.id,
			intText(g.Score), intText(g.Coverage), g.Controls, len(got.Controls))
	case g.NotAssessed == nil || *g.NotAssessed != 0:
		return fmt.Errorf("%s: the region serves no benchmark report, yet notAssessed is %s, want 0", f.id, intText(g.NotAssessed))
	case !strings.Contains(g.Reason, f.report):
		return fmt.Errorf("%s: the reason %q does not name the report %s", f.id, g.Reason, f.report)
	}
	return nil
}

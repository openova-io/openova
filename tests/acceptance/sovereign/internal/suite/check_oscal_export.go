package suite

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// Check CMP-G25, the export counts equal the framework route (CMP-125). Route
// R17 exports the assessment of one framework as an OSCAL assessment-results
// document: the props of its one result carry the counts, the score and the
// coverage of the framework's row of route R15, and it holds one finding per
// control that R15 judges, satisfied for a control that passes and
// not-satisfied for one that fails; a control that R15 does not measure has
// no finding. The component-definition of R17 holds one control
// implementation per mapped framework that lists controls, with one
// implemented requirement per control of the framework's detail in R15.
//
// The posture moves while the check reads it, so each framework is read from
// R15, then from R17, then from R15 again: when the two reads of R15 differ,
// the three reads are taken again, at most attempts times.
const oscalExportID = "CMP-G25"

// oscalExportAttempts is how many times the three reads of one framework are
// taken while the posture moves between the two reads of R15.
const oscalExportAttempts = 3

type oscalExportCheck struct {
	attempts int // 0: oscalExportAttempts
}

func init() { RegisterCheck(oscalExportCheck{}) }

func (oscalExportCheck) ID() string { return oscalExportID }

// oscalDocProp is one prop of an OSCAL object.
type oscalDocProp struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// oscalDocResults is what the check reads of an assessment-results document of R17.
type oscalDocResults struct {
	AssessmentResults *struct {
		ImportAP struct {
			Href string `json:"href"`
		} `json:"import-ap"`
		Results []struct {
			Props    []oscalDocProp `json:"props"`
			Findings []struct {
				Props  []oscalDocProp `json:"props"`
				Target struct {
					Type     string `json:"type"`
					TargetID string `json:"target-id"`
					Status   struct {
						State  string `json:"state"`
						Reason string `json:"reason"`
					} `json:"status"`
				} `json:"target"`
			} `json:"findings"`
		} `json:"results"`
	} `json:"assessment-results"`
}

// oscalDocComponent is what the check reads of the component-definition of R17.
type oscalDocComponent struct {
	ComponentDefinition *struct {
		Components []struct {
			Implementations []struct {
				Props        []oscalDocProp `json:"props"`
				Requirements []struct {
					Props []oscalDocProp `json:"props"`
				} `json:"implemented-requirements"`
			} `json:"control-implementations"`
		} `json:"components"`
	} `json:"component-definition"`
}

// oscalPropOf is the value of the one prop name of ps, and whether ps has it once.
func oscalPropOf(ps []oscalDocProp, name string) (string, bool) {
	value, n := "", 0
	for _, p := range ps {
		if p.Name == name {
			value, n = p.Value, n+1
		}
	}
	return value, n == 1
}

// oscalCount is a count of R15 as R17 writes it: the number, "" for none.
func oscalCount(p *int) string {
	if p == nil {
		return ""
	}
	return strconv.Itoa(*p)
}

// oscalStateOf is the state of the finding of a control of the status s of R15;
// "" when R15 judges no finding for it.
func oscalStateOf(s string) string {
	switch s {
	case "pass":
		return "satisfied"
	case "fail":
		return "not-satisfied"
	}
	return ""
}

// compareOSCALResults is nil when the assessment-results doc of the framework id
// holds the counts of the detail d of R15 and one finding per control d judges,
// in its state; otherwise it names each difference.
func compareOSCALResults(id string, d fwDetail, doc oscalDocResults) error {
	ar := doc.AssessmentResults
	if ar == nil {
		return fmt.Errorf("%s: R17 answers no assessment-results document", id)
	}
	if len(ar.Results) != 1 {
		return fmt.Errorf("%s: R17 holds %d results, want the one assessment of the framework", id, len(ar.Results))
	}
	var errs []error
	if !strings.HasSuffix(ar.ImportAP.Href, "/frameworks/"+url.PathEscape(id)) {
		errs = append(errs, fmt.Errorf("%s: R17 points its import-ap at %q, not at the framework route of %s", id, ar.ImportAP.Href, id))
	}
	r := ar.Results[0]
	row := d.Framework
	for _, w := range []struct{ name, want string }{
		{"framework", id},
		{"controls-pass", strconv.Itoa(row.Controls.Pass)},
		{"controls-fail", strconv.Itoa(row.Controls.Fail)},
		{"controls-not-measured", strconv.Itoa(row.Controls.NotMeasured)},
		{"controls-not-assessed", oscalCount(row.NotAssessed)},
		{"score", oscalCount(row.Score)},
		{"coverage", oscalCount(row.Coverage)},
	} {
		got, ok := oscalPropOf(r.Props, w.name)
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("%s: the result of R17 has no single prop %s, want %q", id, w.name, w.want))
		case got != w.want:
			errs = append(errs, fmt.Errorf("%s: R17 gives %s %q, R15 %q", id, w.name, got, w.want))
		}
	}
	status := map[string]string{}
	for _, c := range d.Controls {
		status[c.ID] = c.Status
	}
	seen := map[string]bool{}
	satisfied, notSatisfied := 0, 0
	for _, f := range r.Findings {
		cid, ok := oscalPropOf(f.Props, "label")
		st, listed := status[cid]
		want := oscalStateOf(st)
		switch got := f.Target.Status.State; {
		case !ok:
			errs = append(errs, fmt.Errorf("%s: a finding of R17 for %q names no control by a single label prop", id, f.Target.TargetID))
		case seen[cid]:
			errs = append(errs, fmt.Errorf("%s: R17 has two findings for the control %s", id, cid))
		case !listed:
			errs = append(errs, fmt.Errorf("%s: R17 has a finding for the control %s, which R15 does not list", id, cid))
		case want == "":
			errs = append(errs, fmt.Errorf("%s: R17 has a finding for the control %s, which R15 judges %s: it has none", id, cid, st))
		case got != want || f.Target.Status.Reason != st:
			errs = append(errs, fmt.Errorf("%s: R17 gives the control %s the state %s (%s), R15 judges it %s (want %s)", id, cid, got, f.Target.Status.Reason, st, want))
		case got == "satisfied":
			satisfied++
		default:
			notSatisfied++
		}
		seen[cid] = ok
	}
	for _, c := range d.Controls {
		if oscalStateOf(c.Status) != "" && !seen[c.ID] {
			errs = append(errs, fmt.Errorf("%s: R15 judges the control %s %s and R17 has no finding for it", id, c.ID, c.Status))
		}
	}
	if len(errs) == 0 && (satisfied != row.Controls.Pass || notSatisfied != row.Controls.Fail) {
		errs = append(errs, fmt.Errorf("%s: R17 has %d satisfied and %d not-satisfied findings, the row of R15 counts %d pass and %d fail", id, satisfied, notSatisfied, row.Controls.Pass, row.Controls.Fail))
	}
	return errors.Join(errs...)
}

// compareOSCALComponent is nil when the component-definition doc holds one
// control implementation per mapped framework of details that lists controls,
// with one implemented requirement per control, and none for another framework.
func compareOSCALComponent(details map[string]fwDetail, doc oscalDocComponent) error {
	cd := doc.ComponentDefinition
	if cd == nil || len(cd.Components) != 1 {
		return errors.New("R17 answers no component-definition with one component, the compliance plane of the Sovereign")
	}
	got := map[string][]string{}
	var errs []error
	for _, ci := range cd.Components[0].Implementations {
		fid, ok := oscalPropOf(ci.Props, "framework")
		if !ok {
			errs = append(errs, errors.New("a control implementation of R17 names no framework by a single framework prop"))
			continue
		}
		if _, twice := got[fid]; twice {
			errs = append(errs, fmt.Errorf("%s: R17 has two control implementations of the framework", fid))
		}
		controls := []string{}
		for _, r := range ci.Requirements {
			cid, _ := oscalPropOf(r.Props, "label")
			controls = append(controls, cid)
		}
		sort.Strings(controls)
		got[fid] = controls
	}
	ids := make([]string, 0, len(details))
	for id := range details {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		d := details[id]
		want := []string{}
		if d.Framework.Type != "native" {
			for _, c := range d.Controls {
				want = append(want, c.ID)
			}
		}
		sort.Strings(want)
		controls, ok := got[id]
		delete(got, id)
		switch {
		case len(want) == 0 && ok:
			errs = append(errs, fmt.Errorf("%s: R17 has a control implementation of the framework, which maps no control R15 lists to a check (type %s)", id, d.Framework.Type))
		case len(want) > 0 && !ok:
			errs = append(errs, fmt.Errorf("%s: R15 lists %d controls of the mapped framework and R17 has no control implementation of it", id, len(want)))
		case ok && !reflect.DeepEqual(controls, want):
			errs = append(errs, fmt.Errorf("%s: R17 implements the controls %v, R15 lists %v", id, controls, want))
		}
	}
	for fid := range got {
		errs = append(errs, fmt.Errorf("%s: R17 has a control implementation of a framework that R15 does not list", fid))
	}
	return errors.Join(errs...)
}

// exportOf reads the detail of the framework id from R15, its assessment-results
// from R17 and the detail again, until the two details are the same.
func (c oscalExportCheck) exportOf(ctx context.Context, cc *CheckContext, base, id string) (fwDetail, oscalDocResults, error) {
	attempts := c.attempts
	if attempts <= 0 {
		attempts = oscalExportAttempts
	}
	detail := base + "/frameworks/" + url.PathEscape(id) + "?drafts=true"
	export := base + "/export/oscal?document=assessment-results&framework=" + url.QueryEscape(id) + "&drafts=true"
	for range attempts {
		var before, after fwDetail
		var doc oscalDocResults
		if _, err := cc.API.Get(ctx, detail, &before); err != nil {
			return fwDetail{}, doc, err
		}
		if _, err := cc.API.Get(ctx, export, &doc); err != nil {
			return fwDetail{}, doc, err
		}
		if _, err := cc.API.Get(ctx, detail, &after); err != nil {
			return fwDetail{}, doc, err
		}
		if reflect.DeepEqual(before, after) {
			return before, doc, nil
		}
	}
	return fwDetail{}, oscalDocResults{}, fmt.Errorf("%s: the posture of the framework moved between the two reads of R15 in each of %d attempts; the export cannot be compared with a row that does not hold still", id, attempts)
}

func (c oscalExportCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	var rows []fwRow
	ok := checkStep(rec, oscalExportID, 1, "GET /compliance/frameworks?drafts=true lists the frameworks of the model", func(ev Evidence) error {
		var body struct {
			Items []fwRow `json:"items"`
		}
		if _, err := cc.API.Get(ctx, base+"/frameworks?drafts=true", &body); err != nil {
			return err
		}
		rows = body.Items
		ev["frameworks"] = len(rows)
		if len(rows) == 0 {
			return errors.New("R15 lists no framework: the export has no row to be compared with")
		}
		return nil
	})
	details := map[string]fwDetail{}
	ok = ok && checkStep(rec, oscalExportID, 2, "for each framework, GET /compliance/export/oscal?document=assessment-results&framework=<id>&drafts=true holds the counts, the score and the coverage of the framework's row of R15 and one finding per control R15 judges pass or fail, in its state", func(ev Evidence) error {
		var errs []error
		findings := 0
		for _, row := range rows {
			d, doc, err := c.exportOf(ctx, cc, base, row.ID)
			if err == nil {
				err = compareOSCALResults(row.ID, d, doc)
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
			details[row.ID] = d
			findings += d.Framework.Controls.Pass + d.Framework.Controls.Fail
		}
		ev["compared"], ev["findings"] = len(details), findings
		return errors.Join(errs...)
	})
	if ok {
		checkStep(rec, oscalExportID, 3, "GET /compliance/export/oscal?document=component-definition&drafts=true holds one implemented requirement per control that R15 lists of each mapped framework", func(ev Evidence) error {
			var doc oscalDocComponent
			if _, err := cc.API.Get(ctx, base+"/export/oscal?document=component-definition&drafts=true", &doc); err != nil {
				return err
			}
			return compareOSCALComponent(details, doc)
		})
	}
	return nil
}

package compliance

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// The types and states of a framework of the model (CMP-121).
const (
	FrameworkMapped   = "mapped"   // its controls name the checks of the model that measure them
	FrameworkNative   = "native"   // its controls are those of one benchmark report of the scanner
	FrameworkDraft    = "draft"    // shown only to a sovereign-admin who asks for drafts
	FrameworkReviewed = "reviewed" // signed by a named reviewer
)

// Framework is one item of spec.frameworks of the model.
type Framework struct {
	ID, Title    string
	Type         string             // FrameworkMapped or FrameworkNative
	Status       string             // FrameworkDraft or FrameworkReviewed
	NativeReport string             // native: metadata.name of the scanner's benchmark report
	NotAssessed  []string           // native: the prefixes of the control ids the platform does not assess
	ControlCount int                // mapped: the controls of the publisher's edition
	Controls     []FrameworkControl // mapped: the controls the platform assesses
}

// FrameworkControl is one control of a mapped framework and the checks of the
// model that measure it.
type FrameworkControl struct {
	ID, Title string
	Checks    []string
}

// NativeReport is one benchmark report of the scanner as route R15 reads it.
// Measured is false while the report has no summary of its controls: its
// controls are then not known.
type NativeReport struct {
	Name     string
	Measured bool
	Controls []NativeControl
}

// NativeControl is one control of a benchmark report: Result is pass or fail
// when the scanner counted its failures, and not-measured when the scanner
// has no automated check of it.
type NativeControl struct {
	ID, Title string
	Result    Result
}

type rawFramework struct {
	ID           *string               `json:"id"`
	Title        *string               `json:"title"`
	Type         *string               `json:"type"`
	Status       *string               `json:"status"`
	NativeReport *string               `json:"nativeReport"`
	ControlCount *int                  `json:"controlCount"`
	NotAssessed  []rawNotAssessed      `json:"notAssessed"`
	Controls     []rawFrameworkControl `json:"controls"`
}

type rawNotAssessed struct {
	Prefix *string `json:"prefix"`
}

type rawFrameworkControl struct {
	ID     *string  `json:"id"`
	Title  *string  `json:"title"`
	Checks []string `json:"checks"`
}

// loadFrameworks reads spec.frameworks. A model of a policy chart older than
// CMP-121 has none; its definition of the kind prunes the field. Every check a
// control names must be a check of the model.
func loadFrameworks(raw *rawModel, m *Model) error {
	checks := map[string]bool{}
	for _, c := range m.Checks {
		checks[c.ID] = true
	}
	seen := map[string]bool{}
	for i, rf := range raw.Frameworks {
		path := fmt.Sprintf("frameworks[%d]", i)
		var f Framework
		var err error
		if f.ID, err = requiredString(path+".id", rf.ID); err != nil {
			return err
		}
		if !idRE.MatchString(f.ID) {
			return fmt.Errorf("%s.id: %q is not a lower-case identifier", path, f.ID)
		}
		if seen[f.ID] {
			return fmt.Errorf("%s.id: %q is not unique", path, f.ID)
		}
		seen[f.ID] = true
		if f.Title, err = requiredString(path+".title", rf.Title); err != nil {
			return err
		}
		if f.Type, err = requiredString(path+".type", rf.Type); err != nil {
			return err
		}
		if f.Status, err = requiredString(path+".status", rf.Status); err != nil {
			return err
		}
		if f.Status != FrameworkDraft && f.Status != FrameworkReviewed {
			return fmt.Errorf("%s.status: %q is not draft or reviewed", path, f.Status)
		}
		switch f.Type {
		case FrameworkNative:
			err = loadNative(path, rf, &f)
		case FrameworkMapped:
			err = loadMapped(path, rf, &f, checks)
		default:
			err = fmt.Errorf("%s.type: %q is not mapped or native", path, f.Type)
		}
		if err != nil {
			return err
		}
		m.Frameworks = append(m.Frameworks, f)
	}
	return nil
}

func loadNative(path string, rf rawFramework, f *Framework) error {
	var err error
	if f.NativeReport, err = requiredString(path+".nativeReport", rf.NativeReport); err != nil {
		return err
	}
	if len(rf.Controls) > 0 || rf.ControlCount != nil {
		return fmt.Errorf("%s: a native framework has no controls and no controlCount: its controls are those of its report", path)
	}
	for j, na := range rf.NotAssessed {
		prefix, err := requiredString(fmt.Sprintf("%s.notAssessed[%d].prefix", path, j), na.Prefix)
		if err != nil {
			return err
		}
		f.NotAssessed = append(f.NotAssessed, prefix)
	}
	return nil
}

// loadMapped reads a mapped framework. Its list of controls may be empty: the
// render leaves out a control whose checks the model leaves out.
func loadMapped(path string, rf rawFramework, f *Framework, checks map[string]bool) error {
	if rf.NativeReport != nil && *rf.NativeReport != "" || len(rf.NotAssessed) > 0 {
		return fmt.Errorf("%s: a mapped framework has no nativeReport and no notAssessed", path)
	}
	var err error
	if f.ControlCount, err = requiredInt(path+".controlCount", rf.ControlCount, max(1, len(rf.Controls)), 5000); err != nil {
		return err
	}
	ids := map[string]bool{}
	for j, rc := range rf.Controls {
		cpath := fmt.Sprintf("%s.controls[%d]", path, j)
		var c FrameworkControl
		if c.ID, err = requiredString(cpath+".id", rc.ID); err != nil {
			return err
		}
		if ids[c.ID] {
			return fmt.Errorf("%s.id: %q is not unique in the framework", cpath, c.ID)
		}
		ids[c.ID] = true
		if c.Title, err = requiredString(cpath+".title", rc.Title); err != nil {
			return err
		}
		if len(rc.Checks) == 0 {
			return fmt.Errorf("%s.checks: required", cpath)
		}
		for _, id := range rc.Checks {
			if !checks[id] {
				return fmt.Errorf("%s.checks: %q is not a check of the model", cpath, id)
			}
		}
		c.Checks = append([]string(nil), rc.Checks...)
		f.Controls = append(f.Controls, c)
	}
	return nil
}

// assesses reports whether the platform assesses the control id of a native
// framework: no prefix of NotAssessed starts it.
func (f Framework) assesses(id string) bool {
	for _, p := range f.NotAssessed {
		if strings.HasPrefix(id, p) {
			return false
		}
	}
	return true
}

// frameworkCounts counts the controls of a framework by status.
type frameworkCounts struct {
	Pass        int `json:"pass"`
	Fail        int `json:"fail"`
	NotMeasured int `json:"notMeasured"`
}

func (c *frameworkCounts) add(r Result) {
	switch r {
	case Pass:
		c.Pass++
	case Fail:
		c.Fail++
	default:
		c.NotMeasured++
	}
}

// frameworkRow is one framework of route R15. Score is floor(100 pass /
// (pass + fail)) over its controls, null when both are 0; Coverage is
// floor(100 (pass + fail) / controls listed), null when none is listed.
// NotAssessed is the number of controls of the framework the platform does
// not assess: for a mapped framework the controls of the edition it does not
// list, for a native one the controls of the report under a prefix of
// notAssessed or with no automated check. Reason says why a native framework
// has no result.
type frameworkRow struct {
	ID          string          `json:"id"`
	Title       string          `json:"title"`
	Type        string          `json:"type"`
	Draft       bool            `json:"draft"`
	Score       *int            `json:"score"`
	Coverage    *int            `json:"coverage"`
	Controls    frameworkCounts `json:"controls"`
	NotAssessed int             `json:"notAssessed"`
	Reason      string          `json:"reason,omitempty"`
}

// frameworkCheckRow is one check of a control of a mapped framework, counted
// over the subjects of the scope as route R2 counts it: fail is its fail and
// warn results.
type frameworkCheckRow struct {
	ID          string `json:"id"`
	Fail        int    `json:"fail"`
	Pass        int    `json:"pass"`
	NotMeasured int    `json:"notMeasured"`
}

// frameworkControlRow is one control of route R15 for one framework. A
// control of a native framework has no check of the model.
type frameworkControlRow struct {
	ID     string              `json:"id"`
	Title  string              `json:"title"`
	Status Result              `json:"status"`
	Checks []frameworkCheckRow `json:"checks"`
}

// errBenchmarksNotWired is the reason of a native framework while the API has
// no reader of the scanner's benchmark reports.
var errBenchmarksNotWired = errors.New("the API has no reader of them")

// BenchmarksFrom sets the reader of the scanner's benchmark reports that the
// native frameworks of route R15 read: the benchmark reader of package
// adapters (CMP-092) in the API. Without one a native framework has no result.
func (rm *ReadModel) BenchmarksFrom(list func(cluster string) ([]NativeReport, error)) *ReadModel {
	rm.benchmarks = list
	return rm
}

// Benchmarks lists the scanner's benchmark reports of the cluster, or the
// error of the reader; errBenchmarksNotWired when the read model has none.
func (rm *ReadModel) Benchmarks(cluster string) ([]NativeReport, error) {
	if rm.benchmarks == nil {
		return nil, errBenchmarksNotWired
	}
	return rm.benchmarks(cluster)
}

// frameworkInput is what the frameworks of one request are judged on: the
// rows of route R2 of the scope and, at the scope of the Sovereign, the
// scanner's benchmark reports of the cluster.
type frameworkInput struct {
	checks  []checkRow
	reports []NativeReport
	err     error
}

func (sc scoped) frameworkInput(t Target, sovereign bool) frameworkInput {
	in := frameworkInput{checks: sc.checkRows("", nil)}
	if sovereign {
		in.reports, in.err = t.Model.Benchmarks(sc.cluster)
	}
	return in
}

// judge applies the framework score rule (CMP-121). A control of a mapped
// framework fails when a check it names has one or more fail or warn results
// in the scope; passes when every check it names has one or more pass, fail
// or warn results and none fails; is not-measured otherwise. A control of a
// native framework has the result of its report.
func (in frameworkInput) judge(f Framework) (frameworkRow, []frameworkControlRow) {
	row := frameworkRow{ID: f.ID, Title: f.Title, Type: f.Type, Draft: f.Status == FrameworkDraft}
	controls := []frameworkControlRow{}
	if f.Type == FrameworkNative {
		controls = in.native(f, &row)
	} else {
		row.NotAssessed = f.ControlCount - len(f.Controls)
		byID := map[string]Counts{}
		for _, r := range in.checks {
			byID[r.ID] = Counts(r.Counts)
		}
		for _, c := range f.Controls {
			cr := frameworkControlRow{ID: c.ID, Title: c.Title, Status: Pass, Checks: []frameworkCheckRow{}}
			failing, measured := false, true
			for _, id := range c.Checks {
				n := byID[id]
				failing = failing || n.Fail+n.Warn > 0
				measured = measured && n.Pass+n.Fail+n.Warn > 0
				cr.Checks = append(cr.Checks, frameworkCheckRow{ID: id, Fail: n.Fail + n.Warn, Pass: n.Pass, NotMeasured: n.NotMeasured})
			}
			if failing {
				cr.Status = Fail
			} else if !measured {
				cr.Status = NotMeasured
			}
			row.Controls.add(cr.Status)
			controls = append(controls, cr)
		}
	}
	if judged := row.Controls.Pass + row.Controls.Fail; judged > 0 {
		score := 100 * row.Controls.Pass / judged
		row.Score = &score
	}
	if listed := row.Controls.Pass + row.Controls.Fail + row.Controls.NotMeasured; listed > 0 {
		coverage := 100 * (row.Controls.Pass + row.Controls.Fail) / listed
		row.Coverage = &coverage
	}
	return row, controls
}

// native lists the assessed controls of the report of a native framework and
// counts the others in row.NotAssessed; with no result it sets row.Reason.
func (in frameworkInput) native(f Framework, row *frameworkRow) []frameworkControlRow {
	controls := []frameworkControlRow{}
	var report *NativeReport
	for i := range in.reports {
		if in.reports[i].Name == f.NativeReport {
			report = &in.reports[i]
		}
	}
	switch {
	case in.err != nil:
		row.Reason = "The benchmark report " + f.NativeReport + " cannot be read: " + in.err.Error()
	case report == nil:
		row.Reason = "The scanner has written no benchmark report " + f.NativeReport + " in this cluster"
	case !report.Measured:
		row.Reason = "The benchmark report " + f.NativeReport + " has no results yet"
	default:
		for _, c := range report.Controls {
			if !f.assesses(c.ID) || c.Result != Pass && c.Result != Fail {
				row.NotAssessed++
				continue
			}
			row.Controls.add(c.Result)
			controls = append(controls, frameworkControlRow{ID: c.ID, Title: c.Title, Status: c.Result, Checks: []frameworkCheckRow{}})
		}
	}
	return controls
}

// sovereignAdmin reports whether the session of the request is a
// sovereign-admin's: tier admin or owner, or the realm role catalyst-admin
// or catalyst-owner (the rule of decisions.Approver and of the policy-mode
// gate), and one that no Organization confines. A viewer is not one.
func sovereignAdmin(r *http.Request) bool {
	c := auth.ClaimsFromContext(r.Context())
	if c == nil || auth.ClaimsAreOrgScoped(c) || auth.OrgConfined(r.Context()) {
		return false
	}
	tier := strings.ToLower(strings.TrimSpace(c.Tier))
	return tier == "admin" || tier == "owner" || c.HasRealmRole("catalyst-admin") || c.HasRealmRole("catalyst-owner")
}

// draftsOf reads ?drafts=true|false. Drafts are returned only to a
// sovereign-admin: any other session that asks for them answers 403.
func draftsOf(w http.ResponseWriter, r *http.Request) (bool, bool) {
	switch r.URL.Query().Get("drafts") {
	case "", "false":
		return false, true
	case "true":
		if sovereignAdmin(r) {
			return true, true
		}
		fail(w, http.StatusForbidden, "forbidden", "drafts", "draft frameworks are shown to a sovereign-admin only")
	default:
		answer(w, badParameter{"drafts", "true or false"})
	}
	return false, false
}

// shown reports whether route R15 returns the framework: a draft only when
// drafts were asked for, a native framework only at the scope of the
// Sovereign (its report is the cluster's).
func shown(f Framework, drafts, sovereign bool) bool {
	return (f.Status != FrameworkDraft || drafts) && (f.Type != FrameworkNative || sovereign)
}

// R15 GET /frameworks?drafts=true: every framework of the model the request
// may see, in model order, each with its score, coverage, control counts and
// the number of its controls the platform does not assess.
func (d Deps) frameworks(w http.ResponseWriter, r *http.Request) {
	t, q, sc, ok := d.read(w, r)
	if !ok {
		return
	}
	drafts, ok := draftsOf(w, r)
	if !ok {
		return
	}
	sovereign := q.scope == ScopeSovereign
	in := sc.frameworkInput(t, sovereign)
	items := []frameworkRow{}
	for _, f := range sc.model.Frameworks {
		if shown(f, drafts, sovereign) {
			row, _ := in.judge(f)
			items = append(items, row)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// R15 GET /frameworks/{fid}?drafts=true: one framework as in the list, and
// its controls with their status and, for a mapped framework, the checks of
// each counted over the scope. A draft without drafts=true is not found; a
// native framework is judged at the scope of the Sovereign only.
func (d Deps) framework(w http.ResponseWriter, r *http.Request) {
	t, q, sc, ok := d.read(w, r)
	if !ok {
		return
	}
	drafts, ok := draftsOf(w, r)
	if !ok {
		return
	}
	fid := chi.URLParam(r, "fid")
	sovereign := q.scope == ScopeSovereign
	for _, f := range sc.model.Frameworks {
		if f.ID != fid || f.Status == FrameworkDraft && !drafts {
			continue
		}
		if !shown(f, drafts, sovereign) {
			answer(w, badParameter{"scope", "the native framework " + fid + " is judged at the scope sovereign only"})
			return
		}
		row, controls := sc.frameworkInput(t, sovereign).judge(f)
		writeJSON(w, http.StatusOK, map[string]any{"framework": row, "controls": controls})
		return
	}
	fail(w, http.StatusNotFound, "framework-not-found", "", "no framework of the model that the request may see has the id "+fid)
}

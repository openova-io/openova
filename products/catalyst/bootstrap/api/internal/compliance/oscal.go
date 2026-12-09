package compliance

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// The OSCAL export, route R17 (CMP-125): GET /export/oscal?document=... writes
// one OSCAL 1.1.2 JSON document, validated in the tests against the schemas
// of NIST's release pinned in scripts/oscal. Two documents:
//
//   - component-definition: the mapping of the model, every mapped framework
//     the request may see (or the one of ?framework=) as a control
//     implementation whose implemented requirements are its controls and the
//     checks that measure each;
//   - assessment-results of ?framework=: the framework judged as route R15
//     judges it over the scope, one finding per control with a result
//     (satisfied for pass, not-satisfied for fail) and the not-measured ones
//     in the remarks; with ?date= the framework as the posture snapshot of that
//     day holds it, its counts only (route R16's snapshot holds no control).
//
// The document is deterministic: its UUIDs are version-5 UUIDs of what it
// describes and of its instant, its keys in a fixed order, so that two
// exports of the same state at the same instant are the same bytes.

const (
	oscalVersion = "1.1.2"
	oscalNS      = "https://openova.io/ns/oscal/catalyst"
	oscalTime    = "2006-01-02T15:04:05Z"
	docComponent = "component-definition"
	docResults   = "assessment-results"
)

// oscalSpace is the namespace of the UUIDs of the export.
var oscalSpace = uuid.MustParse("6f1b0c1e-9c1d-5a7e-8f3a-0d2c4b6a8e10")

// oscalUUID is the version-5 UUID of the parts.
func oscalUUID(parts ...string) string {
	return uuid.NewSHA1(oscalSpace, []byte(strings.Join(parts, "\x00"))).String()
}

// oscalToken is id as an OSCAL token: a letter or _ first, then letters,
// digits, '.', '-' and '_'; any other rune is '_'. The id itself goes in a
// prop label.
func oscalToken(id string) string {
	var b strings.Builder
	for i, c := range id {
		if i == 0 && !unicode.IsLetter(c) && c != '_' {
			b.WriteByte('_')
		}
		if unicode.IsLetter(c) || unicode.IsDigit(c) || strings.ContainsRune(".-_", c) {
			b.WriteRune(c)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "_"
	}
	return b.String()
}

// oscalValue is s on one line with no leading or trailing space: an OSCAL string.
func oscalValue(s string) string { return strings.Join(strings.Fields(s), " ") }

type oscalProp struct {
	Name  string `json:"name"`
	NS    string `json:"ns"`
	Value string `json:"value"`
}

// props is the props of name, value pairs, without the pairs whose value is empty.
func props(pairs ...string) []oscalProp {
	var out []oscalProp
	for i := 0; i+1 < len(pairs); i += 2 {
		if v := oscalValue(pairs[i+1]); v != "" {
			out = append(out, oscalProp{Name: pairs[i], NS: oscalNS, Value: v})
		}
	}
	return out
}

type oscalMetadata struct {
	Title        string      `json:"title"`
	LastModified string      `json:"last-modified"`
	Version      string      `json:"version"`
	OSCALVersion string      `json:"oscal-version"`
	Props        []oscalProp `json:"props,omitempty"`
}

type oscalComponentDefinition struct {
	UUID       string           `json:"uuid"`
	Metadata   oscalMetadata    `json:"metadata"`
	Components []oscalComponent `json:"components"`
}

type oscalComponent struct {
	UUID            string                       `json:"uuid"`
	Type            string                       `json:"type"`
	Title           string                       `json:"title"`
	Description     string                       `json:"description"`
	Props           []oscalProp                  `json:"props,omitempty"`
	Implementations []oscalControlImplementation `json:"control-implementations,omitempty"`
	Remarks         string                       `json:"remarks,omitempty"`
}

type oscalControlImplementation struct {
	UUID         string                        `json:"uuid"`
	Source       string                        `json:"source"`
	Description  string                        `json:"description"`
	Props        []oscalProp                   `json:"props,omitempty"`
	Requirements []oscalImplementedRequirement `json:"implemented-requirements"`
}

type oscalImplementedRequirement struct {
	UUID        string      `json:"uuid"`
	ControlID   string      `json:"control-id"`
	Description string      `json:"description"`
	Props       []oscalProp `json:"props,omitempty"`
}

type oscalAssessmentResults struct {
	UUID       string           `json:"uuid"`
	Metadata   oscalMetadata    `json:"metadata"`
	ImportAP   oscalImportAP    `json:"import-ap"`
	Results    []oscalResult    `json:"results"`
	BackMatter *oscalBackMatter `json:"back-matter,omitempty"`
}

type oscalImportAP struct {
	Href    string `json:"href"`
	Remarks string `json:"remarks,omitempty"`
}

type oscalResult struct {
	UUID         string                `json:"uuid"`
	Title        string                `json:"title"`
	Description  string                `json:"description"`
	Start        string                `json:"start"`
	End          string                `json:"end"`
	Props        []oscalProp           `json:"props,omitempty"`
	Reviewed     oscalReviewedControls `json:"reviewed-controls"`
	Observations []oscalObservation    `json:"observations,omitempty"`
	Findings     []oscalFinding        `json:"findings,omitempty"`
	Remarks      string                `json:"remarks,omitempty"`
}

type oscalReviewedControls struct {
	Selections []oscalControlSelection `json:"control-selections"`
}

type oscalControlSelection struct {
	Description string               `json:"description,omitempty"`
	IncludeAll  *struct{}            `json:"include-all,omitempty"`
	Include     []oscalSelectControl `json:"include-controls,omitempty"`
}

type oscalSelectControl struct {
	ControlID string `json:"control-id"`
}

type oscalObservation struct {
	UUID        string      `json:"uuid"`
	Title       string      `json:"title"`
	Description string      `json:"description"`
	Props       []oscalProp `json:"props,omitempty"`
	Methods     []string    `json:"methods"`
	Collected   string      `json:"collected"`
}

type oscalFinding struct {
	UUID        string                    `json:"uuid"`
	Title       string                    `json:"title"`
	Description string                    `json:"description"`
	Props       []oscalProp               `json:"props,omitempty"`
	Target      oscalFindingTarget        `json:"target"`
	Related     []oscalRelatedObservation `json:"related-observations,omitempty"`
}

type oscalFindingTarget struct {
	Type     string      `json:"type"`
	TargetID string      `json:"target-id"`
	Props    []oscalProp `json:"props,omitempty"`
	Status   oscalStatus `json:"status"`
}

type oscalStatus struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
}

type oscalRelatedObservation struct {
	ObservationUUID string `json:"observation-uuid"`
}

type oscalBackMatter struct {
	Resources []oscalResource `json:"resources"`
}

type oscalResource struct {
	UUID        string       `json:"uuid"`
	Title       string       `json:"title"`
	Description string       `json:"description"`
	Props       []oscalProp  `json:"props,omitempty"`
	Rlinks      []oscalRlink `json:"rlinks"`
	Remarks     string       `json:"remarks,omitempty"`
}

type oscalRlink struct {
	Href      string `json:"href"`
	MediaType string `json:"media-type"`
}

// errFrameworkNotFound answers 404 framework-not-found.
var errFrameworkNotFound = errors.New("framework not found")

// oscalFramework is the framework fid of m as route R15 finds it: a draft only
// with drafts; a native one at the scope of the Sovereign only (400 scope).
func oscalFramework(m *Model, fid string, drafts, sovereign bool) (Framework, error) {
	for _, f := range m.Frameworks {
		if f.ID != fid || f.Status == FrameworkDraft && !drafts {
			continue
		}
		if !shown(f, drafts, sovereign) {
			return f, badParameter{"scope", "the native framework " + fid + " is judged at the scope sovereign only"}
		}
		return f, nil
	}
	return Framework{}, errFrameworkNotFound
}

// oscalExport is one request of route R17.
type oscalExport struct {
	t      Target
	q      query
	fqdn   string
	base   string // the path of the compliance routes of the request
	now    time.Time
	drafts bool
	fid    string
}

func (x oscalExport) metadata(title, version string, at time.Time) oscalMetadata {
	if version == "" {
		version = "unversioned"
	}
	return oscalMetadata{Title: title, LastModified: at.Format(oscalTime), Version: version, OSCALVersion: oscalVersion,
		Props: props("sovereign", x.fqdn, "cluster", x.t.Cluster, "scope", x.q.scope, "scope-id", x.q.id)}
}

// frameworkHref is the route R15 of the framework fid.
func (x oscalExport) frameworkHref(fid string) string {
	return x.base + "/frameworks/" + url.PathEscape(fid)
}

// R17 GET /export/oscal?document=component-definition|assessment-results
// &framework=&date=&drafts=: the OSCAL document of the compliance plane.
func (d Deps) oscal(w http.ResponseWriter, r *http.Request) {
	t, ok := d.target(w, r)
	if !ok {
		return
	}
	v := r.URL.Query()
	kind := v.Get("document")
	if kind != docComponent && kind != docResults {
		answer(w, badParameter{"document", "component-definition or assessment-results"})
		return
	}
	drafts, ok := draftsOf(w, r)
	if !ok {
		return
	}
	x := oscalExport{t: t, drafts: drafts, fid: v.Get("framework"), base: strings.TrimSuffix(r.URL.EscapedPath(), "/export/oscal")}
	date, err := dateParam(r, "date")
	if err == nil {
		x.q, err = parseQuery(r, []string{t.Cluster})
	}
	switch {
	case err != nil:
	case date != "" && kind == docComponent:
		err = badParameter{"date", "a dated export is of assessment-results only: a posture snapshot holds the counts of each framework, not its mapping"}
	case kind == docComponent && x.q.scope != ScopeSovereign:
		err = badParameter{"scope", "the component-definition is the mapping of the model, the same at every scope: it takes the scope sovereign only"}
	case date != "" && x.q.scope != ScopeSovereign:
		err = badParameter{"scope", "a posture snapshot holds the frameworks at the scope sovereign only"}
	case kind == docResults && x.fid == "":
		err = badParameter{"framework", "required for the document assessment-results"}
	}
	if err != nil {
		answer(w, err)
		return
	}
	s := d.Snapshots
	if s == nil || s.FQDN == "" {
		fail(w, http.StatusServiceUnavailable, "not-wired", "", "the export names the Sovereign by its FQDN, which the API is not given")
		return
	}
	// oscalTime writes whole seconds: two requests within one second write one document.
	x.fqdn, x.now = s.FQDN, s.now()
	if date != "" {
		x.dated(w, r, s, date)
		return
	}
	sc, err := t.Model.scope(t.Cluster, x.q.scope, x.q.id)
	if err != nil {
		answer(w, err)
		return
	}
	if kind == docComponent {
		doc, err := x.component(sc.model)
		if x.refused(w, err) {
			return
		}
		writeOSCAL(w, kind, doc)
		return
	}
	f, err := oscalFramework(sc.model, x.fid, drafts, x.q.scope == ScopeSovereign)
	if x.refused(w, err) {
		return
	}
	writeOSCAL(w, kind, x.live(sc, f))
}

// refused writes the error of the framework asked for, if any.
func (x oscalExport) refused(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, errFrameworkNotFound):
		fail(w, http.StatusNotFound, "framework-not-found", "framework", "no framework of the model that the request may see has the id "+x.fid)
	default:
		answer(w, err)
	}
	return true
}

// writeOSCAL writes {kind: doc}, indented, as the body of 200.
func writeOSCAL(w http.ResponseWriter, kind string, doc any) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string]any{kind: doc}); err != nil {
		fail(w, http.StatusInternalServerError, "internal", "", "the OSCAL document cannot be written: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b.Bytes())
}

// component is the component-definition of the mapped frameworks of m the
// request may see, or of the framework x.fid only.
func (x oscalExport) component(m *Model) (oscalComponentDefinition, error) {
	frameworks := []Framework{}
	if x.fid != "" {
		f, err := oscalFramework(m, x.fid, x.drafts, true)
		if err == nil && f.Type == FrameworkNative {
			err = badParameter{"framework", "the native framework " + x.fid + " maps no check of the model: export it as assessment-results"}
		}
		if err != nil {
			return oscalComponentDefinition{}, err
		}
		frameworks = append(frameworks, f)
	} else {
		for _, f := range m.Frameworks {
			if shown(f, x.drafts, true) {
				frameworks = append(frameworks, f)
			}
		}
	}
	titles := map[string]string{}
	for _, c := range m.Checks {
		titles[c.ID] = c.Title
	}
	comp := oscalComponent{UUID: oscalUUID("component", x.fqdn), Type: "software", Title: "Catalyst compliance plane of " + x.fqdn,
		Description: "The checks of the compliance model of the Sovereign " + x.fqdn + " and the controls of each mapped framework they measure.",
		Props:       props("sovereign", x.fqdn)}
	var remarks, ids []string
	for _, f := range frameworks {
		ids = append(ids, f.ID)
		switch {
		case f.Type == FrameworkNative:
			remarks = append(remarks, "The framework "+f.ID+" is native: the scanner's benchmark report "+f.NativeReport+" judges its controls with no check of the model; it is exported as assessment-results only.")
			continue
		case len(f.Controls) == 0:
			remarks = append(remarks, "The framework "+f.ID+" lists no control that a check of the model measures.")
			continue
		}
		ci := oscalControlImplementation{UUID: oscalUUID("control-implementation", x.fqdn, f.ID), Source: x.frameworkHref(f.ID),
			Description: "The controls of " + f.Title + " that the checks of the model measure: " + strconv.Itoa(len(f.Controls)) + " of the " + strconv.Itoa(f.ControlCount) + " controls of the edition.",
			Props:       props("framework", f.ID, "framework-status", f.Status, "controls-listed", strconv.Itoa(len(f.Controls)), "controls-of-edition", strconv.Itoa(f.ControlCount))}
		for _, c := range f.Controls {
			measured := make([]string, 0, len(c.Checks))
			ps := props("label", c.ID, "title", c.Title)
			for _, id := range c.Checks {
				measured = append(measured, oscalValue(titles[id])+" ("+id+")")
				ps = append(ps, props("Rule_Id", id)...)
			}
			ci.Requirements = append(ci.Requirements, oscalImplementedRequirement{UUID: oscalUUID("implemented-requirement", x.fqdn, f.ID, c.ID),
				ControlID: oscalToken(c.ID), Description: "Measured by the checks: " + strings.Join(measured, "; ") + ".", Props: ps})
		}
		comp.Implementations = append(comp.Implementations, ci)
	}
	if len(comp.Implementations) == 0 {
		remarks = append(remarks, "No mapped framework that the request may see has a control measured by a check of the model.")
	}
	comp.Remarks = strings.Join(remarks, "\n\n")
	model := m.Version
	return oscalComponentDefinition{UUID: oscalUUID(docComponent, x.fqdn, x.t.Cluster, strings.Join(ids, ","), strconv.FormatBool(x.drafts), x.now.Format(oscalTime)),
		Metadata:   x.metadata("Compliance mapping of the Sovereign "+x.fqdn, model, x.now),
		Components: []oscalComponent{comp}}, nil
}

// countProps is the props of the counts of a framework row.
func countProps(c frameworkCounts, notAssessed *int, score, coverage *int) []oscalProp {
	itoa := func(p *int) string {
		if p == nil {
			return ""
		}
		return strconv.Itoa(*p)
	}
	return props("controls-pass", strconv.Itoa(c.Pass), "controls-fail", strconv.Itoa(c.Fail), "controls-not-measured", strconv.Itoa(c.NotMeasured),
		"controls-not-assessed", itoa(notAssessed), "score", itoa(score), "coverage", itoa(coverage))
}

// results is the outline of an assessment-results document of the framework.
func (x oscalExport) results(id, title, version string, at time.Time) oscalAssessmentResults {
	return oscalAssessmentResults{UUID: id, Metadata: x.metadata("Assessment of "+title+" on the Sovereign "+x.fqdn, version, at),
		ImportAP: oscalImportAP{Href: x.frameworkHref(x.fid),
			Remarks: "The platform publishes no OSCAL assessment plan: the framework route of the compliance API is the plan, the controls it lists judged as it judges them."}}
}

// live is the assessment-results of f judged over the scope of sc, as route R15 judges it.
func (x oscalExport) live(sc scoped, f Framework) oscalAssessmentResults {
	sovereign := x.q.scope == ScopeSovereign
	row, controls := sc.frameworkInput(x.t, sovereign).judge(f)
	at := x.now.Format(oscalTime)
	docID := oscalUUID(docResults, x.fqdn, x.t.Cluster, f.ID, x.q.scope, x.q.id, strconv.FormatBool(x.drafts), at)
	doc := x.results(docID, f.Title, sc.model.Version, x.now)
	where := "the scope " + x.q.scope
	if x.q.id != "" {
		where += " " + x.q.id
	}
	res := oscalResult{UUID: oscalUUID(docID, "result"), Title: "Assessment of " + f.Title + " at " + at,
		Description: "The controls of " + f.Title + " judged on the findings of " + where + " of the cluster " + x.t.Cluster + ", as the framework route judges them.",
		Start:       at, End: at, Props: append(props("framework", f.ID, "framework-type", f.Type, "framework-status", f.Status), countProps(row.Controls, &row.NotAssessed, row.Score, row.Coverage)...)}
	var remarks []string
	if row.Reason != "" {
		remarks = append(remarks, row.Reason+".")
	}
	// observations: one per check of a mapped framework, the report of a native one.
	obs := map[string]string{}
	titles := map[string]string{}
	for _, c := range sc.model.Checks {
		titles[c.ID] = c.Title
	}
	if f.Type == FrameworkNative && len(controls) > 0 {
		obs[""] = oscalUUID(docID, "observation", f.NativeReport)
		res.Observations = append(res.Observations, oscalObservation{UUID: obs[""], Title: "Benchmark report " + f.NativeReport,
			Description: "The scanner's benchmark report " + f.NativeReport + " of the cluster " + x.t.Cluster + ", which gives each control its result.",
			Props:       props("report", f.NativeReport), Methods: []string{"TEST"}, Collected: at})
	}
	var selected []oscalSelectControl
	var notMeasured []string
	for i, c := range controls {
		selected = append(selected, oscalSelectControl{ControlID: oscalToken(c.ID)})
		var related []oscalRelatedObservation
		var failing []string
		for _, ck := range c.Checks {
			if _, ok := obs[ck.ID]; !ok {
				obs[ck.ID] = oscalUUID(docID, "observation", ck.ID)
				title := oscalValue(titles[ck.ID])
				if title == "" {
					title = ck.ID
				}
				res.Observations = append(res.Observations, oscalObservation{UUID: obs[ck.ID], Title: title,
					Description: "The results of the check " + ck.ID + " over the subjects of " + where + ": " + strconv.Itoa(ck.Pass) + " pass, " + strconv.Itoa(ck.Fail) + " fail or warn, " + strconv.Itoa(ck.NotMeasured) + " not measured.",
					Props:       props("Rule_Id", ck.ID, "pass", strconv.Itoa(ck.Pass), "fail", strconv.Itoa(ck.Fail), "not-measured", strconv.Itoa(ck.NotMeasured)),
					Methods:     []string{"TEST"}, Collected: at})
			}
			related = append(related, oscalRelatedObservation{ObservationUUID: obs[ck.ID]})
			if ck.Fail > 0 {
				failing = append(failing, ck.ID)
			}
		}
		if f.Type == FrameworkNative {
			related = append(related, oscalRelatedObservation{ObservationUUID: obs[""]})
		}
		var state, why string
		switch c.Status {
		case Pass:
			state, why = "satisfied", "The control passes: "
		case Fail:
			state, why = "not-satisfied", "The control fails: "
		default:
			notMeasured = append(notMeasured, c.ID)
			continue
		}
		switch {
		case f.Type == FrameworkNative:
			why += "the scanner's benchmark report " + f.NativeReport + " gives it the result " + string(c.Status) + "."
		case c.Status == Fail:
			why += "the checks " + strings.Join(failing, ", ") + " have fail or warn results in " + where + "."
		default:
			why += "every check it names has results in " + where + " and none fails."
		}
		res.Findings = append(res.Findings, oscalFinding{UUID: oscalUUID(docID, "finding", strconv.Itoa(i)), Title: oscalValue(c.ID + " " + c.Title),
			Description: why, Props: props("label", c.ID),
			Target:  oscalFindingTarget{Type: "objective-id", TargetID: oscalToken(c.ID), Status: oscalStatus{State: state, Reason: string(c.Status)}},
			Related: related})
	}
	if len(selected) > 0 {
		res.Reviewed.Selections = []oscalControlSelection{{Include: selected}}
	} else {
		res.Reviewed.Selections = []oscalControlSelection{{Description: "No control of " + f.Title + " is judged."}}
	}
	if len(notMeasured) > 0 {
		remarks = append(remarks, "Not measured, no finding: "+strings.Join(notMeasured, ", ")+".")
	}
	res.Remarks = strings.Join(remarks, "\n\n")
	doc.Results = []oscalResult{res}
	return doc
}

// dated is the assessment-results of the framework x.fid as the posture
// snapshot of the day date holds it: its counts, no control.
func (x oscalExport) dated(w http.ResponseWriter, r *http.Request, s *Snapshots, date string) {
	if s.Git == nil {
		refuse(w, http.StatusServiceUnavailable, "git-unavailable", "the commit library is not configured")
		return
	}
	files, _, err := s.files(r.Context(), map[string]bool{date[:4]: true})
	var held heldSnapshot
	var path string
	if err == nil {
		f, ok := files[date]
		path = f.path
		if !ok {
			refuse(w, http.StatusNotFound, "snapshot-not-found", "no posture snapshot is committed for "+date)
			return
		}
		held, _, err = s.read(r.Context(), f, true)
	}
	switch {
	case gitDown(err):
		refuse(w, http.StatusServiceUnavailable, "git-unavailable", err.Error())
		return
	case err != nil:
		refuse(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	snap := held.doc
	title, found := x.fid, false
	if m := x.t.Model.Model(x.t.Cluster); m != nil {
		if f, err := oscalFramework(m, x.fid, x.drafts, true); err == nil {
			title, found = f.Title, true
		}
	}
	var sf *snapshotFramework
	for i := range snap.Frameworks {
		if snap.Frameworks[i].ID == x.fid {
			sf, found = &snap.Frameworks[i], true
		}
	}
	if !found {
		x.refused(w, errFrameworkNotFound)
		return
	}
	at := snap.CapturedAt.UTC()
	if snap.CapturedAt.IsZero() {
		day, _ := time.Parse(time.DateOnly, date)
		at = captureTime(day)
	}
	stamp := at.Format(oscalTime)
	docID := oscalUUID(docResults, x.fqdn, x.t.Cluster, x.fid, ScopeSovereign, "", date)
	doc := x.results(docID, title, snap.ModelVersion, at)
	res := oscalResult{UUID: oscalUUID(docID, "result"), Title: "Assessment of " + title + " on " + date,
		Description: "The framework " + title + " as the posture snapshot of " + date + " holds it, at the scope sovereign: the counts of its controls, not the result of each.",
		Start:       stamp, End: stamp, Props: props("framework", x.fid, "snapshot-date", date)}
	switch {
	case snap.Frameworks == nil:
		res.Remarks = oscalReason("The snapshot holds no framework", snap.FrameworksReason)
	case sf == nil:
		res.Remarks = "The snapshot of " + date + " holds no framework " + x.fid + ": a snapshot holds the published frameworks of the model that took it, and " + x.fid + " was not one of them (it was a draft then or not in the model)."
	case sf.Controls == nil:
		res.Remarks = oscalReason("The snapshot holds no result of the framework", sf.Reason)
	default:
		res.Props = append(res.Props, countProps(*sf.Controls, nil, sf.Score, sf.Coverage)...)
		res.Reviewed.Selections = []oscalControlSelection{{Description: "Every control the framework route judged on " + date + "; the snapshot holds their counts only.", IncludeAll: &struct{}{}}}
		res.Remarks = "The posture snapshot holds the counts of the controls of the framework, not the result of each: the export has no finding."
	}
	if res.Reviewed.Selections == nil {
		res.Reviewed.Selections = []oscalControlSelection{{Description: "No control of " + title + " is held by the snapshot of " + date + "."}}
	}
	doc.Results = []oscalResult{res}
	rsc := oscalResource{UUID: oscalUUID(docID, "resource"), Title: "The posture snapshot of " + date,
		Description: "The file of the fleet repository " + FleetRepo.Owner + "/" + FleetRepo.Name + " that the result is read from.",
		Props:       props("commit", held.commit), Rlinks: []oscalRlink{{Href: path, MediaType: "application/json"}}}
	if held.commit == "" {
		rsc.Remarks = "The commit of the snapshot is not known."
	}
	doc.BackMatter = &oscalBackMatter{Resources: []oscalResource{rsc}}
	writeOSCAL(w, docResults, doc)
}

// oscalReason is what, with the reason why when it is given.
func oscalReason(what, why string) string {
	if why == "" {
		return what + "."
	}
	return what + ": " + strings.TrimSuffix(why, ".") + "."
}

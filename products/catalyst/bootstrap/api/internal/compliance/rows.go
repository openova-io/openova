package compliance

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// The rows of the posture routes R1 to R5 (CMP-045): every number is read
// from the read model and scored with the rules of score.go; a route only
// filters, sorts and pages them. Routes R1 to R4 sum the regions of the
// request, or read the one ?region= names, each region judged by its own
// model (CMP-150, inView); route R5 reads the region of its path. The age of
// the oldest input and the stale mark are the producers of route R18, which
// the console reads beside the figures: the fields OldestInput and
// StaleProducers of a Posture are not written.

// ClusterScoped is the namespace segment of a cluster-scoped subject in a
// workload id and in the path of route R5.
const ClusterScoped = "_"

var (
	errModelNotLoaded = errors.New("model-not-loaded")
	errScopeNotFound  = errors.New("scope-not-found")
)

func namespaceSegment(ns string) string {
	if ns == "" {
		return ClusterScoped
	}
	return ns
}

// ScopesOf returns every scope the subject belongs to, from the narrowest to
// the widest: its workload, its namespace, its Application, Environment and
// Organization when it has them, and the Sovereign. The ids are those the
// routes take in scopeId: <cluster>/<namespace>/<kind>/<name> for a workload,
// <cluster>/<namespace> for a namespace, <organization>/<application> for an
// Application.
func ScopesOf(s Subject) []ScopeRef {
	k := s.Key
	out := []ScopeRef{{ScopeWorkload, k.Cluster + "/" + namespaceSegment(k.Namespace) + "/" + k.Kind + "/" + k.Name}}
	if k.Namespace != "" {
		out = append(out, ScopeRef{ScopeNamespace, k.Cluster + "/" + k.Namespace})
	}
	if s.Application != "" {
		out = append(out, ScopeRef{ScopeApplication, s.Organization + "/" + s.Application})
	}
	if s.Environment != "" {
		out = append(out, ScopeRef{ScopeEnvironment, s.Environment})
	}
	if s.Organization != "" {
		out = append(out, ScopeRef{ScopeOrganization, s.Organization})
	}
	return append(out, ScopeRef{ScopeSovereign, ""})
}

// inScope reports whether the subject belongs to the scope. A workload id
// is matched without regard to case, as route R5 matches a kind.
func inScope(s Subject, scope, id string) bool {
	for _, ref := range ScopesOf(s) {
		if ref.Scope == scope && (ref.ID == id || scope == ScopeWorkload && strings.EqualFold(ref.ID, id)) {
			return true
		}
	}
	return false
}

// noExemptions scores with rule 1 and no waiver and no exemption: the
// result the producer reported.
var noExemptions = &Model{}

// judged is the effective result of every check of the model on one subject.
type judged struct {
	subject  Subject
	results  []Result  // rule 1, in model order
	reported []Result  // what the producer said, in model order
	deciding []Finding // the finding that gave the reported result; zero when none
	score    *int
	capped   bool
	counts   Counts
	failing  int // mandatory checks whose result is fail
}

func judge(m *Model, s Subject, fs []Finding, covers Covers) judged {
	idx := indexFindings(fs)
	j := judged{subject: s, results: make([]Result, len(m.Checks)), reported: make([]Result, len(m.Checks)), deciding: make([]Finding, len(m.Checks))}
	for i := range m.Checks {
		c := &m.Checks[i]
		found := idx[findingKey{subject: s.Key, check: c.ID}]
		j.results[i] = effectiveResult(m, s.Key, c, found, covers)
		j.reported[i] = effectiveResult(noExemptions, s.Key, c, found, nil)
		for _, f := range found {
			if f.Source == c.Source && f.Result == j.reported[i] {
				j.deciding[i] = f
				break
			}
		}
		if c.Mandatory && j.results[i] == Fail {
			j.failing++
		}
	}
	j.score, j.capped, j.counts = SubjectScore(m, s, fs, covers)
	return j
}

// scoped is one scope of one cluster: the cluster's model and view, and the
// subjects of the scope, judged, in key order.
type scoped struct {
	cluster  string
	model    *Model
	view     view
	subjects []Subject
	judged   []judged
}

// scope returns the scope of the cluster. errModelNotLoaded: the cluster has
// no model. errScopeNotFound: no subject belongs to a scope other than the
// Sovereign.
func (rm *ReadModel) scope(cluster, scope, id string) (scoped, error) {
	v := rm.view(cluster)
	if v.model == nil {
		return scoped{}, errModelNotLoaded
	}
	sc := scoped{cluster: cluster, model: v.model, view: v}
	for _, s := range v.subjects {
		if scope == ScopeSovereign || inScope(s, scope, id) {
			sc.subjects = append(sc.subjects, s)
			sc.judged = append(sc.judged, judge(v.model, s, v.bySubject[s.Key], v.covers))
		}
	}
	if scope != ScopeSovereign && len(sc.subjects) == 0 {
		return scoped{}, errScopeNotFound
	}
	return sc, nil
}

// The JSON rows. Field names are lower camel case.

type subjectRef struct {
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
}

type countsRow struct {
	Pass        int `json:"pass"`
	Fail        int `json:"fail"`
	Warn        int `json:"warn"`
	NA          int `json:"na"`
	Waived      int `json:"waived"`
	Exempt      int `json:"exempt"`
	NotMeasured int `json:"notMeasured"`
}

// axisRow is one axis of a posture, with the title and the group the model
// gives it: the console groups the axes by it (CMP-052).
type axisRow struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Group       string `json:"group"`
	Value       *int   `json:"value"`
	Level       string `json:"level"`
	Num         int    `json:"num"`
	Den         int    `json:"den"`
	Subjects    int    `json:"subjects"`
	NotMeasured int    `json:"notMeasured"`
	Gap         string `json:"gap"`
	GapLost     int    `json:"gapLost"`
	Reason      string `json:"reason"`

	SpeaksFor *speaksFor `json:"speaksFor"` // null when the model of every region in the figures holds the axis
}

// speaksFor is said of a figure whose check or axis the model of a region in
// the figures does not hold (CMP-150): it sums Regions of Of regions; the
// figure of each of NotHeld is not known, with the reason, never zero.
type speaksFor struct {
	Regions int            `json:"regions"`
	Of      int            `json:"of"`
	NotHeld []RegionAnswer `json:"notHeld"`
}

// holdsCheck and holdsAxis say whether the model names the check or the axis.
func holdsCheck(m *Model, id string) bool {
	return slices.ContainsFunc(m.Checks, func(c Check) bool { return c.ID == id })
}

func holdsAxis(m *Model, id string) bool {
	return slices.ContainsFunc(m.Axes, func(a Axis) bool { return a.ID == id })
}

// postureRow is the Posture of route R1 and, in comparison, the value of
// every axis of the Sovereign by axis id.
type postureRow struct {
	Scope        string          `json:"scope"`
	ID           string          `json:"id"`
	Cluster      string          `json:"cluster"`
	Overall      *int            `json:"overall"`
	Level        string          `json:"level"`
	Partial      bool            `json:"partial"`
	Capped       bool            `json:"capped"`
	Axes         []axisRow       `json:"axes"`
	Counts       countsRow       `json:"counts"`
	ModelVersion string          `json:"modelVersion"`
	Comparison   map[string]*int `json:"comparison"`

	// Subjects is the number of subjects of the scope; SubjectsFailing, of
	// those, the ones with at least one check whose result is fail (CMP-052).
	Subjects        int `json:"subjects"`
	SubjectsFailing int `json:"subjectsFailing"`

	// Regions are the regions in view with the answer of their findings: a
	// region not delivered or not known is left out of the figures (CMP-150).
	Regions []RegionAnswer `json:"regions"`
}

type checkRow struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Axis        string    `json:"axis"`
	Source      Source    `json:"source"`
	Severity    string    `json:"severity"`
	Weight      int       `json:"weight"`
	Mandatory   bool      `json:"mandatory"`
	Mode        *string   `json:"mode"`                 // null: no policy object of the engine has the check's name, or ModeReason
	ModeReason  string    `json:"modeReason,omitempty"` // why the mode is not known: a region other than the request's is in the row (CMP-150)
	OwnerSide   string    `json:"ownerSide"`
	Remediation string    `json:"remediation"`
	Counts      countsRow `json:"counts"`
	PassRate    *int      `json:"passRate"` // null when no result is pass, fail or warn

	SpeaksFor *speaksFor `json:"speaksFor"` // null when the model of every region in the figures holds the check
}

type evidenceRow struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
}

// findingRow is one check on one subject. Decision and DecisionState name
// the decision of the check that holds the subject, on route R5 (CMP-081).
type findingRow struct {
	Check          string       `json:"check"`
	Result         Result       `json:"result"`
	ReportedResult Result       `json:"reportedResult"`
	Subject        subjectRef   `json:"subject"`
	Organization   string       `json:"organization"`
	Application    string       `json:"application"`
	Message        string       `json:"message"`
	Evidence       *evidenceRow `json:"evidence"` // null when no finding gave the result
	Remediation    string       `json:"remediation"`
	OwnerSide      string       `json:"ownerSide"`
	ObservedAt     *time.Time   `json:"observedAt"` // null when no finding gave the result
	Decision       string       `json:"decision,omitempty"`
	DecisionState  string       `json:"decisionState,omitempty"`
}

// subjectRow is one subject. Vulnerabilities sums the findings of rule V
// (CMP-091); RuntimeOpen counts its open runtime findings of rule R, or is
// null with RuntimeReason: not delivered, not known (CMP-101).
type subjectRow struct {
	Subject          subjectRef          `json:"subject"`
	Organization     string              `json:"organization"`
	Environment      string              `json:"environment"`
	Application      string              `json:"application"`
	Exposure         string              `json:"exposure"`
	Score            *int                `json:"score"`
	Level            string              `json:"level"`
	Capped           bool                `json:"capped"`
	Counts           countsRow           `json:"counts"`
	MandatoryFailing int                 `json:"mandatoryFailing"`
	Vulnerabilities  vulnerabilityCounts `json:"vulnerabilities"`
	RuntimeOpen      *int                `json:"runtimeOpen"`
	RuntimeReason    string              `json:"runtimeReason"`
}

// postureOf is the row of a posture the models scored: each axis has the
// title and the group of the first model that names it.
func postureOf(p Posture, models ...*Model) postureRow {
	out := postureRow{Scope: p.Scope, ID: p.ID, Cluster: p.Cluster, Overall: p.Overall, Level: p.Level, Partial: p.Partial,
		Capped: p.Capped, Axes: []axisRow{}, Counts: countsRow(p.Counts), ModelVersion: p.ModelVersion}
	for _, a := range p.Axes {
		var def Axis
		for _, m := range models {
			if i := slices.IndexFunc(m.Axes, func(x Axis) bool { return x.ID == a.ID }); i >= 0 {
				def = m.Axes[i]
				break
			}
		}
		out.Axes = append(out.Axes, axisRow{ID: a.ID, Title: def.Title, Group: def.Group, Value: a.Value, Level: a.Level,
			Num: a.Num, Den: a.Den, Subjects: a.Subjects, NotMeasured: a.NotMeasured, Gap: a.Gap, GapLost: a.GapLost, Reason: a.Reason})
	}
	return out
}

// checkRows is route R2: one row per check of the model, of the axis when
// axis is not "", in model order, counted over the subjects of the scope.
// modes holds the engine's mode of each policy by name.
func (sc scoped) checkRows(axis string, modes map[string]string) []checkRow {
	out := []checkRow{}
	for i, c := range sc.model.Checks {
		if axis != "" && c.Axis != axis {
			continue
		}
		var n Counts
		for _, j := range sc.judged {
			n.add(j.results[i])
		}
		row := checkRow{ID: c.ID, Title: c.Title, Axis: c.Axis, Source: c.Source, Severity: c.Severity, Weight: c.Weight,
			Mandatory: c.Mandatory, OwnerSide: c.OwnerSide, Remediation: c.Remediation, Counts: countsRow(n)}
		if m, ok := modes[c.ID]; ok {
			row.Mode = &m
		}
		row.PassRate = passRate(row.Counts)
		out = append(out, row)
	}
	return out
}

// resultRank orders the rows of route R3: the worst result first.
var resultRank = map[Result]int{Fail: 0, Warn: 1, NotMeasured: 2, Pass: 3, NA: 4, Waived: 5, Exempt: 6}

// findingRow returns the row of check i on the judged subject.
func (sc scoped) findingRow(j judged, i int) findingRow {
	c, k, f := sc.model.Checks[i], j.subject.Key, j.deciding[i]
	row := findingRow{Check: c.ID, Result: j.results[i], ReportedResult: j.reported[i], Subject: subjectRef(k),
		Organization: j.subject.Organization, Application: j.subject.Application, Message: f.Message,
		Remediation: c.Remediation, OwnerSide: c.OwnerSide}
	if f.Check != "" {
		row.Evidence = &evidenceRow{APIVersion: f.Evidence.APIVersion, Kind: f.Evidence.Kind, Namespace: f.Evidence.Namespace, Name: f.Evidence.Name}
		at := f.ObservedAt.UTC()
		row.ObservedAt = &at
	}
	return row
}

// The sort keys of the paged listings. Each starts with the listing's tag, so
// a cursor of another listing does not resolve, and sorts as its rows do.
const (
	tagFindings = "findings"
	tagSubjects = "subjects" // and the sort, "subjects-score" or "subjects--score": each order is its own listing
)

func keyOf(parts ...string) string { return strings.Join(parts, "\x00") }

// findingRows is route R3: one row per check of the model on each subject of
// the scope, of the check, the axis and the result when they are not "",
// sorted by result rank, then subject, then check. keys are the rows' sort keys.
func (sc scoped) findingRows(check, axis string, result Result) (rows []findingRow, keys []string) {
	type keyed struct {
		key string
		row findingRow
	}
	var all []keyed
	for _, j := range sc.judged {
		for i, c := range sc.model.Checks {
			if check != "" && c.ID != check || axis != "" && c.Axis != axis || result != "" && j.results[i] != result {
				continue
			}
			all = append(all, keyed{keyOf(tagFindings, fmt.Sprint(resultRank[j.results[i]]), sortKey(j.subject.Key), c.ID), sc.findingRow(j, i)})
		}
	}
	sort.Slice(all, func(a, b int) bool { return all[a].key < all[b].key })
	rows, keys = []findingRow{}, []string{}
	for _, x := range all {
		rows, keys = append(rows, x.row), append(keys, x.key)
	}
	return rows, keys
}

// subjectRow returns the row of the judged subject.
func (sc scoped) subjectRow(j judged) subjectRow {
	s := j.subject
	row := subjectRow{Subject: subjectRef(s.Key), Organization: s.Organization, Environment: s.Environment, Application: s.Application,
		Exposure: s.Exposure, Score: j.score, Capped: j.capped, Counts: countsRow(j.counts), MandatoryFailing: j.failing,
		Vulnerabilities: countsOf(sc.view.bySubject[s.Key])}
	row.RuntimeOpen, row.RuntimeReason = sc.view.runtime.of(s.Key)
	if j.score != nil {
		row.Level = sc.model.level(*j.score)
	}
	return row
}

// subjectSorts are the columns route R4 sorts by, in the order its error names them.
var subjectSorts = []string{"score", "name", "fail", "mandatory", "critical", "high", "fixable", "exposure", "organization", "application", "region"}

// subjectSortValue is the value of the row in a column of subjectSorts: an
// int, a string, or nil when the row has none (no score, no scan, an empty
// text); ok is false for any other column. The column name has no value: the
// name ends the key of every column.
func subjectSortValue(column string, r subjectRow) (v any, ok bool) {
	scanned := func(n int) any {
		if r.Vulnerabilities.Scanned {
			return n
		}
		return nil
	}
	text := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	switch column {
	case "score":
		if r.Score == nil {
			return nil, true
		}
		return *r.Score, true
	case "name":
		return nil, true
	case "fail":
		return r.Counts.Fail, true
	case "mandatory":
		return r.MandatoryFailing, true
	case "critical":
		return scanned(r.Vulnerabilities.Critical), true
	case "high":
		return scanned(r.Vulnerabilities.High), true
	case "fixable":
		return scanned(r.Vulnerabilities.Fixable), true
	case "exposure":
		return text(r.Exposure), true
	case "organization":
		return text(r.Organization), true
	case "application":
		return text(r.Application), true
	case "region":
		return text(r.Subject.Cluster), true
	}
	return nil, false
}

// descending is a text that sorts in the reverse order of s: each byte
// inverted, then 0xff, so that a text sorts before the texts it begins.
func descending(s string) string {
	b := []byte(s)
	for i := range b {
		b[i] = ^b[i]
	}
	return string(append(b, 0xff))
}

// subjectKey is the sort key of a row in the order sortBy: a column of
// subjectSorts, ascending, or descending with "-" before it. A row with no
// value in the column is last in either order; rows of one value follow
// their name (cluster, kind, namespace, name), ascending.
func subjectKey(sortBy string, j judged, r subjectRow) string {
	column, desc := strings.TrimPrefix(sortBy, "-"), strings.HasPrefix(sortBy, "-")
	tag, name := tagSubjects+"-"+sortBy, sortKey(j.subject.Key)
	if column == "name" {
		if desc {
			name = descending(name)
		}
		return keyOf(tag, name)
	}
	v, _ := subjectSortValue(column, r)
	switch x := v.(type) {
	case int:
		if desc {
			x = 999999999 - x
		}
		return keyOf(tag, "0", fmt.Sprintf("%09d", x), name)
	case string:
		if desc {
			x = descending(x)
		}
		return keyOf(tag, "0", x, name)
	}
	return keyOf(tag, "1", name)
}

// subjectRows is route R4: one row per subject of the scope that has a check
// of the result when result is not "", in the order sortBy (subjectKey).
func (sc scoped) subjectRows(sortBy string, result Result) (rows []subjectRow, keys []string) {
	type keyed struct {
		key string
		row subjectRow
	}
	var all []keyed
	for _, j := range sc.judged {
		if result != "" && !contains(j.results, result) {
			continue
		}
		row := sc.subjectRow(j)
		all = append(all, keyed{subjectKey(sortBy, j, row), row})
	}
	sort.Slice(all, func(a, b int) bool { return all[a].key < all[b].key })
	rows, keys = []subjectRow{}, []string{}
	for _, x := range all {
		rows, keys = append(rows, x.row), append(keys, x.key)
	}
	return rows, keys
}

func contains(rs []Result, r Result) bool {
	for _, x := range rs {
		if x == r {
			return true
		}
	}
	return false
}

// subjectDetail is route R5: the subject of the cluster with the namespace,
// kind (matched without regard to case) and name, and one finding row per
// check of the model, in model order, and the decisions whose target holds
// the subject, as rows of route R8. errScopeNotFound when the cluster has
// no such subject.
func (rm *ReadModel) subjectDetail(cluster, namespace, kind, name string) (subjectRow, []findingRow, []any, error) {
	id := cluster + "/" + namespaceSegment(namespace) + "/" + kind + "/" + name
	sc, err := rm.scope(cluster, ScopeWorkload, id)
	if err != nil {
		return subjectRow{}, nil, nil, err
	}
	j := sc.judged[0]
	refs := rm.about(cluster, j.subject.Key, sc.view.subjects)
	decided := make([]any, 0, len(refs))
	for _, d := range refs {
		decided = append(decided, d.Row)
	}
	findings := make([]findingRow, 0, len(sc.model.Checks))
	for i := range sc.model.Checks {
		row := sc.findingRow(j, i)
		row.Decision, row.DecisionState = decisionOf(refs, row.Check)
		findings = append(findings, row)
	}
	return sc.subjectRow(j), findings, decided, nil
}

// decisionOf is the waiver a finding row of the check names: the active
// one, else a pending one, else the latest by name. A remediation request
// changes no result, so a row never names it.
func decisionOf(refs []DecisionRef, check string) (name, state string) {
	best := -1
	for _, d := range refs {
		if r := map[string]int{"active": 2, "pending": 1}[d.State]; d.Check == check && !d.Remediation && r >= best {
			name, state, best = d.Name, d.State, r
		}
	}
	return name, state
}

// regionError is a region left out of the figures that the answer cannot do
// without: the region a filter names, or every region in view. The routes
// answer 503 with the code region-<state> and the region's reason (CMP-150).
type regionError struct{ RegionAnswer }

func (e regionError) Error() string { return "region " + e.Cluster + ": " + e.Reason }

// regionErr is the error of a region left out: errModelNotLoaded for a
// region whose only want is its model, as for one cluster before CMP-150.
func regionErr(a RegionAnswer) error {
	if a.Reason == ReasonModelNotLoaded {
		return errModelNotLoaded
	}
	return regionError{a}
}

// region is one region of a request: its answer and, when its findings are
// delivered, its view.
type region struct {
	answer RegionAnswer
	view   view
}

// inView is one scope over the regions in view (CMP-150): those of the
// request, or the one the filter names. The figures of routes R1 to R4 sum
// the scope of each region in view whose findings are delivered, each judged
// by its own model; regions lists every region in view with its answer, so
// a region left out is named, never counted as having no findings. The view
// is the union of the models in the figures: the filter's region's alone.
type inView struct {
	cluster string         // the region the filter names, else the request's
	regions []RegionAnswer // the regions in view, in order
	parts   []scoped       // the scope in each region in view that is delivered, in order
	whole   []ScorePart    // the Sovereign scope of every delivered region of the request: the comparison of R1
	measure Measure        // the measures (rule R) of the view of the region whose runtime detections reach the API
}

// mayLie says whether a subject of the cluster may belong to the scope: the
// id of a namespace or a workload names its cluster.
func mayLie(scope, id, cluster string) bool {
	c, _, _ := strings.Cut(id, "/")
	return scope != ScopeNamespace && scope != ScopeWorkload || strings.EqualFold(c, cluster)
}

// inView returns the scope in the regions of the request (the first is the
// request's), or in the one filter names. Errors: a region left out
// (regionErr) when no region in view is delivered, or when no subject belongs
// to a scope other than the Sovereign and a region where it may lie (mayLie)
// is left out; else errScopeNotFound when none belongs to it.
func (rm *ReadModel) inView(clusters []string, filter, scope, id string) (inView, error) {
	iv := inView{cluster: clusters[0], regions: []RegionAnswer{}}
	if filter != "" {
		iv.cluster = filter
	}
	runtime := ""
	if rm.runtime != nil {
		runtime = rm.runtime.Cluster()
	}
	var left, lying []RegionAnswer
	found := 0
	for _, c := range clusters {
		r := region{answer: rm.Region(c)}
		if r.answer.State == RegionDelivered {
			if r.view = rm.view(c); r.view.model == nil { // the model went between the two reads
				r.answer.State, r.answer.Reason = RegionNotKnown, ReasonModelNotLoaded
			}
		}
		if r.answer.State == RegionDelivered {
			iv.whole = append(iv.whole, ScorePart{Model: r.view.model, Subjects: r.view.subjects, Findings: r.view.findingsOf(r.view.subjects), Covers: r.view.covers})
			if iv.measure == nil || c == runtime {
				iv.measure = r.view.measure
			}
		}
		if filter != "" && c != filter {
			continue
		}
		iv.regions = append(iv.regions, r.answer)
		if r.answer.State != RegionDelivered {
			left = append(left, r.answer)
			if mayLie(scope, id, c) {
				lying = append(lying, r.answer)
			}
			continue
		}
		sc := scoped{cluster: c, model: r.view.model, view: r.view}
		for _, s := range r.view.subjects {
			if scope == ScopeSovereign || inScope(s, scope, id) {
				sc.subjects = append(sc.subjects, s)
				sc.judged = append(sc.judged, judge(r.view.model, s, r.view.bySubject[s.Key], r.view.covers))
			}
		}
		found += len(sc.subjects)
		iv.parts = append(iv.parts, sc)
	}
	switch {
	case len(iv.regions) == 0:
		return iv, badParameter{"region", "no region of the request is named " + filter}
	case len(iv.parts) == 0:
		return iv, regionErr(left[0])
	case scope != ScopeSovereign && found == 0 && len(lying) > 0:
		return iv, regionErr(lying[0])
	case scope != ScopeSovereign && found == 0:
		return iv, errScopeNotFound
	}
	return iv, nil
}

// model is the model of the first region in the figures: it gives the levels.
func (iv inView) model() *Model { return iv.parts[0].model }

// models are the models of the regions in the figures, in order.
func (iv inView) models() []*Model {
	out := make([]*Model, 0, len(iv.parts))
	for _, sc := range iv.parts {
		out = append(out, sc.model)
	}
	return out
}

// holds says whether a model in the figures names the check or the axis id.
func (iv inView) holds(holds func(*Model, string) bool, id string) bool {
	return slices.ContainsFunc(iv.models(), func(m *Model) bool { return holds(m, id) })
}

// speaks is the speaksFor of the check or the axis id (what): nil when every
// model in the figures holds it.
func (iv inView) speaks(holds func(*Model, string) bool, id, what string) *speaksFor {
	s := &speaksFor{Of: len(iv.parts), NotHeld: []RegionAnswer{}}
	for _, sc := range iv.parts {
		if holds(sc.model, id) {
			s.Regions++
			continue
		}
		s.NotHeld = append(s.NotHeld, RegionAnswer{Cluster: sc.cluster, State: RegionNotKnown, Reason: "this region's model (version " + sc.model.Version + ") does not hold this " + what})
	}
	if s.Regions == s.Of {
		return nil
	}
	return s
}

// postureRow is route R1 over the regions in view: the posture summed over
// them, an axis per axis of their models (speaksFor), its subjects and those
// failing, the Sovereign-wide axis values of every delivered region in
// comparison, and the regions with their answers.
func (iv inView) postureRow(scope, id string) postureRow {
	m := iv.model()
	parts := make([]ScorePart, 0, len(iv.parts))
	for _, sc := range iv.parts {
		parts = append(parts, ScorePart{Model: sc.model, Subjects: sc.subjects, Findings: sc.view.findingsOf(sc.subjects), Covers: sc.view.covers})
	}
	out := postureOf(ScopePostureOver(m, scope, id, iv.cluster, parts, iv.measure), iv.models()...)
	for i := range out.Axes {
		out.Axes[i].SpeaksFor = iv.speaks(holdsAxis, out.Axes[i].ID, "axis")
	}
	for _, sc := range iv.parts {
		out.Subjects += len(sc.judged)
		for _, j := range sc.judged {
			out.SubjectsFailing += one(j.counts.Fail > 0)
		}
	}
	out.Comparison = map[string]*int{}
	for _, a := range ScopePostureOver(m, ScopeSovereign, "", iv.cluster, iv.whole, iv.measure).Axes {
		out.Comparison[a.ID] = a.Value
	}
	out.Regions = iv.regions
	return out
}

// checkRows is route R2 over the regions in view: a row per check of their
// models (the first's in its order, then those only a later one names), its
// counts summed over the regions whose model holds it (speaksFor). modes are
// those of the engine of the cluster modesOf, the request's, the only one
// read: a row of another region, or one that sums a subject of another, has
// mode null with the reason.
func (iv inView) checkRows(axis string, modes map[string]string, modesOf string) []checkRow {
	out, at := []checkRow{}, map[string]int{}
	for _, sc := range iv.parts {
		m, reason := modes, ""
		if sc.cluster != modesOf {
			m, reason = nil, "the mode of the engine of region "+sc.cluster+" is not read here"
		}
		for _, row := range sc.checkRows(axis, m) {
			row.ModeReason = reason
			if i, ok := at[row.ID]; ok {
				out[i].Counts = out[i].Counts.plus(row.Counts)
				if reason != "" && len(sc.judged) > 0 && out[i].ModeReason == "" {
					out[i].Mode, out[i].ModeReason = nil, reason
				}
				continue
			}
			at[row.ID] = len(out)
			out = append(out, row)
		}
	}
	for i := range out {
		out[i].PassRate = passRate(out[i].Counts)
		out[i].SpeaksFor = iv.speaks(holdsCheck, out[i].ID, "check")
	}
	return out
}

// merged sorts the rows of every region by their keys.
func merged[T any](iv inView, rowsOf func(scoped) ([]T, []string)) ([]T, []string) {
	type keyed struct {
		key string
		row T
	}
	var all []keyed
	for _, sc := range iv.parts {
		rows, keys := rowsOf(sc)
		for i := range rows {
			all = append(all, keyed{keys[i], rows[i]})
		}
	}
	sort.SliceStable(all, func(a, b int) bool { return all[a].key < all[b].key })
	rows, keys := []T{}, []string{}
	for _, x := range all {
		rows, keys = append(rows, x.row), append(keys, x.key)
	}
	return rows, keys
}

// findingRows is route R3 over the regions in view.
func (iv inView) findingRows(check, axis string, result Result) ([]findingRow, []string) {
	return merged(iv, func(sc scoped) ([]findingRow, []string) { return sc.findingRows(check, axis, result) })
}

// subjectRows is route R4 over the regions in view.
func (iv inView) subjectRows(sortBy string, result Result) ([]subjectRow, []string) {
	return merged(iv, func(sc scoped) ([]subjectRow, []string) { return sc.subjectRows(sortBy, result) })
}

// plus is the sum of two counts.
func (c countsRow) plus(o countsRow) countsRow {
	return countsRow{c.Pass + o.Pass, c.Fail + o.Fail, c.Warn + o.Warn, c.NA + o.NA, c.Waived + o.Waived, c.Exempt + o.Exempt, c.NotMeasured + o.NotMeasured}
}

// passRate is 100 pass / (pass + fail + warn), nil when that is 0.
func passRate(c countsRow) *int {
	if n := c.Pass + c.Fail + c.Warn; n > 0 {
		rate := 100 * c.Pass / n
		return &rate
	}
	return nil
}

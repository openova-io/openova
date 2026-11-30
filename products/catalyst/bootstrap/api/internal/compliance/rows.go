package compliance

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// The rows of the posture routes R1 to R5 (CMP-045): every number is read
// from the read model and scored with the rules of score.go; a route only
// filters, sorts and pages them. A route reads one cluster: the one its
// Sovereign id resolves to. Filtering by region and the sum over clusters
// come with the producer view of CMP-150, and so do the fields oldestInput
// and staleProducers of a posture, which are not written until then.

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

type axisRow struct {
	ID          string `json:"id"`
	Value       *int   `json:"value"`
	Level       string `json:"level"`
	Num         int    `json:"num"`
	Den         int    `json:"den"`
	Subjects    int    `json:"subjects"`
	NotMeasured int    `json:"notMeasured"`
	Gap         string `json:"gap"`
	GapLost     int    `json:"gapLost"`
	Reason      string `json:"reason"`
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
}

type checkRow struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Axis        string    `json:"axis"`
	Source      Source    `json:"source"`
	Severity    string    `json:"severity"`
	Weight      int       `json:"weight"`
	Mandatory   bool      `json:"mandatory"`
	Mode        *string   `json:"mode"` // null: no policy object of the engine has the check's name
	OwnerSide   string    `json:"ownerSide"`
	Remediation string    `json:"remediation"`
	Counts      countsRow `json:"counts"`
	PassRate    *int      `json:"passRate"` // null when no result is pass, fail or warn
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
// (CMP-091); the field runtimeOpen comes with CMP-101.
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
}

func postureOf(p Posture) postureRow {
	out := postureRow{Scope: p.Scope, ID: p.ID, Cluster: p.Cluster, Overall: p.Overall, Level: p.Level, Partial: p.Partial,
		Capped: p.Capped, Axes: []axisRow{}, Counts: countsRow(p.Counts), ModelVersion: p.ModelVersion}
	for _, a := range p.Axes {
		out.Axes = append(out.Axes, axisRow(a))
	}
	return out
}

// postureRow is route R1: the posture of the scope and, in comparison, the
// axis values of the Sovereign.
func (sc scoped) postureRow(scope, id string) postureRow {
	out := postureOf(ScopePosture(sc.model, scope, id, sc.cluster, sc.subjects, sc.view.findingsOf(sc.subjects), sc.view.covers))
	all := ScopePosture(sc.model, ScopeSovereign, "", sc.cluster, sc.view.subjects, sc.view.findingsOf(sc.view.subjects), sc.view.covers)
	out.Comparison = map[string]*int{}
	for _, a := range all.Axes {
		out.Comparison[a.ID] = a.Value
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
		if judgedN := n.Pass + n.Fail + n.Warn; judgedN > 0 {
			rate := 100 * n.Pass / judgedN
			row.PassRate = &rate
		}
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
	tagFindings     = "findings"
	tagSubjectScore = "subjects-score"
	tagSubjectName  = "subjects-name"
	tagSubjectFail  = "subjects-fail"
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
	if j.score != nil {
		row.Level = sc.model.level(*j.score)
	}
	return row
}

// subjectRows is route R4: one row per subject of the scope that has a check
// of the result when result is not "", sorted by sortBy: score (lowest
// first, a subject with no score last), name (cluster, kind, namespace,
// name) or fail (most failing checks first), then by name.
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
		var key string
		switch sortBy {
		case "name":
			key = keyOf(tagSubjectName, sortKey(j.subject.Key))
		case "fail":
			key = keyOf(tagSubjectFail, fmt.Sprintf("%09d", 999999999-j.counts.Fail), sortKey(j.subject.Key))
		default:
			score := "999"
			if j.score != nil {
				score = fmt.Sprintf("%03d", *j.score)
			}
			key = keyOf(tagSubjectScore, score, sortKey(j.subject.Key))
		}
		all = append(all, keyed{key, sc.subjectRow(j)})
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

// decisionOf is the decision a finding row of the check names: the active
// one, else a pending one, else the latest by name.
func decisionOf(refs []DecisionRef, check string) (name, state string) {
	best := -1
	for _, d := range refs {
		if r := map[string]int{"active": 2, "pending": 1}[d.State]; d.Check == check && r >= best {
			name, state, best = d.Name, d.State, r
		}
	}
	return name, state
}

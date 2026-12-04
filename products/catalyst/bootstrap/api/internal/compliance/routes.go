package compliance

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache/evaluators"
)

// BaseSovereign is the path of the compliance routes of one Sovereign.
const BaseSovereign = "/api/v1/sovereigns/{id}/compliance"

// The limits of the paged routes.
const (
	defaultLimit = 50
	maxLimit     = 500
)

// defaultHeartbeat is the ping interval of the stream when Target gives none.
const defaultHeartbeat = 15 * time.Second

// Target is what one request of the posture routes reads.
type Target struct {
	Cluster   string                   // the cluster the request's Sovereign id resolves to, as for every compliance route
	Model     *ReadModel               // the findings and models of every cluster
	Stream    *Stream                  // the frames of route R19
	Modes     func() map[string]string // the mode, enforce or audit, of each policy object of the cluster's engine, by name
	Snapshot  func() any               // the data of the snapshot frame a new stream starts with; nil sends none
	Heartbeat time.Duration            // the interval of the stream's ping comment
}

// Deps is what the posture routes read. Target is called on every request,
// so the routes may be registered before the compliance aggregator is
// wired; false answers 503 not-wired.
type Deps struct {
	Target func(r *http.Request) (Target, bool)
}

// Register registers the read routes R1 to R5, R12, R14, R15 and the stream R19
// under BaseSovereign. None of them writes.
func Register(r chi.Router, d Deps) {
	r.Get(BaseSovereign+"/posture", d.posture)
	r.Get(BaseSovereign+"/checks", d.checks)
	r.Get(BaseSovereign+"/findings", d.findings)
	r.Get(BaseSovereign+"/subjects", d.subjects)
	r.Get(BaseSovereign+"/subjects/{cluster}/{namespace}/{kind}/{name}", d.subject)
	r.Get(BaseSovereign+"/vulnerabilities", d.vulnerabilities)
	r.Get(BaseSovereign+"/resilience", d.resilience)
	r.Get(BaseSovereign+"/frameworks", d.frameworks)
	r.Get(BaseSovereign+"/frameworks/{fid}", d.framework)
	r.Get(BaseSovereign+"/stream", d.stream)
}

// fail writes the error body of the routes: {"error": code, "parameter": p, "detail": text}.
func fail(w http.ResponseWriter, status int, code, parameter, detail string) {
	body := map[string]string{"error": code, "detail": detail}
	if parameter != "" {
		body["parameter"] = parameter
	}
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// target returns the request's target, or writes 503 and returns false.
func (d Deps) target(w http.ResponseWriter, r *http.Request) (Target, bool) {
	var t Target
	ok := d.Target != nil
	if ok {
		t, ok = d.Target(r)
	}
	if !ok || t.Model == nil || t.Stream == nil {
		fail(w, http.StatusServiceUnavailable, "not-wired", "", "the compliance aggregator is not wired")
		return Target{}, false
	}
	if t.Heartbeat <= 0 {
		t.Heartbeat = defaultHeartbeat
	}
	return t, true
}

// query is the common query of the read routes.
type query struct {
	scope, id string
	limit     int
	cursor    string
}

// badParameter is a query parameter the route refuses with 400 invalid-parameter.
type badParameter struct{ parameter, detail string }

func (e badParameter) Error() string { return e.parameter + ": " + e.detail }

var scopes = map[string]bool{ScopeSovereign: true, ScopeOrganization: true, ScopeEnvironment: true, ScopeApplication: true, ScopeNamespace: true, ScopeWorkload: true}

// parseQuery reads scope, scopeId, region, limit and cursor. region may only
// name the cluster the route reads.
func parseQuery(r *http.Request, cluster string) (query, error) {
	v := r.URL.Query()
	q := query{scope: v.Get("scope"), id: v.Get("scopeId"), limit: defaultLimit, cursor: v.Get("cursor")}
	if q.scope == "" {
		q.scope = ScopeSovereign
	}
	if !scopes[q.scope] {
		return q, badParameter{"scope", "one of sovereign, organization, environment, application, namespace, workload"}
	}
	parts := map[string]int{ScopeNamespace: 2, ScopeWorkload: 4, ScopeApplication: 2}
	switch {
	case q.scope == ScopeSovereign && q.id != "":
		return q, badParameter{"scopeId", "the scope sovereign takes no scopeId"}
	case q.scope != ScopeSovereign && q.id == "":
		return q, badParameter{"scopeId", "required for the scope " + q.scope}
	case parts[q.scope] > 0 && len(strings.Split(q.id, "/")) != parts[q.scope]:
		return q, badParameter{"scopeId", "the scope " + q.scope + " takes " + strconv.Itoa(parts[q.scope]) + " parts joined by /"}
	}
	if region := v.Get("region"); region != "" && region != cluster {
		return q, badParameter{"region", "this route reads the cluster " + cluster + " only"}
	}
	if s := v.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > maxLimit {
			return q, badParameter{"limit", "an integer from 1 to 500"}
		}
		q.limit = n
	}
	return q, nil
}

// answer writes the error of a read: 400, 404 or 503.
func answer(w http.ResponseWriter, err error) {
	var bad badParameter
	switch {
	case errors.As(err, &bad):
		fail(w, http.StatusBadRequest, "invalid-parameter", bad.parameter, bad.detail)
	case errors.Is(err, errModelNotLoaded):
		fail(w, http.StatusServiceUnavailable, "model-not-loaded", "", ReasonModelNotLoaded)
	case errors.Is(err, errScopeNotFound):
		fail(w, http.StatusNotFound, "scope-not-found", "", "no subject belongs to the scope")
	default:
		fail(w, http.StatusInternalServerError, "internal", "", err.Error())
	}
}

// read parses the common query and returns the scope of the target's cluster.
func (d Deps) read(w http.ResponseWriter, r *http.Request) (Target, query, scoped, bool) {
	t, ok := d.target(w, r)
	if !ok {
		return t, query{}, scoped{}, false
	}
	q, err := parseQuery(r, t.Cluster)
	var sc scoped
	if err == nil {
		sc, err = t.Model.scope(t.Cluster, q.scope, q.id)
	}
	if err != nil {
		answer(w, err)
		return t, q, sc, false
	}
	return t, q, sc, true
}

// page returns the rows from just after the row whose sort key the cursor
// holds, at most limit of them, and the cursor of the next page ("" on the
// last page). keys are the sorted keys of the listing tagged tag. The cursor
// is the base64 of the last row's sort key, so a row that came or went since
// the cursor was given moves no other row across pages. A cursor that is not
// base64 of a key of this listing does not resolve: 400 invalid-parameter.
func page(keys []string, tag, cursor string, limit int) (from, to int, next string, err error) {
	if cursor != "" {
		raw, decodeErr := base64.RawURLEncoding.DecodeString(cursor)
		key := string(raw)
		if decodeErr != nil || !strings.HasPrefix(key, tag+"\x00") {
			return 0, 0, "", badParameter{"cursor", "the cursor does not resolve in this listing"}
		}
		from = sort.SearchStrings(keys, key)
		if from < len(keys) && keys[from] == key {
			from++
		}
	}
	to = min(from+limit, len(keys))
	if to < len(keys) {
		next = base64.RawURLEncoding.EncodeToString([]byte(keys[to-1]))
	}
	return from, to, next, nil
}

// R1 GET /posture
func (d Deps) posture(w http.ResponseWriter, r *http.Request) {
	_, q, sc, ok := d.read(w, r)
	if ok {
		writeJSON(w, http.StatusOK, sc.postureRow(q.scope, q.id))
	}
}

// axisOf reads ?axis=, which must name an axis of the model.
func (sc scoped) axisOf(r *http.Request) (string, error) {
	axis := r.URL.Query().Get("axis")
	if axis == "" {
		return "", nil
	}
	for _, a := range sc.model.Axes {
		if a.ID == axis {
			return axis, nil
		}
	}
	return "", badParameter{"axis", "no axis of the model has the id " + axis}
}

// resultOf reads ?result=, which must be one of the seven results.
func resultOf(r *http.Request) (Result, error) {
	res := Result(r.URL.Query().Get("result"))
	if _, known := resultRank[res]; res != "" && !known {
		return "", badParameter{"result", "one of pass, fail, warn, na, waived, exempt, not-measured"}
	}
	return res, nil
}

// R2 GET /checks?axis=
func (d Deps) checks(w http.ResponseWriter, r *http.Request) {
	t, _, sc, ok := d.read(w, r)
	if !ok {
		return
	}
	axis, err := sc.axisOf(r)
	if err != nil {
		answer(w, err)
		return
	}
	var modes map[string]string
	if t.Modes != nil {
		modes = t.Modes()
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": sc.checkRows(axis, modes)})
}

// R3 GET /findings?check=&result=&axis=
func (d Deps) findings(w http.ResponseWriter, r *http.Request) {
	_, q, sc, ok := d.read(w, r)
	if !ok {
		return
	}
	axis, err := sc.axisOf(r)
	var res Result
	if err == nil {
		res, err = resultOf(r)
	}
	check := r.URL.Query().Get("check")
	if err == nil && check != "" && !sc.hasCheck(check) {
		err = badParameter{"check", "no check of the model has the id " + check}
	}
	if err != nil {
		answer(w, err)
		return
	}
	rows, keys := sc.findingRows(check, axis, res)
	from, to, next, err := page(keys, tagFindings, q.cursor, q.limit)
	if err != nil {
		answer(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows[from:to], "nextCursor": next})
}

func (sc scoped) hasCheck(id string) bool {
	for _, c := range sc.model.Checks {
		if c.ID == id {
			return true
		}
	}
	return false
}

// R4 GET /subjects?sort=<column>|-<column>&result=: a column of
// subjectSorts, ascending, or descending with "-" before it.
func (d Deps) subjects(w http.ResponseWriter, r *http.Request) {
	_, q, sc, ok := d.read(w, r)
	if !ok {
		return
	}
	sortBy := r.URL.Query().Get("sort")
	if sortBy == "" {
		sortBy = "score"
	}
	res, err := resultOf(r)
	if _, known := subjectSortValue(strings.TrimPrefix(sortBy, "-"), subjectRow{}); err == nil && !known {
		err = badParameter{"sort", "one of " + strings.Join(subjectSorts, ", ") + ", with - before it for the descending order"}
	}
	if err != nil {
		answer(w, err)
		return
	}
	rows, keys := sc.subjectRows(sortBy, res)
	from, to, next, err := page(keys, tagSubjects+"-"+sortBy, q.cursor, q.limit)
	if err != nil {
		answer(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows[from:to], "nextCursor": next})
}

// R5 GET /subjects/{cluster}/{namespace}/{kind}/{name}; the namespace of a
// cluster-scoped subject is ClusterScoped. decisions are those whose target
// holds the subject, as rows of route R8 (CMP-081).
func (d Deps) subject(w http.ResponseWriter, r *http.Request) {
	t, ok := d.target(w, r)
	if !ok {
		return
	}
	cluster, ns := chi.URLParam(r, "cluster"), chi.URLParam(r, "namespace")
	if ns == ClusterScoped {
		ns = ""
	}
	var row subjectRow
	var findings []findingRow
	var decided []any
	err := errScopeNotFound
	if cluster == t.Cluster {
		row, findings, decided, err = t.Model.subjectDetail(cluster, ns, chi.URLParam(r, "kind"), chi.URLParam(r, "name"))
	}
	if err != nil {
		answer(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"subject": row, "findings": findings, "decisions": decided})
}

// R12 GET /vulnerabilities?view=workloads|images|vulnerabilities&severity=&overdue=true
// (CMP-091): the vulnerabilities of the scope's workloads, read from the
// cached reports of the scanner and judged by rule V at the time of the
// request, a page of the rows of the view and the summary of the scope.
func (d Deps) vulnerabilities(w http.ResponseWriter, r *http.Request) {
	t, q, sc, ok := d.read(w, r)
	if !ok {
		return
	}
	vq, err := parseVulnQuery(r)
	if err != nil {
		answer(w, err)
		return
	}
	rows, keys, summary := sc.vulnerabilityRows(t.Model.reports(sc), vq, t.Model.now())
	from, to, next, err := page(keys, vulnTags[vq.view], q.cursor, q.limit)
	if err != nil {
		answer(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows[from:to], "nextCursor": next, "summary": summary})
}

// The views of route R14. The view continuity is added by CMP-113.
const (
	viewLocations = "locations"
	viewSchedules = "schedules"
)

// R14 GET /resilience?view=locations|schedules (CMP-111): the storage
// locations of the backup tool, or the backup schedules of rule B with
// their runs and the subjects of the scope each covers, all read from the
// cache and judged by rule B at the time of the request; and the summary
// of the scope, whatever the view. Not paged: a Sovereign has a handful of
// schedules and locations.
func (d Deps) resilience(w http.ResponseWriter, r *http.Request) {
	t, q, sc, ok := d.read(w, r)
	if !ok {
		return
	}
	view := r.URL.Query().Get("view")
	if view == "" {
		view = viewSchedules
	}
	if view != viewLocations && view != viewSchedules {
		answer(w, badParameter{"view", "one of locations, schedules"})
		return
	}
	if t.Model.store == nil {
		fail(w, http.StatusServiceUnavailable, "not-wired", "", "the read model has no cache to read the backup objects from")
		return
	}
	items, summary := sc.resilienceRows(storeSnapshot{store: t.Model.store, cluster: sc.cluster}, view, q.scope == ScopeSovereign, t.Model.now())
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "summary": summary})
}

// storeSnapshot reads one cluster of the read model's store as the
// snapshot the evaluators read.
type storeSnapshot struct {
	store   Lister
	cluster string
}

func (s storeSnapshot) List(kind string, sel labels.Selector) ([]*unstructured.Unstructured, error) {
	objs, _, err := s.store.List(s.cluster, kind, sel)
	return objs, err
}

// resilienceSummary is the summary of R14 over the scope.
type resilienceSummary struct {
	Subjects           int      `json:"subjects"`           // subjects whose backup-schedule-declared result is pass, fail, waived or exempt
	Declared           int      `json:"declared"`           // of those, the ones whose result is pass
	Recent             int      `json:"recent"`             // subjects whose backup-recent result is pass
	Schedules          int      `json:"schedules"`          // the schedules of the view schedules
	SchedulesFailing   int      `json:"schedulesFailing"`   // of those, the ones rule B fails: no success, a failed newest run, or too old (runs not read: not-measured, not counted)
	Locations          int      `json:"locations"`          // storage locations of the backup tool
	LocationsAvailable int      `json:"locationsAvailable"` // of those, the ones whose phase is Available
	Unread             []string `json:"unread"`             // registry kinds the cache does not hold: their definition has not arrived
}

type backupRunRow struct {
	Name     string `json:"name"`
	Phase    string `json:"phase"`
	Finished string `json:"finished,omitempty"`
}

type backupScheduleRow struct {
	Engine          string        `json:"engine"`
	Namespace       string        `json:"namespace"`
	Name            string        `json:"name"`
	Expression      string        `json:"expression"`
	Paused          bool          `json:"paused"`
	IntervalSeconds int64         `json:"intervalSeconds"`
	Result          string        `json:"result"`
	Message         string        `json:"message"`
	LastSuccess     *backupRunRow `json:"lastSuccess"`
	NewestRun       *backupRunRow `json:"newestRun"`
	Deadline        string        `json:"deadline,omitempty"`
	Subjects        int           `json:"subjects"`
}

type backupLocationRow struct {
	Namespace     string `json:"namespace"`
	Name          string `json:"name"`
	Provider      string `json:"provider"`
	Bucket        string `json:"bucket"`
	Default       bool   `json:"default"`
	Phase         string `json:"phase"`
	LastValidated string `json:"lastValidated,omitempty"`
}

// backupKinds maps the kind of a subject of rule B to its registry kind.
var backupKinds = map[string]string{"StatefulSet": "statefulset", "Deployment": "deployment", "Cluster": k8scache.KindCNPGCluster}

func runRow(r *evaluators.BackupRun) *backupRunRow {
	if r == nil {
		return nil
	}
	row := &backupRunRow{Name: r.Ref.Name, Phase: r.Phase}
	if !r.Finished.IsZero() {
		row.Finished = r.Finished.UTC().Format(time.RFC3339)
	}
	return row
}

// resilienceRows is route R14: the rows of the view and the summary of the
// scope. In the scope of the Sovereign every schedule is listed; in a
// narrower one only those that cover a subject of the scope.
func (sc scoped) resilienceRows(snap evaluators.Snapshot, view string, sovereign bool, now time.Time) ([]any, resilienceSummary) {
	sum := resilienceSummary{Unread: []string{}}
	declared, recent := -1, -1
	for i, c := range sc.model.Checks {
		switch c.ID {
		case evaluators.CheckBackupDeclared:
			declared = i
		case evaluators.CheckBackupRecent:
			recent = i
		}
	}
	for _, j := range sc.judged {
		if declared >= 0 && j.results[declared] != NA && j.results[declared] != NotMeasured {
			sum.Subjects++
			sum.Declared += one(j.results[declared] == Pass)
		}
		if recent >= 0 {
			sum.Recent += one(j.results[recent] == Pass)
		}
	}
	// The objects of the subjects of rule B in the scope.
	type subject struct {
		kind string
		obj  *unstructured.Unstructured
	}
	lists := map[string][]*unstructured.Unstructured{}
	var subjects []subject
	for _, s := range sc.subjects {
		kind := backupKinds[s.Key.Kind]
		if kind == "" {
			continue
		}
		if _, read := lists[kind]; !read {
			lists[kind], _ = snap.List(kind, labels.Everything())
		}
		for _, o := range lists[kind] {
			if o.GetNamespace() == s.Key.Namespace && o.GetName() == s.Key.Name && evaluators.BackupSubjectKind(o) == kind {
				subjects = append(subjects, subject{kind, o})
			}
		}
	}
	schedules, unread := evaluators.BackupSchedules(snap)
	sum.Unread = append(sum.Unread, unread...)
	for _, kind := range []string{k8scache.KindVeleroBackup, k8scache.KindCNPGBackup} {
		if _, err := snap.List(kind, labels.Everything()); err != nil {
			sum.Unread = append(sum.Unread, kind) // the runs: a schedule of that engine is not judged
		}
	}
	items := []any{}
	for _, s := range schedules {
		covered := 0
		for _, x := range subjects {
			covered += one(s.Covers(x.kind, x.obj))
		}
		if covered == 0 && !sovereign {
			continue
		}
		st := s.Judge(snap, now)
		sum.Schedules++
		sum.SchedulesFailing += one(st.Result == evaluators.ResultFail)
		result := string(st.Result)
		if st.Result == evaluators.ResultError {
			result = string(NotMeasured)
		}
		row := backupScheduleRow{Engine: s.Engine, Namespace: s.Namespace, Name: s.Name, Expression: s.Expression, Paused: s.Paused,
			IntervalSeconds: int64(st.Interval / time.Second), Result: result, Message: st.Message,
			LastSuccess: runRow(st.LastSuccess), NewestRun: runRow(st.Newest), Subjects: covered}
		if !st.Deadline.IsZero() {
			row.Deadline = st.Deadline.UTC().Format(time.RFC3339)
		}
		if view == viewSchedules {
			items = append(items, row)
		}
	}
	locations, err := snap.List(k8scache.KindVeleroBackupStorageLocation, labels.Everything())
	if err != nil {
		sum.Unread = append(sum.Unread, k8scache.KindVeleroBackupStorageLocation)
	}
	sort.Slice(locations, func(i, j int) bool {
		return locations[i].GetNamespace()+"/"+locations[i].GetName() < locations[j].GetNamespace()+"/"+locations[j].GetName()
	})
	for _, o := range locations {
		row := backupLocationRow{Namespace: o.GetNamespace(), Name: o.GetName()}
		row.Provider, _, _ = unstructured.NestedString(o.Object, "spec", "provider")
		row.Bucket, _, _ = unstructured.NestedString(o.Object, "spec", "objectStorage", "bucket")
		row.Default, _, _ = unstructured.NestedBool(o.Object, "spec", "default")
		row.Phase, _, _ = unstructured.NestedString(o.Object, "status", "phase")
		row.LastValidated, _, _ = unstructured.NestedString(o.Object, "status", "lastValidationTime")
		sum.Locations++
		sum.LocationsAvailable += one(row.Phase == "Available")
		if view == viewLocations {
			items = append(items, row)
		}
	}
	return items, sum
}

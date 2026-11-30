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

// Register registers the read routes R1 to R5, R12 and the stream R19 under
// BaseSovereign. None of them writes.
func Register(r chi.Router, d Deps) {
	r.Get(BaseSovereign+"/posture", d.posture)
	r.Get(BaseSovereign+"/checks", d.checks)
	r.Get(BaseSovereign+"/findings", d.findings)
	r.Get(BaseSovereign+"/subjects", d.subjects)
	r.Get(BaseSovereign+"/subjects/{cluster}/{namespace}/{kind}/{name}", d.subject)
	r.Get(BaseSovereign+"/vulnerabilities", d.vulnerabilities)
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

// subjectSorts maps ?sort= of route R4 to the tag of its listing.
var subjectSorts = map[string]string{"score": tagSubjectScore, "name": tagSubjectName, "fail": tagSubjectFail}

// R4 GET /subjects?sort=score|name|fail&result=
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
	if _, known := subjectSorts[sortBy]; err == nil && !known {
		err = badParameter{"sort", "one of score, name, fail"}
	}
	if err != nil {
		answer(w, err)
		return
	}
	rows, keys := sc.subjectRows(sortBy, res)
	from, to, next, err := page(keys, subjectSorts[sortBy], q.cursor, q.limit)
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

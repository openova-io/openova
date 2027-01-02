package compliance

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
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

// orgStreamLimit ends the stream of an Organization when Target gives no
// limit: the same as maxRelay of the Organization gateway's stream. The
// browser connects again, and OrgScopeGuard judges the person again.
const orgStreamLimit = 15 * time.Minute

// Target is what one request of the posture routes reads.
type Target struct {
	Cluster   string                   // the cluster the request's Sovereign id resolves to, as for every compliance route
	Model     *ReadModel               // the findings and models of every cluster
	Stream    *Stream                  // the frames of route R19
	Modes     func() map[string]string // the mode, enforce or audit, of each policy object of the cluster's engine, by name
	Heartbeat time.Duration            // the interval of the stream's ping comment
	OrgLimit  time.Duration            // the longest life of one connection to an Organization's stream
	Clusters  func() []string          // every cluster of the request's Sovereign the API holds: its regions (routes R1 to R4, R18 and the stream read them; R13 lists the others as not delivered); nil: the request's cluster only

	// ModesIn is Modes for any region of the request (R6, CMP-072); nil: none is read.
	ModesIn func(region string) map[string]string

	// BreakGlass is the break-glass uses of the console (R18, CMP-152); nil: the API reads no NATS.
	BreakGlass BreakGlassSource
}

// regions returns the regions of the request: its cluster first, then every
// other cluster of Clusters, in their order (CMP-150).
func (t Target) regions() []string {
	out := []string{t.Cluster}
	if t.Clusters != nil {
		for _, c := range t.Clusters() {
			if c != t.Cluster {
				out = append(out, c)
			}
		}
	}
	return out
}

// Deps is what the posture routes read. Target is called on every request,
// so the routes may be registered before the compliance aggregator is
// wired; false answers 503 not-wired.
type Deps struct {
	Target func(r *http.Request) (Target, bool)
	// Sovereign is the target with no request: the Sovereign itself, which the daily posture snapshot reads.
	Sovereign func() (Target, bool)

	// Snapshots is the daily posture snapshot of the history R16 and of R20 (CMP-131); nil: both answer 503.
	Snapshots *Snapshots

	// Org is the Organization of the request's session, false when the
	// session is not one of an Organization: the routes under
	// BaseOrganization answer for it only (RegisterOrg); nil: they answer 403.
	Org func(r *http.Request) (string, bool)
}

// Register registers the read routes R1 to R5, R12 to R16, the OSCAL export
// R17 (oscal.go), R18 and the stream R19 under BaseSovereign, and R20, which
// commits the posture snapshot of the day (snapshot.go). No other writes.
func Register(r chi.Router, d Deps) {
	r.Get(BaseSovereign+"/posture", d.posture)
	r.Get(BaseSovereign+"/checks", d.checks)
	r.Get(BaseSovereign+"/findings", d.findings)
	r.Get(BaseSovereign+"/subjects", d.subjects)
	r.Get(BaseSovereign+"/subjects/{cluster}/{namespace}/{kind}/{name}", d.subject)
	r.Get(BaseSovereign+"/vulnerabilities", d.vulnerabilities)
	r.Get(BaseSovereign+"/runtime", d.runtime)
	r.Get(BaseSovereign+"/resilience", d.resilience)
	r.Get(BaseSovereign+"/frameworks", d.frameworks)
	r.Get(BaseSovereign+"/frameworks/{fid}", d.framework)
	r.Get(BaseSovereign+"/clusters", d.clusters)
	r.Get(BaseSovereign+"/history", d.history)
	r.Get(BaseSovereign+"/export/oscal", d.oscal)
	r.Post(BaseSovereign+"/snapshot", d.snapshot)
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
	if t.OrgLimit <= 0 {
		t.OrgLimit = orgStreamLimit
	}
	return t, true
}

// query is the common query of the read routes.
type query struct {
	scope, id string
	region    string // "" for every region of the request
	limit     int
	cursor    string
}

// badParameter is a query parameter the route refuses with 400 invalid-parameter.
type badParameter struct{ parameter, detail string }

func (e badParameter) Error() string { return e.parameter + ": " + e.detail }

var scopes = map[string]bool{ScopeSovereign: true, ScopeOrganization: true, ScopeEnvironment: true, ScopeApplication: true, ScopeNamespace: true, ScopeWorkload: true}

// parseQuery reads scope, scopeId, region, limit and cursor. region may only
// name one of the regions the route reads.
func parseQuery(r *http.Request, regions []string) (query, error) {
	v := r.URL.Query()
	q := query{scope: v.Get("scope"), id: v.Get("scopeId"), region: v.Get("region"), limit: defaultLimit, cursor: v.Get("cursor")}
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
	if q.region != "" && !slices.Contains(regions, q.region) {
		if len(regions) == 1 {
			return q, badParameter{"region", "this route reads the cluster " + regions[0] + " only"}
		}
		return q, badParameter{"region", "one of the regions " + strings.Join(regions, ", ")}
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
	var left regionError
	switch {
	case errors.As(err, &bad):
		fail(w, http.StatusBadRequest, "invalid-parameter", bad.parameter, bad.detail)
	case errors.As(err, &left):
		fail(w, http.StatusServiceUnavailable, "region-"+left.State, "region", "Region "+left.Cluster+": "+left.Reason)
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
	q, err := parseQuery(r, []string{t.Cluster})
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
	_, q, iv, ok := d.readRegions(w, r)
	if !ok {
		return
	}
	row := iv.postureRow(q.scope, q.id)
	if OrganizationOf(r.Context()) != "" {
		// The Sovereign's axis values are scored over every Organization's
		// subjects: an Organization reads its own figures only.
		row.Comparison = map[string]*int{}
	}
	writeJSON(w, http.StatusOK, row)
}

// readRegions parses the common query and returns the scope over the
// regions in view: every region of the request, or the one ?region= names
// (routes R1 to R4, CMP-150).
func (d Deps) readRegions(w http.ResponseWriter, r *http.Request) (Target, query, inView, bool) {
	t, ok := d.target(w, r)
	if !ok {
		return t, query{}, inView{}, false
	}
	regions := t.regions()
	q, err := parseQuery(r, regions)
	var iv inView
	if err == nil {
		iv, err = t.Model.inView(regions, q.region, q.scope, q.id)
	}
	if err != nil {
		answer(w, err)
		return t, q, iv, false
	}
	return t, q, iv, true
}

// axisParam reads ?axis=, which must name an axis of a model in the figures
// (inView.holds): their union, or the filtered region's model.
func axisParam(iv inView, r *http.Request) (string, error) {
	axis := r.URL.Query().Get("axis")
	if axis == "" || iv.holds(holdsAxis, axis) {
		return axis, nil
	}
	return "", badParameter{"axis", "no axis of the model of a region in view has the id " + axis}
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
	t, _, iv, ok := d.readRegions(w, r)
	if !ok {
		return
	}
	axis, err := axisParam(iv, r)
	if err != nil {
		answer(w, err)
		return
	}
	var modes map[string]string
	if t.Modes != nil {
		modes = t.Modes()
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": iv.checkRows(axis, modes, t.Cluster), "regions": iv.regions})
}

// R3 GET /findings?check=&result=&axis=
func (d Deps) findings(w http.ResponseWriter, r *http.Request) {
	_, q, iv, ok := d.readRegions(w, r)
	if !ok {
		return
	}
	axis, err := axisParam(iv, r)
	var res Result
	if err == nil {
		res, err = resultOf(r)
	}
	check := r.URL.Query().Get("check")
	if err == nil && check != "" && !iv.holds(holdsCheck, check) {
		err = badParameter{"check", "no check of the model of a region in view has the id " + check}
	}
	if err != nil {
		answer(w, err)
		return
	}
	rows, keys := iv.findingRows(check, axis, res)
	from, to, next, err := page(keys, tagFindings, q.cursor, q.limit)
	if err != nil {
		answer(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows[from:to], "nextCursor": next, "regions": iv.regions})
}

// R4 GET /subjects?sort=<column>|-<column>&result=: a column of
// subjectSorts, ascending, or descending with "-" before it.
func (d Deps) subjects(w http.ResponseWriter, r *http.Request) {
	_, q, iv, ok := d.readRegions(w, r)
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
	rows, keys := iv.subjectRows(sortBy, res)
	from, to, next, err := page(keys, tagSubjects+"-"+sortBy, q.cursor, q.limit)
	if err != nil {
		answer(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rows[from:to], "nextCursor": next, "regions": iv.regions})
}

// R5 GET /subjects/{cluster}/{namespace}/{kind}/{name}; the namespace of a
// cluster-scoped subject is ClusterScoped. decisions are those whose target
// holds the subject, as rows of route R8 (CMP-081). The cluster is a region
// of the request; one whose findings are not delivered answers its reason.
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
	if slices.Contains(t.regions(), cluster) {
		if a := t.Model.Region(cluster); a.State != RegionDelivered {
			err = regionErr(a)
		} else {
			row, findings, decided, err = t.Model.subjectDetail(cluster, ns, chi.URLParam(r, "kind"), chi.URLParam(r, "name"))
		}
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

// The views of route R14: the storage locations and the schedules of the
// backup tool (CMP-111), and the Continuums with their groups (CMP-113).
const (
	viewLocations  = "locations"
	viewSchedules  = "schedules"
	viewContinuity = "continuity"
)

// R14 GET /resilience?view=locations|schedules|continuity (CMP-111,
// CMP-113): the storage locations of the backup tool; or the backup
// schedules of rule B with their runs and the subjects of the scope each
// covers, judged by rule B at the time of the request; or the Continuums
// of the scope with the state their controller wrote, each judged by rule C
// as check continuity-healthy judges it. All are read from the cache of the
// scope's cluster; the summary of the scope comes whatever the view. Not
// paged: a Sovereign has a handful of schedules, locations and Continuums.
func (d Deps) resilience(w http.ResponseWriter, r *http.Request) {
	t, q, sc, ok := d.read(w, r)
	if !ok {
		return
	}
	view := r.URL.Query().Get("view")
	if view == "" {
		view = viewSchedules
	}
	if view != viewLocations && view != viewSchedules && view != viewContinuity {
		answer(w, badParameter{"view", "one of locations, schedules, continuity"})
		return
	}
	if t.Model.store == nil {
		fail(w, http.StatusServiceUnavailable, "not-wired", "", "the read model has no cache to read the backup and continuity objects from")
		return
	}
	items, summary := sc.resilienceRows(storeSnapshot{store: t.Model.store, cluster: sc.cluster}, view, q.scope == ScopeSovereign, t.Model.now())
	if OrganizationOf(r.Context()) != "" {
		orgLocations(items)
	}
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
	Continuums         int      `json:"continuums"`         // the Continuums of the view continuity
	Groups             int      `json:"groups"`             // their transition groups (a Continuum with no group stated is a group of its own)
	GroupsHealthy      int      `json:"groupsHealthy"`      // of those, the ones every member of which rule C passes
	GroupsFailing      int      `json:"groupsFailing"`      // of those, the ones a member of which rule C fails
	Unread             []string `json:"unread"`             // registry kinds the cache does not hold: their definition has not arrived
	ContinuityUnread   []string `json:"continuityUnread"`   // the Continuum kind when the cache does not hold it; apart from unread, which counts only the backup tool
}

// continuityTransitionRow is the transition a Continuum's controller
// reports: the outcome and the sentence of its group, and the move in
// progress or last concluded when it keeps a record of one.
type continuityTransitionRow struct {
	ID        string `json:"id,omitempty"`
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	StartedAt string `json:"startedAt,omitempty"`
	// LossMode is the boolean status.transition.lossMode the controller
	// writes: the region of the old Primary was lost and the move promotes
	// without a demotion token.
	LossMode bool   `json:"lossMode"`
	Outcome  string `json:"outcome,omitempty"`
	Message  string `json:"message,omitempty"`
}

// continuityRow is one Continuum of the view continuity: what its spec
// declares, what its controller wrote in its status, and rule C on it.
type continuityRow struct {
	Namespace            string                  `json:"namespace"`
	Name                 string                  `json:"name"`
	Application          string                  `json:"application"` // "<namespace>/<name>" of the Application it governs; "" when its ref names none
	Group                string                  `json:"group"`       // status.transition.group; "<namespace>/<name>" when none is stated
	Regions              []string                `json:"regions"`
	PrimaryRegion        string                  `json:"primaryRegion"`        // the committed Primary; "" when none is committed
	DesiredPrimaryRegion string                  `json:"desiredPrimaryRegion"` // status.desiredPrimaryRegion; spec.desiredPrimaryRegion only when the status names none
	Phase                string                  `json:"phase"`
	Converged            bool                    `json:"converged"` // status.converged; false when the status names no desired Primary
	LeaseHolder          string                  `json:"leaseHolder"`
	Transition           continuityTransitionRow `json:"transition"`
	Result               string                  `json:"result"`
	Message              string                  `json:"message"`
}

// continuityRows is the view continuity: the Continuums of the scope,
// sorted by namespace and name, with the count of their groups. In the scope
// of the Sovereign every Continuum is listed; in a narrower one only those
// that govern an Application of a subject of the scope (the Application
// subject itself, or a workload of the Application, in its namespace).
func (sc scoped) continuityRows(snap evaluators.Snapshot, sovereign bool, sum *resilienceSummary) []continuityRow {
	all, err := snap.List("continuum", labels.Everything())
	if err != nil {
		sum.ContinuityUnread = append(sum.ContinuityUnread, "continuum")
		return []continuityRow{}
	}
	governs := func(ns, app string) bool {
		for _, s := range sc.subjects {
			if s.Key.Namespace == ns && (s.Key.Kind == "Application" && s.Key.Name == app || s.Application == app) {
				return true
			}
		}
		return false
	}
	rows := []continuityRow{}
	for _, cr := range all {
		ns, app, ok := evaluators.ContinuumApplication(cr)
		if !sovereign && (!ok || !governs(ns, app)) {
			continue
		}
		row := continuityRow{Namespace: cr.GetNamespace(), Name: cr.GetName(), Regions: []string{}}
		if ok {
			row.Application = ns + "/" + app
		}
		if regions, _, _ := unstructured.NestedStringSlice(cr.Object, "spec", "regions"); regions != nil {
			row.Regions = regions
		}
		p := evaluators.ContinuumPrimaries(cr)
		row.PrimaryRegion, row.DesiredPrimaryRegion, row.Converged = p.Committed, p.Desired, p.Converged
		row.Phase, _, _ = unstructured.NestedString(cr.Object, "status", "phase")
		row.LeaseHolder, _, _ = unstructured.NestedString(cr.Object, "status", "leaseHolder")
		tr := &row.Transition
		for field, into := range map[string]*string{"group": &row.Group, "id": &tr.ID, "from": &tr.From, "to": &tr.To,
			"startedAt": &tr.StartedAt, "outcome": &tr.Outcome, "message": &tr.Message} {
			*into, _, _ = unstructured.NestedString(cr.Object, "status", "transition", field)
		}
		tr.LossMode, _, _ = unstructured.NestedBool(cr.Object, "status", "transition", "lossMode")
		if row.Group == "" {
			row.Group = row.Namespace + "/" + row.Name
		}
		result, message := evaluators.ContinuityVerdict(cr)
		row.Result, row.Message = string(result), message
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Namespace != rows[j].Namespace {
			return rows[i].Namespace < rows[j].Namespace
		}
		return rows[i].Name < rows[j].Name
	})
	worst := map[string]string{}
	for _, row := range rows {
		sum.Continuums++
		switch had, seen := worst[row.Group]; {
		case !seen, row.Result == string(evaluators.ResultFail), row.Result == string(evaluators.ResultWarn) && had == string(evaluators.ResultPass):
			worst[row.Group] = row.Result
		}
	}
	for _, result := range worst {
		sum.Groups++
		sum.GroupsHealthy += one(result == string(evaluators.ResultPass))
		sum.GroupsFailing += one(result == string(evaluators.ResultFail))
	}
	return rows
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
// scope. In the scope of the Sovereign every schedule and every Continuum is
// listed; in a narrower one only the schedules that cover a subject of the
// scope and the Continuums that govern an Application of the scope.
func (sc scoped) resilienceRows(snap evaluators.Snapshot, view string, sovereign bool, now time.Time) ([]any, resilienceSummary) {
	sum := resilienceSummary{Unread: []string{}, ContinuityUnread: []string{}}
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
	for _, row := range sc.continuityRows(snap, sovereign, &sum) {
		if view == viewContinuity {
			items = append(items, row)
		}
	}
	return items, sum
}

// Rule R and route R13 (CMP-101). A runtime finding is the aggregate of the
// events of one rule of the runtime sensor on one subject, the top owner of
// the Pod the event names. The sensor's side-car publishes to the NATS of its
// own region and the API reads the NATS of its own region only, so every
// event is attributed to the cluster the API holds as its own (the source's
// Cluster), and every other cluster has no runtime data: route R13 lists it
// as not delivered, and the measure runtime-clean leaves its workloads out.
//
// The runtime answer of a workload of that cluster has three states: the
// number of its open findings; not reporting, when the sensor sent no event
// in 24 hours; and not known, while the source does not know its findings
// (Unknown) or while its namespace holds an open finding on a Pod the cluster
// cache did not hold (Unattributed), whose workload may be any of the
// namespace. A view never reads clean from an answer it does not have.

// The reasons of a runtime-clean measure with no value.
const (
	ReasonRuntimeNotDelivered = "Runtime detections are not delivered from the regions in view"
	ReasonRuntimeSilent       = "The runtime sensor has not reported in 24 hours"
	ReasonRuntimeNotKnown     = "Runtime detections are not known now" // and the source's reason
	ReasonRuntimeUnattributed = "Runtime detections are not known for this namespace: an open finding is on a Pod the cluster cache does not hold"
)

// RuntimeSilentAfter is how long the sensor may send no event, its periodic
// metrics event included, before it is not reporting.
const RuntimeSilentAfter = 24 * time.Hour

// RuntimeCheckPrefix starts the check of a waiver of a runtime finding:
// runtime/<rule name>.
const RuntimeCheckPrefix = "runtime/"

// RuntimeLastEvents is how many of the newest events a finding keeps.
const RuntimeLastEvents = 10

// The states of a runtime finding of route R13.
const (
	RuntimeOpen     = "open"
	RuntimeExpected = "expected"
)

// RuntimeEventRow is one event of a runtime finding: the kept fields the row shows.
type RuntimeEventRow struct {
	Time     time.Time `json:"time"`
	ProcName string    `json:"procName"`
	EvtType  string    `json:"evtType"`
	FdName   string    `json:"fdName"`
}

// RuntimeFinding is the aggregate of the events of one rule on one subject.
type RuntimeFinding struct {
	Subject   SubjectKey
	Rule      string
	Priority  string // the highest priority of its events, one of Priorities
	RunsAs    string // the user of its newest event
	Events    int
	FirstSeen time.Time
	LastSeen  time.Time
	Last      []RuntimeEventRow // the newest events, newest first, at most RuntimeLastEvents
	// Unattributed: Subject is the Pod the events name, which the cluster
	// cache did not hold, so its workload is not known.
	Unattributed bool
}

// RuntimeSource is the read model of rule R: the findings of the one cluster
// whose detections reach the API, and the time of the newest event the sensor
// sent, its periodic metrics event included (zero when none arrived). Unknown
// is why it does not know the findings now ("" when it does); it then keeps
// those it knew last, and Findings is nil when it never knew any.
type RuntimeSource interface {
	Cluster() string
	Findings() []RuntimeFinding
	LastEvent() time.Time
	Unknown() string
}

// RuntimeFrom makes src the source of rule R, and returns rm.
func (rm *ReadModel) RuntimeFrom(src RuntimeSource) *ReadModel {
	rm.runtime = src
	return rm
}

// runtimeView is rule R for one view of the read model: the findings the
// source holds now, judged by the view's model and waivers.
type runtimeView struct {
	cluster  string        // the cluster whose detections reach the API; "" without a source
	rules    *RuntimeRules // the runtime block of the view's model; nil: no finding is judged
	findings []RuntimeFinding
	state    []string // the state of each finding: open, expected, or "" when closed or below the minimum priority
	open     map[SubjectKey]int
	last     time.Time
	now      time.Time
	unknown  string          // the source's Unknown
	blind    map[string]bool // <cluster>/<namespace> of each open unattributed finding
}

func (rm *ReadModel) runtimeOf(m *Model, covers Covers) runtimeView {
	rv := runtimeView{now: rm.now(), open: map[SubjectKey]int{}, blind: map[string]bool{}}
	if rm.runtime == nil {
		return rv
	}
	if m != nil {
		rv.rules = m.Runtime
	}
	rv.cluster, rv.findings, rv.last, rv.unknown = rm.runtime.Cluster(), rm.runtime.Findings(), rm.runtime.LastEvent(), rm.runtime.Unknown()
	for _, f := range rv.findings {
		st := ""
		if rv.rules != nil {
			st = RuntimeState(f, rv.rules, covers, rv.now)
		}
		rv.state = append(rv.state, st)
		switch {
		case st == RuntimeOpen && f.Unattributed:
			rv.blind[f.Subject.Cluster+"/"+f.Subject.Namespace] = true
		case st == RuntimeOpen:
			rv.open[f.Subject]++
		}
	}
	return rv
}

// RuntimeState is the state of a finding by rule R: open until rules.OpenDays
// pass with no event, expected while an active waiver of runtime/<rule>
// covers its subject, "" when it is closed or its priority is below
// rules.MinPriority.
func RuntimeState(f RuntimeFinding, rules *RuntimeRules, covers Covers, now time.Time) string {
	rank := PriorityRank(f.Priority)
	switch {
	case rank < 0 || rank > PriorityRank(rules.MinPriority), !now.Before(f.LastSeen.AddDate(0, 0, rules.OpenDays)):
		return ""
	case covers != nil && covers(f.Subject, RuntimeCheckPrefix+f.Rule) == Waived:
		return RuntimeExpected
	}
	return RuntimeOpen
}

func (rv runtimeView) reporting() bool {
	return !rv.last.IsZero() && rv.now.Sub(rv.last) < RuntimeSilentAfter
}

// of is the runtime answer of the subject: the number of its open findings;
// or nil and the reason there is none: its cluster is not the one whose
// detections reach the API or the model has no runtime block (not
// delivered), the source does not know its findings now, or its namespace
// holds an open unattributed finding and the subject is a workload.
func (rv runtimeView) of(k SubjectKey) (*int, string) {
	switch {
	case rv.cluster == "" || k.Cluster != rv.cluster || rv.rules == nil:
		return nil, ReasonRuntimeNotDelivered
	case rv.unknown != "":
		return nil, ReasonRuntimeNotKnown + ": " + rv.unknown
	case rv.blind[k.Cluster+"/"+k.Namespace] && scannedKinds[k.Kind]:
		return nil, ReasonRuntimeUnattributed
	}
	n := rv.open[k]
	return &n, ""
}

// clean is the measure runtime-clean, counted over the workloads of the
// subjects whose cluster is the one whose detections reach the API:
// 100 * (workloads with no open finding) / (workloads counted). A workload
// whose answer is not known makes it not known.
func (rv runtimeView) clean(subjects []Subject) (*int, string) {
	if rv.cluster != "" && rv.rules == nil {
		return nil, "" // a model with no runtime block judges no finding: the axis naText
	}
	counted, clean, unknown := 0, 0, ""
	for _, s := range subjects {
		if !scannedKinds[s.Key.Kind] {
			continue
		}
		switch n, reason := rv.of(s.Key); {
		case n != nil:
			counted++
			clean += one(*n == 0)
		case reason != ReasonRuntimeNotDelivered && unknown == "":
			unknown = reason
		}
	}
	switch {
	case unknown != "":
		return nil, unknown
	case counted == 0:
		return nil, ReasonRuntimeNotDelivered
	case !rv.reporting():
		return nil, ReasonRuntimeSilent
	}
	v := 100 * clean / counted
	return &v, ""
}

// measure is the Measure of the view: rule R's runtime-clean and the
// memory-efficiency of the usage read (CMP-170).
func (v view) measure(name string, subjects []Subject) MeasureValue {
	switch name {
	case MeasureRuntimeClean:
		val, reason := v.runtime.clean(subjects)
		return MeasureValue{Value: val, Reason: reason}
	case MeasureMemoryEfficiency:
		return v.usage.efficiency(subjects)
	}
	return MeasureValue{}
}

// runtimeRow is one finding of route R13.
type runtimeRow struct {
	Rule         string            `json:"rule"`
	Priority     string            `json:"priority"`
	Subject      subjectRef        `json:"subject"`
	Organization string            `json:"organization"`
	RunsAs       string            `json:"runsAs"`
	Events       int               `json:"events"`
	FirstSeen    time.Time         `json:"firstSeen"`
	LastSeen     time.Time         `json:"lastSeen"`
	State        string            `json:"state"`
	Last         []RuntimeEventRow `json:"last"`
	Unattributed bool              `json:"unattributed"` // the subject is the Pod, whose workload is not known
}

// runtimeSensor is the sensor block of route R13.
type runtimeSensor struct {
	Reporting bool       `json:"reporting"`
	LastEvent *time.Time `json:"lastEvent"` // null when no event arrived
}

// R13 GET /runtime?state=open|expected: the runtime findings of the scope
// whose state is open or expected (only the state given, when given), the
// highest priority first, then the newest; the sensor's last event; and every
// cluster of the API other than the one whose detections reach it, as not
// delivered. Not paged: one row per rule and workload. known is false, with
// the reason, while the source does not know the findings: the rows are those
// it knew last, and items is null when it never knew any.
func (d Deps) runtime(w http.ResponseWriter, r *http.Request) {
	t, ok := d.target(w, r)
	if !ok {
		return
	}
	q, err := parseQuery(r, []string{t.Cluster})
	state := r.URL.Query().Get("state")
	if err == nil && state != "" && state != RuntimeOpen && state != RuntimeExpected {
		err = badParameter{"state", "one of open, expected"}
	}
	m := t.Model.Model(t.Cluster)
	if err == nil && m == nil {
		err = errModelNotLoaded
	}
	if err != nil {
		answer(w, err)
		return
	}
	if m.Runtime == nil {
		fail(w, http.StatusServiceUnavailable, "model-not-loaded", "", "the model of the cluster has no runtime block")
		return
	}
	rv := t.Model.runtimeOf(m, t.Model.coversOf(t.Cluster))
	// An unattributed finding has no scope of its own: it is listed in every
	// scope that holds a workload of its namespace, whose answer it makes not
	// known (runtimeView.of).
	// For an Organization, only a namespace all of whose workloads are its
	// own: one it shares names another Organization's workloads (CMP-141).
	blind := map[string]bool{}
	org, shared := OrganizationOf(r.Context()), map[string]bool{}
	for _, s := range t.Model.subjectsOf(t.Cluster) {
		ns := s.Key.Cluster + "/" + s.Key.Namespace
		if !scannedKinds[s.Key.Kind] || !inScope(s, q.scope, q.id) || blind[ns] || shared[ns] {
			continue
		}
		if org != "" && !inside(t, org, ScopeRef{ScopeNamespace, ns}) {
			shared[ns] = true
			continue
		}
		blind[ns] = true
	}
	items := []runtimeRow{}
	for i, f := range rv.findings {
		st := rv.state[i]
		if st == "" || state != "" && st != state {
			continue
		}
		s := Subject{Key: f.Subject}
		if t.Model.resolver != nil && !f.Unattributed {
			s = t.Model.resolver.Subject(f.Subject)
		}
		if q.scope != ScopeSovereign && !inScope(s, q.scope, q.id) && (!f.Unattributed || !blind[f.Subject.Cluster+"/"+f.Subject.Namespace]) {
			continue
		}
		items = append(items, runtimeRow{Rule: f.Rule, Priority: f.Priority, Subject: subjectRef(f.Subject), Organization: s.Organization,
			RunsAs: f.RunsAs, Events: f.Events, FirstSeen: f.FirstSeen.UTC(), LastSeen: f.LastSeen.UTC(), State: st, Last: append([]RuntimeEventRow{}, f.Last...), Unattributed: f.Unattributed})
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if ra, rb := PriorityRank(a.Priority), PriorityRank(b.Priority); ra != rb {
			return ra < rb
		}
		if !a.LastSeen.Equal(b.LastSeen) {
			return a.LastSeen.After(b.LastSeen)
		}
		return sortKey(SubjectKey(a.Subject))+"\x00"+a.Rule < sortKey(SubjectKey(b.Subject))+"\x00"+b.Rule
	})
	sensor := runtimeSensor{Reporting: rv.reporting()}
	if !rv.last.IsZero() {
		last := rv.last.UTC()
		sensor.LastEvent = &last
	}
	notDelivered := []string{}
	clusters := []string{t.Cluster}
	if t.Clusters != nil {
		clusters = t.Clusters()
	}
	for _, c := range clusters {
		if c != rv.cluster {
			notDelivered = append(notDelivered, c)
		}
	}
	sort.Strings(notDelivered)
	var list any = items
	if rv.unknown != "" && rv.findings == nil {
		list = nil // never an empty list for findings that are not known
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": list, "known": rv.unknown == "", "reason": rv.unknown, "sensor": sensor, "notDelivered": notDelivered})
}

// Numbers returns the weighted numerator and denominator of the axes of p.
func (p Posture) Numbers() (num, den int) {
	for _, a := range p.Axes {
		num += a.Num
		den += a.Den
	}
	return num, den
}

// The states of an access signal of route R18 (CMP-155). The signals are
// counted from the access kinds of bp-guacamole in the cache of the region and
// are shown beside it, never scored: no check, finding or axis reads them.
const (
	AccessCounted      = "counted"       // the cache holds the kind; the count is the number
	AccessNotInstalled = "not-installed" // the region serves no such kind; there is nothing to count
	AccessNotKnown     = "not-known"     // the count cannot be read; the reason says why
)

// ReasonAccessNotHeld is the reason of a signal whose kind the region serves
// while the cache does not hold it yet; it ends with the kind.
const ReasonAccessNotHeld = "The region serves the kind and the cache does not hold it yet"

// AccessCount is one access signal of a region: a number when it is counted,
// null with the reason otherwise.
type AccessCount struct {
	State  string `json:"state"`
	Count  *int   `json:"count"`
	Reason string `json:"reason"`
}

// AccessAnswer is the access signals of one region: the grants active now,
// the targets whose policy requires no approval, and the findings of session
// reviews that carry no disposition.
type AccessAnswer struct {
	GrantsActive       AccessCount `json:"grantsActive"`
	TargetsNoApproval  AccessCount `json:"targetsNoApproval"`
	FindingsUndisposed AccessCount `json:"findingsUndisposed"`
}

// access answers the access signals of the cluster at now; sync and held are
// those of rm.sync.
func (rm *ReadModel) access(cluster string, sync map[string]bool, held bool, now time.Time) AccessAnswer {
	one := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	return AccessAnswer{
		GrantsActive: rm.accessCount(cluster, k8scache.KindAccessGrant, sync, held, func(o *unstructured.Unstructured) int {
			return one(grantActive(o, now))
		}),
		TargetsNoApproval: rm.accessCount(cluster, k8scache.KindAccessTarget, sync, held, func(o *unstructured.Unstructured) int {
			required, found, err := unstructured.NestedBool(o.Object, "spec", "policy", "approval", "required")
			return one(found && err == nil && !required) // absent, approval is required: the default of the kind
		}),
		FindingsUndisposed: rm.accessCount(cluster, k8scache.KindAccessSession, sync, held, func(o *unstructured.Unstructured) int {
			findings, _, _ := unstructured.NestedSlice(o.Object, "status", "review", "findings")
			n := 0
			for _, f := range findings {
				if m, ok := f.(map[string]any); ok && m["disposition"] == nil {
					n++
				}
			}
			return n
		}),
	}
}

// grantActive reports whether grant o is active at now: its controller marks
// it Active, it is not suspended, and now lies in its window.
func grantActive(o *unstructured.Unstructured, now time.Time) bool {
	phase, _, _ := unstructured.NestedString(o.Object, "status", "phase")
	suspended, _, _ := unstructured.NestedBool(o.Object, "spec", "suspended")
	from, _, _ := unstructured.NestedString(o.Object, "spec", "window", "notBefore")
	to, _, _ := unstructured.NestedString(o.Object, "spec", "window", "notAfter")
	start, errStart := time.Parse(time.RFC3339, from)
	end, errEnd := time.Parse(time.RFC3339, to)
	return phase == "Active" && !suspended && errStart == nil && errEnd == nil && !now.Before(start) && now.Before(end)
}

// accessCount sums per over the objects of kind in the cache of the cluster.
// The definitions of the region decide first. k8scache.Factory stops no
// informer and clears no listed mark when a definition is deleted (the
// Blueprint uninstalled): its cache goes on answering the kind, marked listed,
// with what the informer last held, until the API restarts. So a kind that no
// definition in the region serves is not installed, whatever the cache holds.
// A kind a definition serves is counted when the cache lists it and, in a
// cache that reports its lists, has marked it listed: such a cache answers the
// objects of a kind before its first list ends and marks it only then. It is
// not known when the definitions are not read, when the cache does not hold
// the kind or has not listed it, and in a region whose cache is not read.
func (rm *ReadModel) accessCount(cluster, kind string, sync map[string]bool, held bool, per func(*unstructured.Unstructured) int) AccessCount {
	unknown := func(reason string) AccessCount { return AccessCount{State: AccessNotKnown, Reason: reason} }
	switch {
	case rm.store == nil:
		return unknown(ReasonNoStore)
	case !held:
		return unknown(ReasonRegionNoCache)
	case sync != nil && !sync[k8scache.KindCustomResourceDefinition]:
		return unknown(ReasonRegionNotListed + ": " + k8scache.KindCustomResourceDefinition)
	}
	served, err := rm.serves(cluster, kind)
	switch {
	case err != nil:
		return unknown(k8scache.KindCustomResourceDefinition + ": " + err.Error())
	case !served:
		return AccessCount{State: AccessNotInstalled, Reason: kind + " " + ReasonProducerAbsent}
	}
	objs, _, err := rm.store.List(cluster, kind, labels.Everything())
	listed, started := sync[kind]
	switch {
	case err != nil && started:
		return unknown(kind + ": " + err.Error())
	case err != nil:
		return unknown(ReasonAccessNotHeld + ": " + kind)
	case sync != nil && !listed:
		return unknown(ReasonRegionNotListed + ": " + kind)
	}
	n := 0
	for _, o := range objs {
		n += per(o)
	}
	return AccessCount{State: AccessCounted, Count: &n}
}

// serves reports whether a definition in the cache of the cluster serves kind
// at the group, resource and version the API reads it by.
func (rm *ReadModel) serves(cluster, kind string) (bool, error) {
	i := slices.IndexFunc(k8scache.DefaultKinds, func(k k8scache.Kind) bool { return k.Name == kind })
	if i < 0 {
		return false, errors.New("the API registers no kind " + kind)
	}
	gvr := k8scache.DefaultKinds[i].GVR
	defs, _, err := rm.store.List(cluster, k8scache.KindCustomResourceDefinition, labels.Everything())
	if err != nil {
		return false, err
	}
	for _, d := range defs {
		group, _, _ := unstructured.NestedString(d.Object, "spec", "group")
		plural, _, _ := unstructured.NestedString(d.Object, "spec", "names", "plural")
		versions, _, _ := unstructured.NestedSlice(d.Object, "spec", "versions")
		for _, v := range versions {
			if m, ok := v.(map[string]any); ok && group == gvr.Group && plural == gvr.Resource && m["name"] == gvr.Version && m["served"] == true {
				return true, nil
			}
		}
	}
	return false, nil
}

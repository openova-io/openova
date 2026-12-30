package compliance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

const snapFQDN = "s.example.test"

// snapRig is the posture fixture with the snapshots over a fake Git, at the instant now.
type snapRig struct {
	rm      *ReadModel
	git     *fake.Writer
	snaps   *Snapshots
	now     time.Time
	commits map[string]int // CommitOf calls by path
	puts    map[string]int // putSnapshot writes by path
	asked   *Target        // the target the request's id resolves to; nil: target()
	wired   bool
	regions []string // the regions of the Sovereign; nil: c alone
}

func newSnapRig(t *testing.T, withModel bool) *snapRig {
	t.Helper()
	g := fake.New()
	t.Cleanup(g.Close)
	r := &snapRig{rm: postureFixture(t, withModel), git: g, now: time.Date(2026, 12, 7, 9, 30, 0, 0, time.UTC), commits: map[string]int{}, puts: map[string]int{}, wired: true}
	r.snaps = &Snapshots{Git: g, FQDN: snapFQDN, Now: func() time.Time { return r.now },
		Sovereign: func() (Target, bool) { return r.target(), r.wired },
		// As Gitea: the newest commit of the library that changed the file,
		// else one per write of putSnapshot, which commits as another writer.
		CommitOf: func(_ context.Context, path string) (string, error) {
			r.commits[path]++
			cs := r.git.Commits()
			for i := len(cs) - 1; i >= 0; i-- {
				if slices.Contains(cs[i].Paths, path) {
					return cs[i].SHA, nil
				}
			}
			return fmt.Sprintf("sha-%s-%d", path[strings.LastIndex(path, "/")+1:], r.puts[path]), nil
		}}
	return r
}

func (r *snapRig) target() Target {
	t := Target{Cluster: "c", Model: r.rm, Stream: NewStream(4)}
	if r.regions != nil {
		t.Clusters = func() []string { return r.regions }
	}
	return t
}

var (
	c2api  = SubjectKey{Cluster: "c2", Namespace: "acme", Kind: "Deployment", Name: "api"}
	c2cart = SubjectKey{Cluster: "c2", Namespace: "shop", Kind: "Deployment", Name: "cart"}
)

// newTwoRegionRig is the rig with a second region, c2, delivered with
// testModel: its Deployment api is the Application acme/api of the
// Environment acme-prod, and cart the Application shop/cart of the
// Organization shop, which c2 alone holds.
func newTwoRegionRig(t *testing.T) *snapRig {
	r := newSnapRig(t, true)
	r.regions = []string{"c", "c2"}
	res := r.rm.resolver.(factsResolver)
	res[c2api] = Subject{Key: c2api, Organization: "acme", Environment: "acme-prod", EnvironmentType: "prod", Application: "api", Exposure: "production"}
	res[c2cart] = Subject{Key: c2cart, Organization: "shop", Environment: "shop-dev", EnvironmentType: "dev", Application: "cart", Exposure: "production"}
	r.rm.models["c2"] = testModel()
	return r
}

// reportC2 sets the findings of c2's report r2.
func (r *snapRig) reportC2(typ k8scache.EventType, fs ...Finding) {
	r.rm.adapters["report"].(fakeAdapter).by["r2"] = fs
	ev := report("r2", typ)
	ev.Cluster = "c2"
	r.rm.Apply(ev)
}

// noRepo is a Git server that holds no fleet repository.
type noRepo struct{ *fake.Writer }

func (noRepo) Commit(context.Context, gitwrite.Change) (gitwrite.Result, error) {
	return gitwrite.Result{}, fmt.Errorf("%w: repository %s/%s", gitwrite.ErrNotFound, FleetRepo.Owner, FleetRepo.Name)
}

func (noRepo) List(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]gitwrite.Entry, error) {
	return nil, fmt.Errorf("%w: repository %s/%s", gitwrite.ErrNotFound, FleetRepo.Owner, FleetRepo.Name)
}

// do answers one request of the routes, with the session claims (nil: none).
func (r *snapRig) do(t *testing.T, method, path string, claims *auth.Claims) (int, map[string]any) {
	t.Helper()
	rt := chi.NewRouter()
	Register(rt, Deps{Snapshots: r.snaps, Target: func(*http.Request) (Target, bool) {
		if r.asked != nil {
			return *r.asked, r.wired
		}
		return r.target(), r.wired
	}})
	req := httptest.NewRequest(method, strings.Replace(BaseSovereign, "{id}", "s1", 1)+path, nil)
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s %s: HTTP %d, body %q is not a JSON object: %v", method, path, rec.Code, rec.Body.String(), err)
	}
	return rec.Code, body
}

// file reads the committed snapshot of the day of at.
func (r *snapRig) file(t *testing.T, at time.Time) (snapshotDoc, bool) {
	t.Helper()
	b, _, err := r.git.Read(context.Background(), gitwrite.FleetEvidence(snapFQDN), FleetRepo, SnapshotPath(snapFQDN, at))
	if errors.Is(err, gitwrite.ErrNotFound) {
		return snapshotDoc{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	var doc snapshotDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("the snapshot file is not a snapshot: %v", err)
	}
	return doc, true
}

func overallOf(doc snapshotDoc, scope, id string) any {
	for _, sc := range doc.Scopes {
		if sc.Scope == scope && sc.ID == id {
			if sc.Overall == nil {
				return nil
			}
			return float64(*sc.Overall)
		}
	}
	return "<absent>"
}

func scopeIn(doc snapshotDoc, scope, id string) (snapshotScope, bool) {
	for _, sc := range doc.Scopes {
		if sc.Scope == scope && sc.ID == id {
			return sc, true
		}
	}
	return snapshotScope{}, false
}

// remarshal reads a JSON answer into v.
func remarshal(t *testing.T, from, v any) {
	t.Helper()
	b, err := json.Marshal(from)
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotHoldsEveryScopeAsRouteR1AnswersIt(t *testing.T) {
	r := newSnapRig(t, true)
	// A reviewed framework and a draft: the snapshot holds the reviewed one as route R15 answers it, never the draft.
	r.rm.models["c"].Frameworks = []Framework{
		{ID: "fw", Title: "Mapped", Type: FrameworkMapped, Status: FrameworkReviewed, ControlCount: 4, Controls: []FrameworkControl{
			{ID: "A.1", Title: "Replicas", Checks: []string{"replicas"}}, {ID: "A.2", Title: "Probes and requests", Checks: []string{"probes", "requests"}}}},
		{ID: "draft", Title: "Draft", Type: FrameworkMapped, Status: FrameworkDraft, ControlCount: 1, Controls: []FrameworkControl{
			{ID: "B.1", Title: "Replicas", Checks: []string{"replicas"}}}},
	}
	r.snaps.Decisions = func(tg Target, at time.Time) (DecisionCounts, error) {
		if tg.Cluster != "c" || !at.Equal(r.now) {
			t.Errorf("decisions read for %s at %s", tg.Cluster, at)
		}
		return DecisionCounts{Active: 1, RemediationOverdue: 2}, nil
	}
	doc, err := snapshotOf(r.target(), snapFQDN, r.now.Add(450*time.Millisecond), r.snaps.Decisions)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, sc := range doc.Scopes {
		ids = append(ids, sc.Scope+"/"+sc.ID)
	}
	want := []string{"sovereign/", "region/c", "organization/acme", "environment/acme-prod", "application/acme/db", "application/acme/web"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("scopes %v, want %v", ids, want)
	}
	for _, q := range []struct{ scope, id, query string }{
		{ScopeSovereign, "", ""}, {ScopeRegion, "c", "?region=c"}, {ScopeOrganization, "acme", "?scope=organization&scopeId=acme"},
		{ScopeEnvironment, "acme-prod", "?scope=environment&scopeId=acme-prod"}, {ScopeApplication, "acme/web", "?scope=application&scopeId=acme/web"},
	} {
		_, body := serve(t, r.rm, "/posture"+q.query)
		if got := overallOf(doc, q.scope, q.id); got != body["overall"] {
			t.Errorf("%s %s: the snapshot holds overall %v, route R1 answers %v", q.scope, q.id, got, body["overall"])
		}
		// Every figure of the scope, each axis included, as route R1 answers it.
		var want snapshotScope
		remarshal(t, body, &want)
		want.Scope, want.ID = q.scope, q.id
		if got, _ := scopeIn(doc, q.scope, q.id); len(want.Axes) == 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("%s %s: the snapshot holds\n%+v\nroute R1 answers\n%+v", q.scope, q.id, got, want)
		}
	}
	if doc.Schema != SnapshotSchema || doc.Sovereign != snapFQDN || doc.Date != "2026-12-07" || !doc.CapturedAt.Equal(r.now) || doc.ModelVersion != "1.0.0" {
		t.Errorf("head %q %q %q %s %q", doc.Schema, doc.Sovereign, doc.Date, doc.CapturedAt, doc.ModelVersion)
	}
	if doc.Decisions == nil || *doc.Decisions != (DecisionCounts{Active: 1, RemediationOverdue: 2}) || doc.DecisionsReason != "" || doc.FrameworksReason != "" {
		t.Errorf("decisions %+v %q, frameworks reason %q", doc.Decisions, doc.DecisionsReason, doc.FrameworksReason)
	}
	if len(doc.Producers) != len(Producers) || doc.Producers[0].Cluster != "c" || len(doc.Regions) != 1 || doc.Regions[0].State != RegionDelivered {
		t.Errorf("producers %+v regions %+v", doc.Producers, doc.Regions)
	}
	if doc.Frameworks == nil {
		t.Error("frameworks is null, want a list")
	}
	status, body := serve(t, r.rm, "/frameworks")
	var r15 struct{ Items []snapshotFramework }
	remarshal(t, body, &r15)
	if len(doc.Frameworks) != 1 || doc.Frameworks[0].ID != "fw" || status != http.StatusOK || !reflect.DeepEqual(doc.Frameworks, r15.Items) {
		t.Errorf("frameworks %+v, route R15 answers HTTP %d %+v; want the reviewed framework fw only", doc.Frameworks, status, r15.Items)
	}
	none, _ := snapshotOf(r.target(), snapFQDN, r.now, nil)
	if none.Decisions != nil || none.DecisionsReason != "The API reads no decision" {
		t.Errorf("decisions %+v %q without a reader, want null and the reason", none.Decisions, none.DecisionsReason)
	}
}

func TestSnapshotRouteR20(t *testing.T) {
	cases := []struct {
		name      string
		claims    *auth.Claims
		model     bool
		wired     bool
		noGit     bool
		taken     bool // a file of the day exists, committed by another writer
		status    int
		code      string
		committed bool
	}{
		{"no session", nil, true, true, false, false, http.StatusUnauthorized, "unauthorized", false},
		{"an Organization session", orgAdmin, true, true, false, false, http.StatusForbidden, "forbidden", false},
		{"a viewer", viewer, true, true, false, false, http.StatusForbidden, "forbidden", false},
		{"not wired", admin, true, false, false, false, http.StatusServiceUnavailable, "not-wired", false},
		{"no Git", admin, true, true, true, false, http.StatusServiceUnavailable, "git-unavailable", false},
		{"no model: nothing delivered", admin, false, true, false, false, http.StatusServiceUnavailable, "model-not-loaded", false},
		{"taken by another writer", owner, true, true, false, true, http.StatusConflict, "exists", false},
		{"a sovereign-admin", admin, true, true, false, false, http.StatusAccepted, "", true},
		{"a realm admin", realm, true, true, false, false, http.StatusAccepted, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newSnapRig(t, c.model)
			r.wired = c.wired
			if c.noGit {
				r.snaps.Git = nil
			}
			if c.taken {
				r.git.Put(FleetRepo, SnapshotPath(snapFQDN, r.now), []byte(`{"date":"2026-12-07"}`))
			}
			status, body := r.do(t, http.MethodPost, "/snapshot", c.claims)
			if status != c.status || c.code != "" && body["error"] != c.code {
				t.Fatalf("HTTP %d %v, want %d %s", status, body, c.status, c.code)
			}
			if got := len(r.git.Commits()); got != map[bool]int{true: 1}[c.committed] {
				t.Fatalf("%d commits", got)
			}
			doc, held := r.file(t, r.now)
			if !c.committed {
				if c.taken && doc.Date != "2026-12-07" || !c.taken && held {
					t.Errorf("the file of the day: held %v, %+v", held, doc)
				}
				return
			}
			cm := r.git.Commits()[0]
			if !held || cm.Author.Email != c.claims.Email || !strings.Contains(cm.Message, "Snapshot-Date: 2026-12-07") || !strings.Contains(cm.Message, "Requested-Via: api") || !strings.HasPrefix(cm.Message, "Posture snapshot 2026-12-07") {
				t.Errorf("commit %+v, file held %v", cm, held)
			}
			if !reflect.DeepEqual(cm.Paths, []string{"clusters/s.example.test/evidence/posture/2026/2026-12-07.json"}) || body["commit"] != cm.SHA || body["date"] != "2026-12-07" || body["state"] != "committed" {
				t.Errorf("paths %v, body %v", cm.Paths, body)
			}
			// The history names the commit Gitea reads for the file, asked once, never the capture's own.
			if _, hist := r.do(t, http.MethodGet, "/history?days=1", nil); !reflect.DeepEqual(pick(hist["points"], "date", "commit"), []string{"2026-12-07|" + cm.SHA}) || r.commits[cm.Paths[0]] != 1 {
				t.Errorf("history after the snapshot: %v, CommitOf asked %d times", hist["points"], r.commits[cm.Paths[0]])
			}
			// A second snapshot of the day is never committed: the same content in the same second, or another later.
			for _, later := range []time.Duration{0, time.Hour} {
				r.now = r.now.Add(later)
				if status, body := r.do(t, http.MethodPost, "/snapshot", c.claims); status != http.StatusConflict || body["error"] != "exists" || len(r.git.Commits()) != 1 {
					t.Errorf("second POST %s later: HTTP %d %v, %d commits", later, status, body, len(r.git.Commits()))
				}
			}
			if again, _ := r.file(t, r.now); !reflect.DeepEqual(again, doc) {
				t.Error("the file of the day was rewritten")
			}
		})
	}
	// The file is the Sovereign's: a request whose id names another region
	// commits the posture read through Sovereign, as the timer does.
	t.Run("a request for another region", func(t *testing.T) {
		r := newSnapRig(t, true)
		var read []string
		r.snaps.Decisions = func(tg Target, _ time.Time) (DecisionCounts, error) {
			read = append(read, tg.Cluster)
			return DecisionCounts{}, nil
		}
		r.asked = &Target{Cluster: "c2", Model: r.rm, Stream: NewStream(4), Clusters: func() []string { return []string{"c", "c2"} }}
		status, body := r.do(t, http.MethodPost, "/snapshot", admin)
		doc, held := r.file(t, r.now)
		if _, region := scopeIn(doc, ScopeRegion, "c"); status != http.StatusAccepted || !held || !region || !reflect.DeepEqual(read, []string{"c"}) {
			t.Errorf("HTTP %d %v; file held %v, scopes %+v; decisions read for %v, want the cluster c", status, body, held, doc.Scopes, read)
		}
		r.wired, r.asked = true, nil
		r.snaps.Sovereign = func() (Target, bool) { return Target{}, false }
		if status, body := r.do(t, http.MethodPost, "/snapshot", admin); status != http.StatusServiceUnavailable || body["error"] != "not-wired" {
			t.Errorf("no Sovereign target: HTTP %d %v", status, body)
		}
	})
	t.Run("no fleet repository", func(t *testing.T) {
		r := newSnapRig(t, true)
		r.snaps.Git = noRepo{r.git}
		if status, body := r.do(t, http.MethodPost, "/snapshot", admin); status != http.StatusServiceUnavailable || body["error"] != "git-unavailable" {
			t.Errorf("HTTP %d %v, want 503 git-unavailable", status, body)
		}
	})
}

func TestSnapshotTimerTakesTheDayOnceAndRetriesAFailure(t *testing.T) {
	r := newSnapRig(t, true)
	ctx := context.Background()
	r.now = time.Date(2026, 12, 7, 0, 4, 0, 0, time.UTC)
	if wait := r.snaps.tick(ctx); wait != 6*time.Minute || len(r.git.Commits()) != 0 {
		t.Fatalf("before 00:10: wait %s, %d commits", wait, len(r.git.Commits()))
	}
	r.now = time.Date(2026, 12, 7, 0, 10, 0, 0, time.UTC)
	if wait := r.snaps.tick(ctx); wait != 24*time.Hour || len(r.git.Commits()) != 1 {
		t.Fatalf("at 00:10: wait %s, %d commits", wait, len(r.git.Commits()))
	}
	if cm := r.git.Commits()[0]; cm.Author != cm.Committer || !strings.Contains(cm.Message, "Requested-Via: controller") {
		t.Errorf("the timer's commit: %+v", cm)
	}
	// A start after the snapshot of the day: the file exists, nothing is committed.
	r.now = time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
	if wait := r.snaps.tick(ctx); wait != 11*time.Hour+10*time.Minute || len(r.git.Commits()) != 1 {
		t.Fatalf("restart: wait %s, %d commits", wait, len(r.git.Commits()))
	}
	// A start on a day without a snapshot takes it.
	r.now = time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)
	if wait := r.snaps.tick(ctx); wait != 11*time.Hour+10*time.Minute || len(r.git.Commits()) != 2 {
		t.Fatalf("start on a day without one: wait %s, %d commits", wait, len(r.git.Commits()))
	}
	// A failure is retried, never past the next day's instant.
	r.wired = false
	r.now = time.Date(2026, 12, 9, 0, 10, 0, 0, time.UTC)
	if wait := r.snaps.tick(ctx); wait != SnapshotRetry {
		t.Errorf("failure: wait %s", wait)
	}
	r.now = time.Date(2026, 12, 9, 23, 59, 0, 0, time.UTC)
	if wait := r.snaps.tick(ctx); wait != 11*time.Minute {
		t.Errorf("failure at 23:59: wait %s", wait)
	}
	if _, held := r.file(t, time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)); held || len(r.git.Commits()) != 2 {
		t.Error("a failed day was committed")
	}
	(&Snapshots{}).Start(ctx) // nothing to do without Git: returns

	// The running timer: started 50 ms before 00:10, it waits, then takes the day.
	run := newSnapRig(t, true)
	var calls atomic.Int32
	started := time.Date(2026, 12, 10, 0, 9, 59, 950_000_000, time.UTC)
	run.snaps.Now = func() time.Time {
		if calls.Add(1) == 1 {
			return started
		}
		return started.Add(time.Second)
	}
	live, stop := context.WithCancel(ctx)
	defer stop()
	run.snaps.Start(live)
	for begin := time.Now(); len(run.git.Commits()) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(begin) > 5*time.Second {
			t.Fatal("the running timer took no snapshot at 00:10")
		}
	}
	stop()
	if cm := run.git.Commits(); len(cm) != 1 || !reflect.DeepEqual(cm[0].Paths, []string{SnapshotPath(snapFQDN, started.Add(time.Second))}) || calls.Load() < 2 {
		t.Errorf("the running timer committed %+v after %d reads of the clock", cm, calls.Load())
	}
}

// putSnapshot commits a snapshot of the day as another writer would: overall of the Sovereign and of the Organization acme, the axis reliability.
func putSnapshot(r *snapRig, date string, sov, acme int) {
	doc := snapshotDoc{Schema: SnapshotSchema, Date: date, Scopes: []snapshotScope{
		{Scope: ScopeSovereign, Overall: &sov, Axes: []snapshotAxis{{ID: "reliability", Value: &sov}}},
		{Scope: ScopeRegion, ID: "c", Overall: &sov},
	}}
	if acme >= 0 {
		doc.Scopes = append(doc.Scopes, snapshotScope{Scope: ScopeOrganization, ID: "acme", Overall: &acme, Axes: []snapshotAxis{{ID: "reliability", Value: &acme}}})
	}
	b, _ := json.Marshal(doc)
	path := SnapshotDir(snapFQDN) + "/" + date[:4] + "/" + date + ".json"
	r.puts[path]++
	r.git.Put(FleetRepo, path, b)
}

func TestSnapshotHistoryRouteR16(t *testing.T) {
	r := newSnapRig(t, true)
	putSnapshot(r, "2025-06-01", 10, -1) // the first snapshot of all, outside the window
	putSnapshot(r, "2026-12-03", 60, 50)
	putSnapshot(r, "2026-12-04", 70, -1) // acme not held that day
	putSnapshot(r, "2026-12-06", 80, 90)
	r.git.Put(FleetRepo, SnapshotDir(snapFQDN)+"/2026/notes.txt", []byte("x"))
	status, body := r.do(t, http.MethodGet, "/history?days=5&axis=reliability", nil)
	if status != http.StatusOK {
		t.Fatalf("HTTP %d %v", status, body)
	}
	if got := pick(body["points"], "date", "held", "overall", "value", "commit"); !reflect.DeepEqual(got, []string{
		"2026-12-03|true|60|60|sha-2026-12-03.json-1", "2026-12-04|true|70|70|sha-2026-12-04.json-1", "2026-12-06|true|80|80|sha-2026-12-06.json-1",
	}) {
		t.Errorf("points %v", got)
	}
	// 12-05 is a gap; today, 12-07, has no snapshot yet and is none.
	if !reflect.DeepEqual(body["gaps"], []any{"2026-12-05"}) || body["first"] != "2025-06-01" || body["compare"] != nil {
		t.Errorf("gaps %v first %v compare %v", body["gaps"], body["first"], body["compare"])
	}
	if w := body["window"].(map[string]any); w["from"] != "2026-12-03" || w["to"] != "2026-12-07" {
		t.Errorf("window %v", w)
	}
	_, body = r.do(t, http.MethodGet, "/history?days=5&scope=organization&scopeId=acme", nil)
	if got := pick(body["points"], "date", "held", "overall", "value", "axes.reliability"); !reflect.DeepEqual(got, []string{
		"2026-12-03|true|50|null|50", "2026-12-04|false|null|null|null", "2026-12-06|true|90|null|90",
	}) {
		t.Errorf("acme points %v", got)
	}
	_, body = r.do(t, http.MethodGet, "/history?days=5&region=c", nil)
	if got := pick(body["points"], "held", "overall"); !reflect.DeepEqual(got, []string{"true|60", "true|70", "true|80"}) || body["scope"] != ScopeRegion || body["id"] != "c" {
		t.Errorf("region points %v %v", got, body)
	}
	// The commits are named once per file, and a file is read again only when its blob changes.
	for p, n := range r.commits {
		if n != 1 {
			t.Errorf("CommitOf(%s) called %d times", p, n)
		}
	}
	putSnapshot(r, "2026-12-06", 81, 90)
	rewritten := SnapshotDir(snapFQDN) + "/2026/2026-12-06.json"
	if _, body = r.do(t, http.MethodGet, "/history?days=2", nil); !reflect.DeepEqual(pick(body["points"], "overall", "commit"), []string{"81|sha-2026-12-06.json-2"}) || r.commits[rewritten] != 2 {
		t.Errorf("after a change of the file: %v, CommitOf asked %d times, want the new commit asked again", body["points"], r.commits[rewritten])
	}
	// Compare: the scopes whose overall differs between two snapshots, a scope one of them does not hold included.
	_, body = r.do(t, http.MethodGet, "/history?days=1&from=2026-12-03&to=2026-12-04", nil)
	if got := pick(body["compare"], "scope", "id", "from", "fromHeld", "to", "toHeld"); !reflect.DeepEqual(got, []string{"sovereign||60|true|70|true", "region|c|60|true|70|true", "organization|acme|50|true|null|false"}) {
		t.Errorf("compare %v", got)
	}
	// A scope only to holds is listed in its place in the order of a snapshot.
	_, body = r.do(t, http.MethodGet, "/history?days=1&from=2026-12-04&to=2026-12-06", nil)
	if got := pick(body["compare"], "scope", "id", "from", "fromHeld", "to", "toHeld"); !reflect.DeepEqual(got, []string{"sovereign||70|true|81|true", "region|c|70|true|81|true", "organization|acme|null|false|90|true"}) {
		t.Errorf("compare to a scope from does not hold: %v", got)
	}
	_, body = r.do(t, http.MethodGet, "/history?days=1&from=2026-12-06&to=2026-12-06", nil)
	if !reflect.DeepEqual(body["compare"], []any{}) || !reflect.DeepEqual(body["points"], []any{}) || !reflect.DeepEqual(body["gaps"], []any{}) {
		t.Errorf("same snapshot: %v", body)
	}
}

// The days before the first snapshot of all are no gaps: no snapshot was due then.
func TestSnapshotHistoryGapsStartAtTheFirstSnapshot(t *testing.T) {
	r := newSnapRig(t, true)
	putSnapshot(r, "2026-12-05", 70, -1)
	if _, body := r.do(t, http.MethodGet, "/history?days=5", nil); !reflect.DeepEqual(body["gaps"], []any{"2026-12-06"}) || body["first"] != "2026-12-05" {
		t.Errorf("gaps %v first %v", body["gaps"], body["first"])
	}
	// A year folder that holds no snapshot does not hide the first snapshot of a later year outside the window.
	r = newSnapRig(t, true)
	r.git.Put(FleetRepo, SnapshotDir(snapFQDN)+"/2024/notes.txt", []byte("x"))
	putSnapshot(r, "2025-03-01", 50, -1)
	putSnapshot(r, "2026-12-05", 70, -1)
	if _, body := r.do(t, http.MethodGet, "/history?days=5", nil); !reflect.DeepEqual(body["gaps"], []any{"2026-12-03", "2026-12-04", "2026-12-06"}) || body["first"] != "2025-03-01" {
		t.Errorf("an empty year before the first: gaps %v first %v", body["gaps"], body["first"])
	}
}

func TestSnapshotHistoryRefusesWhatItCannotAnswer(t *testing.T) {
	r := newSnapRig(t, true)
	putSnapshot(r, "2026-12-06", 80, 90)
	for _, c := range []struct {
		query  string
		status int
		param  string
	}{
		{"?scope=namespace&scopeId=c/acme", 400, "scope"},
		{"?scope=workload&scopeId=c/acme/Deployment/web", 400, "scope"},
		{"?scope=organization&scopeId=acme&region=c", 400, "region"},
		{"?region=other", 400, "region"},
		{"?days=0", 400, "days"},
		{"?days=367", 400, "days"},
		{"?days=x", 400, "days"},
		{"?from=2026-12-06", 400, "from"},
		{"?from=2026-12-6&to=2026-12-06", 400, "from"},
		{"?from=2026-12-06&to=2026-12-6", 400, "to"},
		{"?from=2026-12-06&to=2026-12-05", 404, ""},
		{"?axis=nope", 400, "axis"},
		{"?days=366&axis=reliability", 200, ""},
		// An axis the snapshots hold is valid for a scope that is in none of them, or that holds no axis.
		{"?scope=organization&scopeId=nobody&axis=reliability", 200, ""},
		{"?region=c&axis=reliability", 200, ""},
	} {
		status, body := r.do(t, http.MethodGet, "/history"+c.query, nil)
		if status != c.status || c.param != "" && body["parameter"] != c.param {
			t.Errorf("%s: HTTP %d %v, want %d %s", c.query, status, body, c.status, c.param)
		}
	}
	// With no snapshot in the window, any axis is a line with no point.
	if status, body := r.do(t, http.MethodGet, "/history?days=1&axis=nope", nil); status != 200 || !reflect.DeepEqual(body["points"], []any{}) {
		t.Errorf("empty window: HTTP %d %v", status, body)
	}
	r.snaps.Git = nil
	if status, body := r.do(t, http.MethodGet, "/history", nil); status != http.StatusServiceUnavailable || body["error"] != "git-unavailable" {
		t.Errorf("no Git: HTTP %d %v", status, body)
	}
	r.snaps.Git = noRepo{r.git}
	if status, body := r.do(t, http.MethodGet, "/history", nil); status != http.StatusServiceUnavailable || body["error"] != "git-unavailable" {
		t.Errorf("no fleet repository: HTTP %d %v", status, body)
	}
	r.git.Put(FleetRepo, SnapshotPath(snapFQDN, r.now), []byte("not json"))
	r.snaps.Git = r.git
	if status, _ := r.do(t, http.MethodGet, "/history?days=1", nil); status != http.StatusInternalServerError {
		t.Errorf("a file that is not a snapshot: HTTP %d", status)
	}
}

// A part of the file that was not read is null with its reason beside it in
// the committed file, never an empty list or zeros; a Sovereign with no
// framework holds an empty list.
func TestSnapshotFileStatesWhatWasNotRead(t *testing.T) {
	native := Framework{ID: "cis", Title: "CIS", Type: FrameworkNative, Status: FrameworkReviewed, NativeReport: "cis-benchmark"}
	for _, c := range []struct {
		name  string
		set   func(*snapRig)
		field string
		want  any // the value of field in the file
		why   string
	}{
		{"decisions not read", func(r *snapRig) {
			r.snaps.Decisions = func(Target, time.Time) (DecisionCounts, error) {
				return DecisionCounts{}, errors.New("the informer cache holds no ComplianceDecision of c")
			}
		}, "decisions", nil, "The decisions are not read: the informer cache holds no ComplianceDecision of c"},
		{"no decision reader", func(*snapRig) {}, "decisions", nil, "The API reads no decision"},
		{"the region of the frameworks not delivered", func(r *snapRig) {
			*r = *newTwoRegionRig(t)
			delete(r.rm.models, "c")
		}, "frameworks", nil, "The frameworks are judged on the findings of the region c, which are not delivered: " + ReasonModelNotLoaded},
		{"a benchmark report not read", func(r *snapRig) { r.rm.models["c"].Frameworks = []Framework{native} },
			"frameworks", []any{map[string]any{"id": "cis", "score": nil, "coverage": nil, "controls": nil,
				"reason": "The benchmark report cis-benchmark cannot be read: the API has no reader of them"}}, ""},
		{"a Sovereign with no framework", func(*snapRig) {}, "frameworks", []any{}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSnapRig(t, true)
			c.set(r)
			if status, body := r.do(t, http.MethodPost, "/snapshot", admin); status != http.StatusAccepted {
				t.Fatalf("HTTP %d %v", status, body)
			}
			b, _, err := r.git.Read(context.Background(), gitwrite.FleetEvidence(snapFQDN), FleetRepo, SnapshotPath(snapFQDN, r.now))
			var file map[string]any
			if err == nil {
				err = json.Unmarshal(b, &file)
			}
			v, held := file[c.field]
			if err != nil || !held || !reflect.DeepEqual(v, c.want) || file[c.field+"Reason"] != map[bool]any{true: c.why, false: nil}[c.why != ""] {
				t.Errorf("%s %v (held %v), reason %v; want %v, %q (%v)", c.field, v, held, file[c.field+"Reason"], c.want, c.why, err)
			}
		})
	}
}

// A scope with no measured axis (the Application shop/cart, whose one result
// is na, and its Environment and Organization) has overall null and level ""
// in the committed file, as route R1 answers it, never 0 or a level; each of
// its axes is null with its reason.
func TestSnapshotScopeWithNoMeasuredAxis(t *testing.T) {
	r := newSnapRig(t, true)
	cart := wl("shop", "cart")
	r.rm.resolver.(factsResolver)[cart] = Subject{Key: cart, Organization: "shop", Environment: "shop-dev", EnvironmentType: "dev", Application: "cart", Exposure: "production"}
	by := r.rm.adapters["report"].(fakeAdapter).by
	by["r"] = append(by["r"], Finding{Check: "replicas", Source: SourceKyverno, Subject: cart, Result: NA, Message: "replicas na", ObservedAt: r.now,
		Evidence: ObjectRef{APIVersion: "wgpolicyk8s.io/v1alpha2", Kind: "PolicyReport", Namespace: "shop", Name: "r"}})
	r.rm.Apply(report("r", k8scache.EventModified))
	if status, body := r.do(t, http.MethodPost, "/snapshot", admin); status != http.StatusAccepted {
		t.Fatalf("HTTP %d %v", status, body)
	}
	b, _, err := r.git.Read(context.Background(), gitwrite.FleetEvidence(snapFQDN), FleetRepo, SnapshotPath(snapFQDN, r.now))
	var file struct{ Scopes []map[string]any }
	if err == nil {
		err = json.Unmarshal(b, &file)
	}
	doc, _ := r.file(t, r.now)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct{ scope, id, query string }{
		{ScopeOrganization, "shop", "?scope=organization&scopeId=shop"}, {ScopeEnvironment, "shop-dev", "?scope=environment&scopeId=shop-dev"},
		{ScopeApplication, "shop/cart", "?scope=application&scopeId=shop/cart"},
	} {
		i := slices.IndexFunc(file.Scopes, func(sc map[string]any) bool { return sc["scope"] == q.scope && sc["id"] == q.id })
		if i < 0 {
			t.Errorf("%s %s: not in the snapshot", q.scope, q.id)
			continue
		}
		sc := file.Scopes[i]
		if overall, held := sc["overall"]; !held || overall != nil || sc["level"] != "" {
			t.Errorf("%s %s: overall %v (held %v), level %q in the file; want null and \"\"", q.scope, q.id, overall, held, sc["level"])
		}
		axes, _ := sc["axes"].([]any)
		for _, a := range axes {
			ax, _ := a.(map[string]any)
			if v, held := ax["value"]; !held || v != nil || ax["reason"] == nil || ax["reason"] == "" {
				t.Errorf("%s %s: axis %v value %v (held %v), reason %v; want null with its reason", q.scope, q.id, ax["id"], v, held, ax["reason"])
			}
		}
		_, body := serve(t, r.rm, "/posture"+q.query)
		var want snapshotScope
		remarshal(t, body, &want)
		want.Scope, want.ID = q.scope, q.id
		if got, _ := scopeIn(doc, q.scope, q.id); len(axes) == 0 || want.Overall != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s %s: the snapshot holds\n%+v\nroute R1 answers\n%+v", q.scope, q.id, got, want)
		}
	}
}

// A Sovereign of two delivered regions: the snapshot holds every scope as
// route R1 answers it, a region as R1 filtered to it, and the producers of
// both regions; route R16 compares two of its days with no region on a row
// that is not a region's. Its answer is the fixture of the History screen's
// tests, written again with UPDATE_HISTORY_ANSWER=1.
func TestSnapshotOfTwoRegions(t *testing.T) {
	r := newTwoRegionRig(t)
	r.snaps.CommitOf = func(_ context.Context, path string) (string, error) {
		return "commit-of-" + path[len(path)-15:len(path)-5], nil
	}
	r.reportC2(k8scache.EventAdded, finding(c2api, "replicas", SourceKyverno, Pass), finding(c2api, "probes", SourceKyverno, Fail), finding(c2api, "nodeport", SourceKyverno, Pass))
	days := map[string]snapshotDoc{}
	for _, day := range []time.Time{time.Date(2026, 12, 6, 9, 30, 0, 0, time.UTC), time.Date(2026, 12, 7, 9, 30, 0, 0, time.UTC)} {
		r.now = day
		if status, body := r.do(t, http.MethodPost, "/snapshot", admin); status != http.StatusAccepted {
			t.Fatalf("%s: HTTP %d %v", day, status, body)
		}
		doc, _ := r.file(t, day)
		days[doc.Date] = doc
		var ids, producers []string
		for _, sc := range doc.Scopes {
			ids = append(ids, sc.Scope+"/"+sc.ID)
			q := "?scope=" + sc.Scope + "&scopeId=" + sc.ID
			switch sc.Scope {
			case ScopeSovereign:
				q = ""
			case ScopeRegion:
				q = "?region=" + sc.ID
			}
			_, body := r.do(t, http.MethodGet, "/posture"+q, nil)
			var want snapshotScope
			remarshal(t, body, &want)
			if want.Scope, want.ID = sc.Scope, sc.ID; len(want.Axes) == 0 || !reflect.DeepEqual(sc, want) {
				t.Errorf("%s %s %s: the snapshot holds\n%+v\nroute R1 answers\n%+v", doc.Date, sc.Scope, sc.ID, sc, want)
			}
		}
		for _, p := range doc.Producers {
			producers = append(producers, p.Cluster+"/"+p.Producer)
		}
		want := map[string][]string{"2026-12-06": {"sovereign/", "region/c", "region/c2", "organization/acme", "environment/acme-prod", "application/acme/api", "application/acme/db", "application/acme/web"},
			"2026-12-07": {"sovereign/", "region/c", "region/c2", "organization/acme", "organization/shop", "environment/acme-prod", "environment/shop-dev", "application/acme/db", "application/acme/web", "application/shop/cart"}}[doc.Date]
		if !reflect.DeepEqual(ids, want) || len(doc.Regions) != 2 || doc.Regions[1].State != RegionDelivered || len(producers) != 2*len(Producers) || producers[len(Producers)] != "c2/"+Producers[0].name {
			t.Errorf("%s: scopes %v, regions %+v, producers %v", doc.Date, ids, doc.Regions, producers)
		}
		// The day after: api leaves c2, and cart of the Organization shop comes.
		r.reportC2(k8scache.EventModified, finding(c2cart, "replicas", SourceKyverno, Pass), finding(c2cart, "probes", SourceKyverno, Pass), finding(c2cart, "requests", SourceKyverno, Fail), finding(c2cart, "nodeport", SourceKyverno, Pass))
	}
	status, body := r.do(t, http.MethodGet, "/history?days=2&from=2026-12-06&to=2026-12-07", nil)
	rows, _ := body["compare"].([]any)
	if got := pick(rows, "scope", "id", "fromHeld", "toHeld"); status != http.StatusOK || !reflect.DeepEqual(got, []string{
		"sovereign||true|true", "region|c2|true|true", "organization|acme|true|true", "organization|shop|false|true", "environment|acme-prod|true|true",
		"environment|shop-dev|false|true", "application|acme/api|true|false", "application|shop/cart|false|true"}) {
		t.Errorf("HTTP %d, compare %v", status, got)
	}
	for _, row := range rows {
		m := row.(map[string]any)
		keys := slices.Sorted(maps.Keys(m))
		from, to := overallOf(days["2026-12-06"], m["scope"].(string), m["id"].(string)), overallOf(days["2026-12-07"], m["scope"].(string), m["id"].(string))
		if !reflect.DeepEqual(keys, []string{"from", "fromHeld", "id", "scope", "to", "toHeld"}) || m["fromHeld"] == true && m["from"] != from || m["toHeld"] == true && m["to"] != to {
			t.Errorf("compare row %v: keys %v, the files hold %v and %v", m, keys, from, to)
		}
	}
	const fixture = "../../../ui/src/pages/sovereign/posture/history-answer.json"
	b, _ := json.MarshalIndent(body, "", "  ")
	b = append(b, '\n')
	if os.Getenv("UPDATE_HISTORY_ANSWER") == "1" {
		if err := os.WriteFile(fixture, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if held, err := os.ReadFile(fixture); err != nil || string(held) != string(b) {
		t.Errorf("%s is not route R16's answer (%v): run this test with UPDATE_HISTORY_ANSWER=1", fixture, err)
	}
}

// A lookup of the commit that fails leaves the commit null, costs one call
// per request, and is asked again commitRetry after it failed.
func TestSnapshotHistoryCommitLookupThatFails(t *testing.T) {
	r := newSnapRig(t, true)
	putSnapshot(r, "2026-12-05", 70, -1)
	putSnapshot(r, "2026-12-06", 80, -1)
	calls, down, base := 0, true, r.now
	r.snaps.CommitOf = func(_ context.Context, path string) (string, error) {
		calls++
		if down {
			return "", errors.New("gitea: HTTP 502")
		}
		return "sha-" + path[len(path)-15:len(path)-5], nil
	}
	for _, step := range []struct {
		after   time.Duration
		down    bool
		calls   int
		commits []string
	}{
		{0, true, 1, []string{"null", "null"}},                         // 12-05 fails: 12-06 is not asked in the same request
		{commitRetry - time.Second, true, 2, []string{"null", "null"}}, // 12-05 is not asked before commitRetry; 12-06 fails
		{commitRetry, false, 3, []string{"sha-2026-12-05", "null"}},    // 12-05 is asked again
		{2 * commitRetry, false, 4, []string{"sha-2026-12-05", "sha-2026-12-06"}},
		{3 * commitRetry, true, 4, []string{"sha-2026-12-05", "sha-2026-12-06"}}, // a named commit is never asked again
	} {
		r.now, down = base.Add(step.after), step.down
		status, body := r.do(t, http.MethodGet, "/history?days=5", nil)
		if got := pick(body["points"], "commit"); status != http.StatusOK || calls != step.calls || !reflect.DeepEqual(got, step.commits) {
			t.Errorf("%s later: HTTP %d, commits %v, %d lookups; want %v, %d", step.after, status, got, calls, step.commits, step.calls)
		}
	}
}

// The timer ends with its context, and a second writer (another Pod of the
// API on the same fleet repository) commits no second snapshot of the day.
func TestSnapshotTimerEndsWithItsContextAndASecondWriterAddsNothing(t *testing.T) {
	r := newSnapRig(t, true)
	var reads atomic.Int32
	var logged bytes.Buffer
	r.snaps.Log = slog.New(slog.NewTextHandler(&logged, nil))
	r.snaps.Now = func() time.Time { reads.Add(1); return time.Date(2026, 12, 7, 0, 9, 59, 990_000_000, time.UTC) }
	ended, end := context.WithCancel(context.Background())
	end()
	r.snaps.Start(ended)
	time.Sleep(50 * time.Millisecond)
	if reads.Load() != 0 || logged.Len() != 0 {
		t.Errorf("an ended context: %d reads of the clock, log %q", reads.Load(), logged.String())
	}
	// A context that ends while the timer waits 10 ms: a timer that outlived it would read the clock again every 10 ms.
	r.snaps.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	live, stop := context.WithCancel(context.Background())
	defer stop()
	r.snaps.Now = func() time.Time {
		if reads.Add(1) == 1 {
			stop()
		}
		return time.Date(2026, 12, 7, 0, 9, 59, 990_000_000, time.UTC)
	}
	r.snaps.Start(live)
	time.Sleep(200 * time.Millisecond)
	if n := reads.Load(); n != 1 || len(r.git.Commits()) != 0 {
		t.Errorf("after its context ended the timer read the clock %d times and committed %d", n, len(r.git.Commits()))
	}
	one, two := newSnapRig(t, true), newSnapRig(t, true)
	two.snaps.Git = one.git
	one.now, two.now = time.Date(2026, 12, 7, 0, 10, 0, 0, time.UTC), time.Date(2026, 12, 7, 0, 10, 1, 0, time.UTC)
	if w1, w2 := one.snaps.tick(context.Background()), two.snaps.tick(context.Background()); w1 != 24*time.Hour || w2 != 24*time.Hour-time.Second || len(one.git.Commits()) != 1 {
		t.Errorf("two writers: waits %s and %s, %d commits; want the day committed once and neither retrying", w1, w2, len(one.git.Commits()))
	}
}

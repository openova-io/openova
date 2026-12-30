package openova

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// markCall, claimCall: what the fake tracker was asked.
type markCall struct {
	org, id string
	seq     int64
	at      time.Time
}

type claimCall struct {
	org string
	seq int64
	at  time.Time
}

// fakeTracker is a DecisionTracker that records its calls and answers from
// its fields. Tests that run the sweep alongside read and change it through
// marksOf and setMarkErr.
type fakeTracker struct {
	mu         sync.Mutex
	marks      []markCall
	marked     int64 // applied
	superseded int64
	markErr    error
	before     []time.Time
	late       []store.Decision
	lateErr    error
	claims     []claimCall
	claimed    map[string]bool // org → claimed; absent = true
	claimErr   error
	releases   []claimCall
}

func (f *fakeTracker) MarkDecisionsCarried(_ context.Context, org, id string, seq int64, at time.Time) (applied, superseded int64, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.marks = append(f.marks, markCall{org, id, seq, at})
	return f.marked, f.superseded, f.markErr
}

func (f *fakeTracker) DecisionsNotApplied(_ context.Context, before time.Time) ([]store.Decision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.before = append(f.before, before)
	return f.late, f.lateErr
}

func (f *fakeTracker) ClaimDecisionNotice(_ context.Context, org string, seq int64, at time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims = append(f.claims, claimCall{org, seq, at})
	if f.claimErr != nil {
		return false, f.claimErr
	}
	if ok, set := f.claimed[org]; set {
		return ok, nil
	}
	return true, nil
}

func (f *fakeTracker) ReleaseDecisionNotice(_ context.Context, org string, seq int64, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, claimCall{org, seq, at})
	return nil
}

// marksOf returns the marks asked for the Organization given.
func (f *fakeTracker) marksOf(org string) []markCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []markCall
	for _, m := range f.marks {
		if m.org == org {
			out = append(out, m)
		}
	}
	return out
}

func (f *fakeTracker) setMarkErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.markErr = err
}

var decisionClock = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

// annotated is an Organization CR carrying the annotations given.
func annotated(slug string, ann map[string]string) *unstructured.Unstructured {
	org := orgUnstructured(slug, nil)
	org.SetAnnotations(ann)
	return org
}

func decisionSync(tr *fakeTracker) (*OrgSync, *metrics.Registry) {
	reg := metrics.New()
	return &OrgSync{Repo: newFakeRepo(), Metrics: reg, Decisions: tr, Now: func() time.Time { return decisionClock }}, reg
}

// TestSyncOrganizationMarksTheDecisionItCarries: the decision the
// Organization carries in its annotations is marked applied at the sync's
// clock, with its sequence, and counted: applied as marked, the earlier ones
// it overtook as superseded.
func TestSyncOrganizationMarksTheDecisionItCarries(t *testing.T) {
	tr := &fakeTracker{marked: 1, superseded: 2}
	s, reg := decisionSync(tr)
	org := annotated("acme", map[string]string{decisionIDAnnotation: " dec-7 ", decisionSeqAnnotation: "1765620000000"})
	if err := s.SyncOrganization(context.Background(), org); err != nil {
		t.Fatal(err)
	}
	want := markCall{"acme", "dec-7", 1765620000000, decisionClock}
	if len(tr.marks) != 1 || tr.marks[0] != want {
		t.Fatalf("marks = %+v, want [%+v]", tr.marks, want)
	}
	if got := reg.Get(metricDecisionsCarried, map[string]string{"result": "marked"}); got != 1 {
		t.Fatalf("carried{marked} = %v, want 1", got)
	}
	if got := reg.Get(metricDecisionsCarried, map[string]string{"result": "superseded"}); got != 2 {
		t.Fatalf("carried{superseded} = %v, want 2", got)
	}
	if _, ok := s.Repo.(*fakeRepo).customerBySlug("acme"); !ok {
		t.Fatal("the sync must still upsert the customer")
	}
}

// TestSyncOrganizationDecisionSeqNotAPositiveInteger: a decision-seq that is
// no positive integer marks the decision-id alone (seq 0).
func TestSyncOrganizationDecisionSeqNotAPositiveInteger(t *testing.T) {
	for _, raw := range []string{"abc", "-3", "0", "1.5"} {
		tr := &fakeTracker{}
		s, _ := decisionSync(tr)
		org := annotated("acme", map[string]string{decisionIDAnnotation: "dec-7", decisionSeqAnnotation: raw})
		if err := s.SyncOrganization(context.Background(), org); err != nil {
			t.Fatal(err)
		}
		if len(tr.marks) != 1 || tr.marks[0].id != "dec-7" || tr.marks[0].seq != 0 {
			t.Fatalf("seq %q: marks = %+v, want dec-7 with seq 0", raw, tr.marks)
		}
	}
}

// TestSyncOrganizationSeqAloneMarks: a sequence without an id names no
// decision the Organization carries, so nothing is marked applied or
// superseded, and the sweep still tells the operators of the decision not
// applied: the store outage that keeps the sync from marking does not hide it.
func TestSyncOrganizationSeqAloneMarks(t *testing.T) {
	tr := &fakeTracker{markErr: errors.New("store down"), late: []store.Decision{lateDecision("acme", 5)}}
	s, _ := decisionSync(tr)
	org := annotated("acme", map[string]string{decisionSeqAnnotation: "9"})
	if err := s.SyncOrganization(context.Background(), org); err != nil {
		t.Fatal(err)
	}
	if got := s.CheckDecisions(context.Background()); got != 1 {
		t.Fatalf("CheckDecisions told %d, want 1: a sequence alone settles nothing", got)
	}
	if len(tr.marks) != 0 {
		t.Fatalf("marks = %+v, want none: no decision-id, no decision to mark", tr.marks)
	}
}

// TestCarriedCoversOnlyByID: the decision carried, and an earlier one its
// sequence overtakes (superseded), owe no notice; a sequence without an id
// settles nothing, and a later decision is not covered.
func TestCarriedCoversOnlyByID(t *testing.T) {
	d := store.Decision{ID: "dec-5", Sequence: 5}
	for _, tc := range []struct {
		c    carried
		want bool
	}{
		{carried{id: "dec-5"}, true},                   // the decision itself, no sequence
		{carried{id: "resume-acme-r1", seq: 9}, true},  // superseded by a later decision of another id
		{carried{id: "resume-acme-r1", seq: 5}, true},  // the same sequence, another id: never applied
		{carried{seq: 9}, false},                       // no id: nothing is settled
		{carried{id: "dec-3", seq: 3}, false},          // an earlier decision does not cover a later one
		{carried{id: "resume-acme-r1", seq: 0}, false}, // another id without a sequence
	} {
		if got := tc.c.covers(d); got != tc.want {
			t.Errorf("%+v covers %+v = %v, want %v", tc.c, d, got, tc.want)
		}
	}
}

// TestSyncOrganizationNoDecisionMarksNothing: an Organization that carries no
// decision marks nothing, and an OrgSync without a tracker syncs as before.
func TestSyncOrganizationNoDecisionMarksNothing(t *testing.T) {
	tr := &fakeTracker{}
	s, _ := decisionSync(tr)
	org := annotated("acme", map[string]string{decisionIDAnnotation: "  ", decisionSeqAnnotation: "x"})
	if err := s.SyncOrganization(context.Background(), org); err != nil {
		t.Fatal(err)
	}
	if len(tr.marks) != 0 {
		t.Fatalf("marks = %+v, want none", tr.marks)
	}
	bare := &OrgSync{Repo: newFakeRepo(), Metrics: metrics.New()}
	org = annotated("acme", map[string]string{decisionIDAnnotation: "dec-7"})
	if err := bare.SyncOrganization(context.Background(), org); err != nil {
		t.Fatal(err)
	}
}

// TestSyncOrganizationMarkFailureIsCountedNotFatal: a failed mark is counted
// as an error and the customer is synced all the same.
func TestSyncOrganizationMarkFailureIsCountedNotFatal(t *testing.T) {
	tr := &fakeTracker{markErr: errors.New("db down")}
	s, reg := decisionSync(tr)
	org := annotated("acme", map[string]string{decisionIDAnnotation: "dec-7"})
	if err := s.SyncOrganization(context.Background(), org); err != nil {
		t.Fatal(err)
	}
	if got := reg.Get(metricDecisionsCarried, map[string]string{"result": "error"}); got != 1 {
		t.Fatalf("carried{error} = %v, want 1", got)
	}
	if _, ok := s.Repo.(*fakeRepo).customerBySlug("acme"); !ok {
		t.Fatal("a failed mark must not stop the sync")
	}
}

func lateDecision(org string, seq int64) store.Decision {
	return store.Decision{ID: "dec-" + org, CustomerID: "cust-" + org, OrgSlug: org, Sequence: seq, Decision: store.DecisionSuspend, CreatedAt: decisionClock.Add(-20 * time.Minute)}
}

// TestCheckDecisionsTellsOnceWhatItClaims: the sweep asks for the decisions
// recorded 15 minutes before its clock, claims each, and hands NotApplied
// only those it claimed — of two replicas, one tells.
func TestCheckDecisionsTellsOnceWhatItClaims(t *testing.T) {
	tr := &fakeTracker{late: []store.Decision{lateDecision("acme", 5), lateDecision("bank", 8)}, claimed: map[string]bool{"bank": false}}
	s, reg := decisionSync(tr)
	var told []store.Decision
	var waits []time.Duration
	s.NotApplied = func(_ context.Context, d store.Decision, wait time.Duration) error {
		told, waits = append(told, d), append(waits, wait)
		return nil
	}
	if got := s.CheckDecisions(context.Background()); got != 1 {
		t.Fatalf("CheckDecisions = %d, want 1", got)
	}
	if len(tr.before) != 1 || !tr.before[0].Equal(decisionClock.Add(-15*time.Minute)) {
		t.Fatalf("asked for decisions before %v, want %v", tr.before, decisionClock.Add(-15*time.Minute))
	}
	if len(tr.claims) != 2 || tr.claims[0] != (claimCall{"acme", 5, decisionClock}) || tr.claims[1] != (claimCall{"bank", 8, decisionClock}) {
		t.Fatalf("claims = %+v", tr.claims)
	}
	if len(told) != 1 || told[0].OrgSlug != "acme" || waits[0] != 15*time.Minute {
		t.Fatalf("told = %+v waits = %v, want acme after 15m", told, waits)
	}
	if len(tr.releases) != 0 {
		t.Fatalf("releases = %+v, want none", tr.releases)
	}
	if got := reg.Get(metricDecisionNotices, map[string]string{"result": "sent"}); got != 1 {
		t.Fatalf("notices{sent} = %v, want 1", got)
	}
}

// TestCheckDecisionsReleasesAFailedNotice: a notice that fails gives its claim
// back (same Organization, sequence and time) so the next sweep tries again.
func TestCheckDecisionsReleasesAFailedNotice(t *testing.T) {
	tr := &fakeTracker{late: []store.Decision{lateDecision("acme", 5)}}
	s, reg := decisionSync(tr)
	s.DecisionWait = 3 * time.Minute
	s.NotApplied = func(context.Context, store.Decision, time.Duration) error { return errors.New("smtp down") }
	if got := s.CheckDecisions(context.Background()); got != 0 {
		t.Fatalf("CheckDecisions = %d, want 0", got)
	}
	if !tr.before[0].Equal(decisionClock.Add(-3 * time.Minute)) {
		t.Fatalf("asked for decisions before %v, want the DecisionWait of 3m", tr.before[0])
	}
	if len(tr.releases) != 1 || tr.releases[0] != tr.claims[0] {
		t.Fatalf("releases = %+v, want the claim %+v given back", tr.releases, tr.claims)
	}
	if got := reg.Get(metricDecisionNotices, map[string]string{"result": "failed"}); got != 1 {
		t.Fatalf("notices{failed} = %v, want 1", got)
	}
}

// TestCheckDecisionsWithoutNotifierLogs: with no NotApplied the decision is
// logged and counted as such, never as sent.
func TestCheckDecisionsWithoutNotifierLogs(t *testing.T) {
	tr := &fakeTracker{late: []store.Decision{lateDecision("acme", 5)}}
	s, reg := decisionSync(tr)
	if got := s.CheckDecisions(context.Background()); got != 1 {
		t.Fatalf("CheckDecisions = %d, want 1", got)
	}
	if got := reg.Get(metricDecisionNotices, map[string]string{"result": "logged"}); got != 1 {
		t.Fatalf("notices{logged} = %v, want 1", got)
	}
	if got := reg.Get(metricDecisionNotices, map[string]string{"result": "sent"}); got != 0 {
		t.Fatalf("notices{sent} = %v, want 0", got)
	}
}

// TestCheckDecisionsStoreErrors: a failed list or claim is counted as an
// error and tells nobody; with no tracker the sweep does nothing.
func TestCheckDecisionsStoreErrors(t *testing.T) {
	called := 0
	notice := func(context.Context, store.Decision, time.Duration) error { called++; return nil }

	tr := &fakeTracker{lateErr: errors.New("db down")}
	s, reg := decisionSync(tr)
	s.NotApplied = notice
	if got := s.CheckDecisions(context.Background()); got != 0 {
		t.Fatalf("list error: CheckDecisions = %d, want 0", got)
	}
	tr2 := &fakeTracker{late: []store.Decision{lateDecision("acme", 5)}, claimErr: errors.New("db down")}
	s2, reg2 := decisionSync(tr2)
	s2.NotApplied = notice
	if got := s2.CheckDecisions(context.Background()); got != 0 {
		t.Fatalf("claim error: CheckDecisions = %d, want 0", got)
	}
	if called != 0 {
		t.Fatalf("NotApplied called %d times on store errors, want 0", called)
	}
	if reg.Get(metricDecisionNotices, map[string]string{"result": "error"}) != 1 || reg2.Get(metricDecisionNotices, map[string]string{"result": "error"}) != 1 {
		t.Fatal("store errors must be counted as result=error")
	}
	if got := (&OrgSync{}).CheckDecisions(context.Background()); got != 0 {
		t.Fatalf("no tracker: CheckDecisions = %d, want 0", got)
	}
}

// TestSyncOrganizationInternalMarksTheDecision: the Sovereign's own
// Organization (spec.kind = internal) has the decision it carries marked too.
func TestSyncOrganizationInternalMarksTheDecision(t *testing.T) {
	tr := &fakeTracker{marked: 1}
	s, _ := decisionSync(tr)
	org := orgUnstructured("openova", func(spec map[string]any) { spec["kind"] = "internal" })
	org.SetAnnotations(map[string]string{decisionIDAnnotation: "dec-1", decisionSeqAnnotation: "4"})
	if err := s.SyncOrganization(context.Background(), org); err != nil {
		t.Fatal(err)
	}
	want := markCall{"openova", "dec-1", 4, decisionClock}
	if len(tr.marks) != 1 || tr.marks[0] != want {
		t.Fatalf("marks = %+v, want [%+v]", tr.marks, want)
	}
}

// TestCheckDecisionsMarksAgainWhatTheSyncCouldNot: a decision the sync saw
// carried but could not mark is marked again by the sweep before it looks for
// decisions not applied; while the store still refuses the mark, the decision
// the Organization carries is never claimed nor reported, and a later one it
// does not carry still is.
func TestCheckDecisionsMarksAgainWhatTheSyncCouldNot(t *testing.T) {
	tr := &fakeTracker{markErr: errors.New("db down")}
	s, reg := decisionSync(tr)
	told := 0
	s.NotApplied = func(context.Context, store.Decision, time.Duration) error { told++; return nil }
	org := annotated("acme", map[string]string{decisionIDAnnotation: "dec-acme", decisionSeqAnnotation: "5"})
	if err := s.SyncOrganization(context.Background(), org); err != nil {
		t.Fatal(err)
	}

	// The store is still down: the sweep tries the mark again and keeps
	// quiet about the decision acme carries (and one it overtakes).
	older := lateDecision("acme", 4)
	older.ID = "dec-older"
	tr.late = []store.Decision{lateDecision("acme", 5), older}
	if got := s.CheckDecisions(context.Background()); got != 0 || told != 0 || len(tr.claims) != 0 {
		t.Fatalf("store down: reported %d, told %d, claims %+v; want none", got, told, tr.claims)
	}
	if got := len(tr.marksOf("acme")); got != 2 {
		t.Fatalf("marks of acme = %d, want the sync's and the sweep's", got)
	}
	if got := reg.Get(metricDecisionsCarried, map[string]string{"result": "error"}); got != 2 {
		t.Fatalf("carried{error} = %v, want 2", got)
	}

	// A decision recorded after the one acme carries is still reported.
	newer := lateDecision("acme", 6)
	newer.ID = "dec-newer"
	tr.late = []store.Decision{newer}
	if got := s.CheckDecisions(context.Background()); got != 1 || told != 1 {
		t.Fatalf("newer decision: reported %d, told %d; want 1 and 1", got, told)
	}

	// The store is back: the sweep marks the decision once and forgets it.
	tr.setMarkErr(nil)
	tr.late = nil
	s.CheckDecisions(context.Background())
	marks := tr.marksOf("acme")
	if len(marks) != 4 || marks[3] != (markCall{"acme", "dec-acme", 5, decisionClock}) {
		t.Fatalf("marks of acme = %+v, want the sweep to mark dec-acme with seq 5", marks)
	}
	s.CheckDecisions(context.Background())
	if got := len(tr.marksOf("acme")); got != 4 {
		t.Fatalf("marks of acme = %d after a marked sweep, want no further mark", got)
	}
}

// TestRunStartsTheDecisionSweep: Run with a tracker sweeps on its own — the
// decision not applied reaches NotApplied, and a mark the informer's sync
// could not make is made by the sweep.
func TestRunStartsTheDecisionSweep(t *testing.T) {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{OrganizationGVR: "OrganizationList"},
		annotated("acme", map[string]string{decisionIDAnnotation: "dec-7"}))
	tr := &fakeTracker{markErr: errors.New("db down"), late: []store.Decision{lateDecision("bank", 5)}}
	told := make(chan string, 1)
	s := &OrgSync{Dyn: dyn, Repo: newFakeRepo(), Metrics: metrics.New(), Resync: time.Hour, Decisions: tr, sweepEvery: 10 * time.Millisecond,
		NotApplied: func(_ context.Context, d store.Decision, _ time.Duration) error {
			select {
			case told <- d.OrgSlug:
			default:
			}
			return nil
		}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)

	select {
	case org := <-told:
		if org != "bank" {
			t.Fatalf("told about %q, want bank", org)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run never swept the decisions not applied")
	}
	waitFor(t, 5*time.Second, "the informer's sync to try marking dec-7", func() bool { return len(tr.marksOf("acme")) > 0 })
	tr.setMarkErr(nil)
	waitFor(t, 5*time.Second, "the sweep to mark dec-7 again once the store is back", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, left := s.unmarked["acme"]
		return !left && len(tr.marksOf("acme")) > 1
	})
}

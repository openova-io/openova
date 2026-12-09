package evaluators

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The engine publishes a row only when it changed. Since CMP-111 it judged
// on events, and it republished every row of a subject on every event of
// it, also when only the status moved: 200 status-only events republished
// 700 unchanged rows, and the compliance stream of the pre-merge install
// read 33,000 to 45,000 frames in two minutes. These tests count the rows
// exactly, for every evaluator cmd/api wires.

// wiredEvaluators are the evaluators of cmd/api/evaluators_wire.go.
func wiredEvaluators(cfg Config) []Evaluator {
	return []Evaluator{
		OnPods(NewHPAEvaluator(cfg)), OnPods(NewOTelEvaluator(cfg)), OnPods(NewHubbleEvaluator(cfg)),
		OnPods(NewHarborEvaluator(cfg)), OnPods(NewFluxEvaluator(cfg)), NewBackupEvaluator(cfg),
		OnPods(NewStabilityEvaluator(cfg)), NewCertificateEvaluator(cfg), NewGitOpsEvaluator(cfg),
		NewContinuityEvaluator(cfg),
	}
}

// floodScene is one cluster with six subjects: the Pod acme/web-abc, the
// Deployment acme/web that mounts no claim, the StatefulSet acme/db that the
// Velero schedule daily covers, with the run daily-1 ten hours ago, the
// Certificate acme/web-tls, Ready and valid for 60 days, the HelmRelease
// flux-system/web, Ready, and the Application acme/shop that the Continuum
// continuum/shop governs, Healthy and converged.
type floodScene struct {
	cfg                       Config
	snap                      *fakeSnapshot
	pod, dep, sts, sched, run *unstructured.Unstructured
	cert, rel, app, cr        *unstructured.Unstructured
	events                    chan Event
	rec                       *recorder
	stop                      func()
	startRows                 int
	podPolicies, stsPolicies  []string
	finished                  time.Time
	deadline                  time.Time
}

// startFloodScene starts the wired evaluators over the scene, with the clock
// now, and waits until the first judgement of every subject is published.
// The run daily-1 finished ten hours before backupNow.
func startFloodScene(t *testing.T, now func() time.Time, opts ...func(*Config)) *floodScene {
	t.Helper()
	s := &floodScene{cfg: Config{Logger: quietLogger(), HarborDomain: "harbor.openova.io", Now: now}}
	for _, o := range opts {
		o(&s.cfg)
	}
	s.finished = backupNow.Add(-10 * time.Hour)
	s.pod = uPod("acme", "web-abc", withContainerImages("harbor.openova.io/proxy/web:1"))
	s.dep = deployment("acme", "web", false)
	s.sts = statefulSet("acme", "db", map[string]any{"app": "db"})
	s.sched = veleroSchedule("daily", "0 2 * * *", map[string]any{"includedNamespaces": []any{"acme"}})
	s.run = veleroBackup("daily-1", "daily", "Completed", s.finished)
	s.cert = obj("cert-manager.io/v1", "Certificate", "acme", "web-tls", nil, nil,
		ready("True", "Ready", "", map[string]any{"notAfter": backupNow.Add(60 * 24 * time.Hour).Format(time.RFC3339)}))
	s.rel = obj("helm.toolkit.fluxcd.io/v2", "HelmRelease", "flux-system", "web", nil, nil, ready("True", "UpgradeSucceeded", "", nil))
	s.app = application("acme", "shop")
	s.cr = continuum("continuum", "shop", "acme/shop", continuumStatus("Healthy", true, "promoted"))
	s.snap = &fakeSnapshot{by: map[string][]*unstructured.Unstructured{
		"pod": {s.pod}, "deployment": {s.dep}, "statefulset": {s.sts}, "cnpgcluster": {},
		"veleroschedule": {s.sched}, "velerobackup": {s.run}, "cnpgscheduledbackup": {}, "cnpgbackup": {},
		"horizontalpodautoscaler": {}, "replicaset": {}, "certificate": {s.cert}, "helmrelease": {s.rel}, "kustomization": {},
		"application": {s.app}, "continuum": {s.cr},
	}}
	s.rec = &recorder{}
	s.events = make(chan Event) // unbuffered: a send returns once the engine took it, so the event before it is handled
	_, s.stop = runEngine(t, s.cfg, wiredEvaluators(s.cfg), s.rec, map[string]*fakeSnapshot{"alpha": s.snap}, s.events)
	t.Cleanup(s.stop)
	s.settle()
	start := s.rec.Snapshot()
	s.startRows = len(start)
	shop := 0
	for _, e := range start {
		switch e.report.Resource.Name {
		case "web-abc":
			s.podPolicies = append(s.podPolicies, e.report.Policy)
		case "db":
			s.stsPolicies = append(s.stsPolicies, e.report.Policy)
		case "shop":
			if e.report.Policy == CheckContinuityHealthy && e.report.Result == ResultPass {
				shop++
			}
		}
		if e.report.Resource.Name == "db" && e.report.Policy == CheckBackupRecent {
			s.deadline = e.report.NextChange.Time
		}
	}
	// The first judgement: six rows of the Pod, two of each backup subject,
	// one of the Certificate, one of the HelmRelease and the one
	// continuity-healthy pass of the Application.
	if s.startRows != 13 || len(s.podPolicies) != 6 || len(s.stsPolicies) != 2 || s.deadline.IsZero() || shop != 1 {
		t.Fatalf("first judgement: %d rows (Pod %v, StatefulSet %v, deadline %v, %d continuity-healthy pass of shop), want 13: 6 of the Pod, 2 of the Deployment, 2 of the StatefulSet with a deadline, 1 of the Certificate, 1 of the HelmRelease, 1 pass of the Application shop: %s",
			s.startRows, s.podPolicies, s.stsPolicies, s.deadline, shop, describe(start))
	}
	return s
}

// settle returns once the engine handled every event sent before it: it
// sends an event the engine ignores twice through the unbuffered channel.
func (s *floodScene) settle() {
	for range 2 {
		s.events <- Event{Cluster: "alpha", Kind: "settle"}
	}
}

// statusOnly returns event i of a stream of status-only updates: of every
// subject, of the schedule, of the run and of the Continuum. No verdict
// depends on them.
func (s *floodScene) statusOnly(i int) []Event {
	with := func(o *unstructured.Unstructured, value int64, field ...string) *unstructured.Unstructured {
		c := o.DeepCopy()
		_ = unstructured.SetNestedField(c.Object, value, append([]string{"status"}, field...)...)
		return c
	}
	n := int64(i)
	return []Event{
		{Cluster: "alpha", Kind: "pod", Object: with(s.pod, n, "restartCount")},
		{Cluster: "alpha", Kind: "deployment", Object: with(s.dep, n%2, "availableReplicas")},
		{Cluster: "alpha", Kind: "statefulset", Object: with(s.sts, n%2, "readyReplicas")},
		{Cluster: "alpha", Kind: "veleroschedule", Object: with(s.sched, n, "observedGeneration")},
		{Cluster: "alpha", Kind: "velerobackup", Object: with(s.run, n, "progress", "itemsBackedUp")},
		{Cluster: "alpha", Kind: "certificate", Object: with(s.cert, n, "revision")},
		{Cluster: "alpha", Kind: "helmrelease", Object: with(s.rel, n, "observedGeneration")},
		{Cluster: "alpha", Kind: "application", Object: with(s.app, n, "observedGeneration")},
		{Cluster: "alpha", Kind: "continuum", Object: with(s.cr, n, "observedGeneration")},
	}
}

// flood sends n rounds of status-only events and waits until they are
// handled. The events of the kinds in gone are left out: those objects left.
func (s *floodScene) flood(n int, gone ...string) {
	for i := range n {
		for _, ev := range s.statusOnly(i) {
			if !slices.Contains(gone, ev.Kind) {
				s.events <- ev
			}
		}
	}
	s.settle()
}

// since returns the rows published after the first judgement.
func (s *floodScene) since() []recordedEntry { return s.rec.Snapshot()[s.startRows:] }

// describe lists rows as kind/name policy=result, deleted ones marked.
func describe(rows []recordedEntry) string {
	out := make([]string, 0, len(rows))
	for _, e := range rows {
		mark := ""
		if e.report.Deleted {
			mark = " (deleted)"
		}
		out = append(out, fmt.Sprintf("%s/%s %s=%s%s", e.report.Resource.Kind, e.report.Resource.Name, e.report.Policy, e.report.Result, mark))
	}
	return "[" + strings.Join(out, ", ") + "]"
}

// fixedNow is the clock of the tests whose deadlines must not come.
func fixedNow() time.Time { return backupNow }

// (1) N status-only events over the subjects publish no row after the first
// judgement.
func TestEngine_StatusOnlyEventsPublishNoRow(t *testing.T) {
	s := startFloodScene(t, fixedNow)
	const n = 100
	s.flood(n)
	if got := s.since(); len(got) != 0 {
		t.Fatalf("%d status-only events over 6 subjects, a schedule, a run and a Continuum published %d rows after the first judgement, want 0: %s",
			9*n, len(got), describe(got))
	}
}

// (2) A changed verdict publishes exactly its own row: a Pod whose image
// leaves the Harbor proxy, and a newer run of the schedule that failed.
func TestEngine_ChangedVerdictPublishesExactlyItsRow(t *testing.T) {
	s := startFloodScene(t, fixedNow)
	s.flood(10)
	moved := uPod("acme", "web-abc", withContainerImages("docker.io/library/web:1"))
	s.events <- Event{Cluster: "alpha", Kind: "pod", Object: moved}
	s.settle()
	got := s.since()
	if len(got) != 1 || got[0].report.Policy != "harbor-proxy-pull" || got[0].report.Result != ResultFail || got[0].report.Deleted || got[0].report.Resource.Name != "web-abc" {
		t.Fatalf("the image left the Harbor proxy: rows %s, want exactly the one harbor-proxy-pull row of web-abc, fail", describe(got))
	}

	failed := veleroBackup("daily-2", "daily", "PartiallyFailed", s.finished.Add(8*time.Hour))
	s.snap.by["velerobackup"] = []*unstructured.Unstructured{s.run, failed} // the engine reads the cache between events only
	s.events <- Event{Cluster: "alpha", Kind: "velerobackup", Object: failed}
	s.settle()
	got = s.since()[1:]
	if len(got) != 1 || got[0].report.Policy != CheckBackupRecent || got[0].report.Result != ResultFail || got[0].report.Resource.Name != "db" {
		t.Fatalf("the newest run failed: rows %s, want exactly the one backup-recent row of db, fail (backup-schedule-declared did not change)", describe(got))
	}
}

// (3) A deleted object withdraws exactly its rows, each once, and nothing else.
func TestEngine_DeletionWithdrawsExactlyItsRows(t *testing.T) {
	s := startFloodScene(t, fixedNow)
	s.flood(10)
	s.snap.by["pod"] = nil
	s.events <- Event{Cluster: "alpha", Kind: "pod", Object: s.pod, Deleted: true}
	s.settle()
	assertWithdrawn(t, "the Pod web-abc", s.since(), "web-abc", s.podPolicies)

	s.snap.by["statefulset"] = nil
	s.events <- Event{Cluster: "alpha", Kind: "statefulset", Object: s.sts, Deleted: true}
	s.settle()
	assertWithdrawn(t, "the StatefulSet db", s.since()[len(s.podPolicies):], "db", s.stsPolicies)

	s.flood(10, "pod", "statefulset") // the schedule and the run still name db, which the cache no longer holds
	if got := s.since()[len(s.podPolicies)+len(s.stsPolicies):]; len(got) != 0 {
		t.Fatalf("after the deletions status-only events published %s, want nothing", describe(got))
	}
}

// assertWithdrawn checks that rows are exactly one deleted row of name for
// each of policies.
func assertWithdrawn(t *testing.T, what string, rows []recordedEntry, name string, policies []string) {
	t.Helper()
	var got []string
	for _, e := range rows {
		if !e.report.Deleted || e.report.Resource.Name != name {
			t.Fatalf("deleting %s published %s, want only deleted rows of %s", what, describe(rows), name)
		}
		got = append(got, e.report.Policy)
	}
	want := append([]string(nil), policies...)
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("deleting %s withdrew %v, want each of %v once", what, got, want)
	}
}

// (4) A deadline that passes publishes exactly the flipped verdict: the run
// of the StatefulSet becomes too old, backup-recent turns to fail and
// backup-schedule-declared stays as it was.
func TestEngine_DeadlinePublishesExactlyTheFlippedVerdicts(t *testing.T) {
	dl, _, err := BackupDeadline("0 2 * * *", false, backupNow.Add(-10*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	base := dl.Add(-400 * time.Millisecond) // the clock runs from 400 ms before the deadline of the run
	s := startFloodScene(t, func() time.Time { return base.Add(time.Since(t0)) })
	if !s.deadline.Equal(dl) {
		t.Fatalf("the deadline of backup-recent is %v, want %v", s.deadline, dl)
	}
	s.flood(5)
	if !waitFor(3*time.Second, func() bool { return len(s.since()) >= 1 }) {
		t.Fatal("the deadline passed and published nothing")
	}
	time.Sleep(100 * time.Millisecond)
	s.settle()
	got := s.since()
	if len(got) != 1 || got[0].report.Policy != CheckBackupRecent || got[0].report.Result != ResultFail || got[0].report.Resource.Name != "db" || got[0].report.Deleted {
		t.Fatalf("at the deadline: rows %s, want exactly the one backup-recent row of db, fail", describe(got))
	}
}

// assertEachOnce checks that rows are exactly one row, not deleted, of each
// first-judgement row of the scene but the rows named in except
// ("<name> <policy>").
func (s *floodScene) assertEachOnce(t *testing.T, what string, rows []recordedEntry, except ...string) {
	t.Helper()
	var got, want []string
	for _, e := range rows {
		if e.report.Deleted {
			t.Fatalf("%s published %s, want no deleted row", what, describe(rows))
		}
		got = append(got, e.report.Resource.Name+" "+e.report.Policy)
	}
	for _, e := range s.rec.Snapshot()[:s.startRows] {
		if row := e.report.Resource.Name + " " + e.report.Policy; !slices.Contains(except, row) {
			want = append(want, row)
		}
	}
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s published %s, want each of %v once", what, describe(rows), want)
	}
}

// (5) The fanout dropped events for the consumer of the rows: the rows reach
// the read model as events only, so the next evaluation of each subject
// sends each of its rows again, once; then status-only events send nothing.
// Before, a dropped row was never sent again while its verdict held.
func TestEngine_SignalledDropSendsEachRowAgainOnce(t *testing.T) {
	var dropped atomic.Uint64
	s := startFloodScene(t, fixedNow, func(c *Config) { c.Dropped = dropped.Load })
	s.flood(10)
	if got := s.since(); len(got) != 0 {
		t.Fatalf("no drop: status-only events published %s, want nothing", describe(got))
	}
	dropped.Add(3)
	s.flood(1)
	s.assertEachOnce(t, "the first events after a drop", s.since())
	s.flood(10)
	s.assertEachOnce(t, "more status-only events after the rows were sent again", s.since())
}

// (6) A kept row counts as received for ResendAfter only: the first event
// after it sends the row again, once, so a row lost without a signal (sent
// before the consumer listened, for one) comes back. A row of the same
// subject and evaluator published since is not sent again with it.
func TestEngine_RowOlderThanResendAfterIsSentAgain(t *testing.T) {
	var offset atomic.Int64
	clock := func() time.Time { return backupNow.Add(time.Duration(offset.Load())) }
	s := startFloodScene(t, clock, func(c *Config) { c.ResendAfter = time.Minute })
	offset.Store(int64(30 * time.Second))
	failed := veleroBackup("daily-2", "daily", "PartiallyFailed", s.finished.Add(8*time.Hour))
	s.snap.by["velerobackup"] = []*unstructured.Unstructured{s.run, failed} // the engine reads the cache between events only
	s.events <- Event{Cluster: "alpha", Kind: "velerobackup", Object: failed}
	s.settle()
	if got := s.since(); len(got) != 1 || got[0].report.Policy != CheckBackupRecent || got[0].report.Result != ResultFail || got[0].report.Resource.Name != "db" {
		t.Fatalf("a newer run of db failed 30s after the first judgement: rows %s, want the one backup-recent row of db, fail", describe(got))
	}
	offset.Store(int64(59 * time.Second))
	s.flood(5)
	if got := s.since()[1:]; len(got) != 0 {
		t.Fatalf("59s after the first judgement, ResendAfter 1m: published %s, want nothing", describe(got))
	}
	offset.Store(int64(61 * time.Second))
	s.flood(1)
	s.assertEachOnce(t, "the first events 61s after the first judgement", s.since()[1:], "db "+CheckBackupRecent)
	s.flood(5)
	s.assertEachOnce(t, "more status-only events within ResendAfter of the resend", s.since()[1:], "db "+CheckBackupRecent)
}

// (7) The kept rows of a subject none of whose rows was published within
// ResendAfter are forgotten: a removed cluster sends no event and a dropped
// deletion reaches no evaluation, so nothing else would remove them.
func TestEngine_ReconcileForgetsRowsOlderThanResendAfter(t *testing.T) {
	now := backupNow
	e, err := NewEngine(Config{Logger: quietLogger(), Now: func() time.Time { return now }, ResendAfter: time.Minute},
		wiredEvaluators(Config{}), &recorder{},
		func(string) (Snapshot, []string, error) { return nil, nil, nil },
		func(map[string]struct{}) (<-chan Event, func()) { return nil, func() {} })
	if err != nil {
		t.Fatal(err)
	}
	row := func(at time.Time) SyntheticReport { return SyntheticReport{Policy: "p", Time: metav1.NewTime(at)} }
	removed := deadlineKey{"gone", 0, SubjectKey{Kind: "pod", Namespace: "acme", Name: "a"}}
	live := deadlineKey{"alpha", 0, SubjectKey{Kind: "pod", Namespace: "acme", Name: "b"}}
	e.published[removed] = keptRows{rows: []SyntheticReport{row(now)}}
	e.reconcile()
	now = now.Add(61 * time.Second)
	e.published[live] = keptRows{rows: []SyntheticReport{row(now.Add(-2 * time.Minute)), row(now.Add(-time.Second))}}
	e.reconcile()
	if _, ok := e.published[removed]; ok {
		t.Fatal("the rows of a subject published 61s ago, ResendAfter 1m, are kept")
	}
	if _, ok := e.published[live]; !ok {
		t.Fatal("a subject with a row published 1s ago lost its kept rows")
	}
}

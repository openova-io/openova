package main

import (
	"context"
	"testing"
	"time"

	"github.com/openova-io/openova/products/ops-records/internal/api"
	"github.com/openova-io/openova/products/ops-records/internal/correlate"
	"github.com/openova-io/openova/products/ops-records/internal/ids"
	"github.com/openova-io/openova/products/ops-records/internal/judge"
	"github.com/openova-io/openova/products/ops-records/internal/store"
)

var waits = correlate.Policy{Batch: 60 * time.Second, UrgentBatch: 15 * time.Second}

// pending writes one pending signal of acme on cluster c1, last seen at seen.
func pending(t *testing.T, s *store.Memory, seen time.Time) string {
	t.Helper()
	id := ids.New()
	if err := s.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		return tx.InsertSignal(ctx, store.Signal{ID: id, Organization: "acme", Source: store.SourceAlert, Kind: "pod-crash-loop",
			EntityKind: "deployment", EntityRef: "acme/web", Cluster: "c1", SeverityFloor: 3, Title: "web restarts",
			Fingerprint: "alert/c1/" + id, State: store.SignalOpen, FirstSeen: seen, LastSeen: seen})
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestDeciderByRulesAlone(t *testing.T) {
	s := store.NewMemory()
	cfg, err := goodServeConfig(`{"investigator":{"agent":"investigator","lane":"deciding","deadlineSeconds":300,"tokenTier":"viewer","tokenTTLSeconds":1800}}`,
		`{"deciding":2}`)
	if err != nil {
		t.Fatal(err)
	}
	d, err := newDecider(s, cfg, api.NewHub(), t.Logf)
	if err != nil || d.busy != nil {
		t.Fatalf("a policy without the correlator did not choose the rules alone: %v", err)
	}
	id := pending(t, s, time.Now().Add(-2*time.Minute))
	if err := d.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	sg, _ := s.GetSignal(context.Background(), "acme", id)
	if sg.IncidentID == "" {
		t.Fatal("the rules did not decide a due batch")
	}
	if _, found, err := d.next(context.Background()); found || err != nil {
		t.Fatalf("a decided batch is still pending: %v %v", found, err)
	}
}

func TestDeciderWithTheCorrelator(t *testing.T) {
	cfg, err := goodServeConfig("", "")
	if err != nil {
		t.Fatal(err)
	}
	d, err := newDecider(store.NewMemory(), cfg, api.NewHub(), t.Logf)
	if err != nil || d.busy == nil {
		t.Fatalf("a policy with the correlator did not choose the judge: %v", err)
	}
	d.close()
}

// roundFixture writes, for acme, two open incidents that share the entity deployment acme/web,
// a resolved incident with a cleared signal of fingerprint alert/c1/db, and an open incident on
// another entity whose open signal of that fingerprint was seen after the resolution. It returns
// the identifiers of the four incidents in that order.
func roundFixture(t *testing.T, s *store.Memory) (first, second, resolvedID, recurring string) {
	t.Helper()
	now := time.Now()
	first, second, resolvedID, recurring = ids.NewIncident(), ids.NewIncident(), ids.NewIncident(), ids.NewIncident()
	resolvedAt := now.Add(-time.Hour)
	incident := func(id string, opened time.Duration) store.Incident {
		return store.Incident{ID: id, Organization: "acme", Title: "web restarts", Severity: 3, SeveritySetBy: store.ByRules,
			State: store.IncidentOpen, OpenedBy: store.ByRules, OpenedAt: now.Add(opened)}
	}
	gone := incident(resolvedID, -2*time.Hour)
	gone.State, gone.ResolvedAt = store.IncidentResolved, &resolvedAt
	signal := func(in, entity, fingerprint, state string, seen time.Duration) store.Signal {
		return store.Signal{ID: ids.New(), Organization: "acme", Source: store.SourceAlert, Kind: "pod-crash-loop",
			EntityKind: "deployment", EntityRef: entity, Cluster: "c1", SeverityFloor: 3, Title: "restarts",
			Fingerprint: fingerprint, State: state, FirstSeen: now.Add(seen), LastSeen: now.Add(seen), IncidentID: in}
	}
	if err := s.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		for _, in := range []store.Incident{incident(first, -30*time.Minute), incident(second, -20*time.Minute), gone,
			incident(recurring, -10*time.Minute)} {
			if err := tx.InsertIncident(ctx, in); err != nil {
				return err
			}
		}
		for _, sg := range []store.Signal{signal(first, "acme/web", "alert/c1/web-a", store.SignalOpen, -30*time.Minute),
			signal(second, "acme/web", "alert/c1/web-b", store.SignalOpen, -20*time.Minute),
			signal(resolvedID, "acme/db", "alert/c1/db", store.SignalCleared, -90*time.Minute),
			signal(recurring, "acme/db", "alert/c1/db", store.SignalOpen, -5*time.Minute)} {
			if err := tx.InsertSignal(ctx, sg); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return first, second, resolvedID, recurring
}

func TestDeciderGroupsAndLinksByRulesAlone(t *testing.T) {
	s := store.NewMemory()
	cfg, err := goodServeConfig(`{"investigator":{"agent":"investigator","lane":"deciding","deadlineSeconds":300,"tokenTier":"viewer","tokenTTLSeconds":1800}}`,
		`{"deciding":2}`)
	if err != nil {
		t.Fatal(err)
	}
	d, err := newDecider(s, cfg, api.NewHub(), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	first, second, resolvedID, recurring := roundFixture(t, s)
	if err := d.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	get := func(id string) store.Incident {
		t.Helper()
		in, err := s.GetIncident(context.Background(), "acme", id)
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	if in := get(second); in.ParentID != first {
		t.Fatalf("the incident sharing an entity has parent %q, want %s", in.ParentID, first)
	}
	if in := get(first); in.ParentID != "" {
		t.Fatalf("the first incident has parent %q, want none", in.ParentID)
	}
	gone, again := get(resolvedID), get(recurring)
	if again.ProblemID == "" || again.ProblemID != gone.ProblemID {
		t.Fatalf("the recurrence links problem %q and the incident it repeats %q, want one problem record",
			again.ProblemID, gone.ProblemID)
	}
	if _, err := s.GetProblem(context.Background(), "acme", again.ProblemID); err != nil {
		t.Fatalf("the linked problem record: %v", err)
	}
	if js, err := s.ListJudgements(context.Background(), store.JudgementFilter{Organization: "acme"}); err != nil || len(js) != 0 {
		t.Fatalf("the rules alone asked %d questions: %v", len(js), err)
	}
}

func TestDeciderAsksTheCoordinatorAndTheProblemManager(t *testing.T) {
	s := store.NewMemory()
	cfg, err := goodServeConfig(`{"coordinator":{"agent":"coordinator","lane":"deciding","deadlineSeconds":120,"tokenTier":"viewer","tokenTTLSeconds":1800},`+
		`"problem-manager":{"agent":"problem-manager","lane":"background","deadlineSeconds":300,"tokenTier":"viewer","tokenTTLSeconds":1800}}`,
		`{"deciding":2,"background":1}`)
	if err != nil {
		t.Fatal(err)
	}
	d, err := newDecider(s, cfg, api.NewHub(), t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if d.busy != nil {
		t.Fatal("a policy without the correlator chose the correlator's judge for the batches")
	}
	_, second, _, recurring := roundFixture(t, s)
	err = d.tick(context.Background())
	d.close()
	if err != nil {
		t.Fatal(err)
	}
	js, err := s.ListJudgements(context.Background(), store.JudgementFilter{Organization: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	asked := map[string]string{}
	for _, j := range js {
		asked[j.Judge] = j.SubjectKind + " " + j.SubjectID
	}
	want := map[string]string{judge.Coordinator: judge.SubjectCluster + " " + second,
		judge.ProblemManager: judge.SubjectRecurrence + " " + recurring}
	if len(js) != len(want) || asked[judge.Coordinator] != want[judge.Coordinator] ||
		asked[judge.ProblemManager] != want[judge.ProblemManager] {
		t.Fatalf("asked %v, want %v", asked, want)
	}
}

func TestNextBatch(t *testing.T) {
	s := store.NewMemory()
	seen := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	d := &decider{store: s, batches: waits}
	if _, found, err := d.next(context.Background()); found || err != nil {
		t.Fatalf("no pending signal: %v %v", found, err)
	}
	pending(t, s, seen)
	if next, found, _ := d.next(context.Background()); !found || !next.Equal(seen.Add(waits.Batch)) {
		t.Fatalf("the rules: next %v %v", next, found)
	}
	// With the judge, a batch's last decision counts from its newest judgement's answer.
	answered := seen.Add(5 * time.Minute)
	if err := s.InTx(context.Background(), func(ctx context.Context, tx store.Tx) error {
		return tx.InsertJudgement(ctx, store.Judgement{ID: ids.New(), Organization: "acme", Judge: judge.Correlator,
			SubjectKind: judge.SubjectBatch, SubjectID: "cluster/c1", Outcome: store.OutcomeApplied, AskedAt: seen,
			DeadlineAt: seen.Add(time.Minute), Answer: []byte(`{"decisions":[]}`), AnsweredAt: &answered})
	}); err != nil {
		t.Fatal(err)
	}
	busy := false
	d.busy = func(org, kind, subject string) bool { return busy && org == "acme" && subject == "cluster/c1" }
	if next, found, _ := d.next(context.Background()); !found || !next.Equal(answered.Add(waits.Batch)) {
		t.Fatalf("the judge: next %v %v", next, found)
	}
	busy = true
	if _, found, _ := d.next(context.Background()); found {
		t.Fatal("a batch with a question in flight was counted")
	}
}

// TestDeciderWaits drives the decider's rounds, store and clock from the test alone. A round
// begins in tick and reads the store after it (next), so tick hands each round to the test and
// holds it there: the test writes the round's pending signals only while the round is held, never
// while a round reads the store. A round is handed over only after the one before it has ended,
// so every round reads exactly the signals the test wrote for it, and the test reads each round's
// wait before it wakes the next round.
func TestDeciderWaits(t *testing.T) {
	s := store.NewMemory()
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	rounds := make(chan chan struct{})
	timers := make(chan time.Duration, 4)
	d := &decider{store: s, batches: waits, woken: make(chan struct{}, 1), logf: t.Logf,
		now: func() time.Time { return now },
		tick: func(ctx context.Context) error {
			release := make(chan struct{})
			select {
			case rounds <- release:
			case <-ctx.Done():
				return nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil
		},
		after: func(wait time.Duration) <-chan time.Time { timers <- wait; return nil }}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() { d.run(ctx); close(done) }()
	// round takes the round that what began, makes change while that round is held before its
	// read of the store, and lets it go on.
	round := func(what string, change func()) {
		t.Helper()
		select {
		case release := <-rounds:
			change()
			close(release)
		case <-time.After(5 * time.Second):
			t.Fatalf("no decision round after %s", what)
		}
	}
	timer := func(what string) time.Duration {
		t.Helper()
		select {
		case wait := <-timers:
			return wait
		case <-time.After(5 * time.Second):
			t.Fatalf("no wait after %s", what)
			return 0
		}
	}
	round("the start", func() {}) // no pending signal: the round waits for wake alone
	d.wake()
	round("wake", func() {
		if len(timers) != 0 {
			t.Fatalf("the round without a pending signal waited %s, want the wait for wake alone", <-timers)
		}
		pending(t, s, now.Add(-20*time.Second)) // due in 40 seconds
	})
	if wait := timer("wake"); wait != 40*time.Second {
		t.Fatalf("waited %s for a batch due in 40s", wait)
	}
	d.wake()
	round("the second wake", func() {
		pending(t, s, now.Add(-10*time.Minute)) // due already: the round did not decide it
	})
	if wait := timer("the second wake"); wait != waits.UrgentBatch {
		t.Fatalf("waited %s for a batch the round left due, want the urgent wait", wait)
	}
	cancel()
	<-done
	if len(timers) != 0 {
		t.Fatalf("%d timers more than the rounds needed", len(timers))
	}
}

// goodServeConfig is the serve configuration of testPolicy, with its judges and lanes replaced
// when judges is not empty.
func goodServeConfig(judges, lanes string) (serveConfig, error) {
	raw := testPolicy
	if judges != "" {
		start := len(`{"operationsOrganization":"operations",`)
		raw = raw[:start] + `"agentRuntime":{"urlTemplate":"http://kagent-controller.{organization}.svc.cluster.local:8083/agents/{organization}/{agent}"},` +
			`"judges":` + judges + `,"lanes":` + lanes + `,"batchSeconds":60,"urgentBatchSeconds":15,"turnBudget":{"turns":120,"windowSeconds":3600}}`
	}
	p, err := judge.ParsePolicy([]byte(raw))
	return serveConfig{catalystAPI: "http://127.0.0.1:1", issuer: "https://auth.sovereign.test", policy: p}, err
}

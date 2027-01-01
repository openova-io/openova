package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/adapter/openova"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// outcomeOrg opens a store on a clock the test moves, with the Organization
// customer slug; it returns the store, the customer's id and the clock's hand.
func outcomeOrg(t *testing.T, slug string) (*store.Store, string, *time.Time) {
	t.Helper()
	st, customerID := decisionOrg(t, slug)
	now := decisionClock
	st.SetClock(func() time.Time { return now })
	return st, customerID, &now
}

// decisionsByID returns every decision about slug, by id.
func decisionsByID(t *testing.T, st *store.Store, slug string) map[string]store.Decision {
	t.Helper()
	ds, err := st.DecisionsOf(context.Background(), slug)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]store.Decision{}
	for _, d := range ds {
		out[d.ID] = d
	}
	return out
}

// sameTime reports whether the time p is set and is want.
func sameTime(p *time.Time, want time.Time) bool { return p != nil && p.Equal(want) }

// The Organization carries a decision: that decision is applied from the time
// the adapter saw it, and an earlier one of another id not applied yet is
// superseded by it (the receiver never applies an older sequence, so the
// carried one overtook it), never applied. A decision marked before keeps its
// time; an empty id marks nothing; a sequence of zero marks the decision named
// only.
func TestIntegrationMarkDecisionsCarried(t *testing.T) {
	ctx := context.Background()
	st, _, now := outcomeOrg(t, "acme")
	id1, _ := record(t, st, "acme", store.DecisionSuspend, "unpaid", nil, true)
	*now = now.Add(time.Minute)
	id2, s2 := record(t, st, "acme", store.DecisionResume, "paid", nil, true)
	*now = now.Add(time.Minute)
	id3, s3 := record(t, st, "acme", store.DecisionSuspend, "unpaid again", nil, true)

	seen := decisionClock.Add(time.Hour)
	applied, superseded, err := st.MarkDecisionsCarried(ctx, " ACME ", id2, s2, seen)
	if err != nil || applied != 1 || superseded != 1 {
		t.Fatalf("MarkDecisionsCarried(%s, sequence %d) = %d applied, %d superseded, %v; want 1 and 1", id2, s2, applied, superseded, err)
	}
	got := decisionsByID(t, st, "acme")
	if d := got[id1]; d.AppliedAt != nil || !sameTime(d.SupersededAt, seen) || d.SupersededBy != id2 {
		t.Fatalf("the overtaken decision = %+v; want superseded by %s at %s, not applied", d, id2, seen)
	}
	if d := got[id2]; !sameTime(d.AppliedAt, seen) || d.SupersededAt != nil || d.SupersededBy != "" {
		t.Fatalf("the carried decision = %+v; want applied at %s, not superseded", d, seen)
	}
	if d := got[id3]; d.AppliedAt != nil || d.SupersededAt != nil {
		t.Fatalf("the later decision = %+v; want neither applied nor superseded", d)
	}

	later := seen.Add(time.Hour)
	if applied, superseded, err := st.MarkDecisionsCarried(ctx, "acme", id2, s2, later); err != nil || applied != 0 || superseded != 0 {
		t.Fatalf("marking the same decision again = %d, %d, %v; want 0 and 0", applied, superseded, err)
	}
	got = decisionsByID(t, st, "acme")
	if !sameTime(got[id1].SupersededAt, seen) || !sameTime(got[id2].AppliedAt, seen) {
		t.Fatalf("decisions marked before moved: %+v, %+v; want both kept at %s", got[id1], got[id2], seen)
	}

	if applied, superseded, err := st.MarkDecisionsCarried(ctx, "acme", "", s3, later); err != nil || applied != 0 || superseded != 0 {
		t.Fatalf("a sequence without an id = %d, %d, %v; want nothing marked", applied, superseded, err)
	}
	if applied, superseded, err := st.MarkDecisionsCarried(ctx, "acme", id3, 0, later); err != nil || applied != 1 || superseded != 0 {
		t.Fatalf("MarkDecisionsCarried(id %s, no sequence) = %d, %d, %v; want 1 applied", id3, applied, superseded, err)
	}
	if d := decisionsByID(t, st, "acme")[id3]; !sameTime(d.AppliedAt, later) {
		t.Fatalf("the decision named = %+v; want applied at %s", d, later)
	}

	if applied, superseded, err := st.MarkDecisionsCarried(ctx, "other", id3, s3, later); err != nil || applied != 0 || superseded != 0 {
		t.Fatalf("another Organization's annotation marked %d, %d (%v); want nothing", applied, superseded, err)
	}
}

// The reviewer's case: an engine suspend waits, then the Organization's owner
// resumes it by the owner route at a later time. The Organization carries the
// owner's decision, which the store does not keep; the suspend ends
// superseded, never applied, and nobody is told it was not applied. The
// engine suspending again records a new decision, never the superseded one;
// carried by its own id it is applied, and the first suspend stays superseded.
func TestIntegrationOwnerResumeSupersedesTheWaitingSuspend(t *testing.T) {
	ctx := context.Background()
	st, _, now := outcomeOrg(t, "acme")
	s1ID, s1 := record(t, st, "acme", store.DecisionSuspend, "unpaid", nil, true)

	owner, ownerSeq := "resume-acme-req1", decisionClock.Add(time.Hour).UnixMilli()
	seen := decisionClock.Add(time.Hour + time.Minute)
	applied, superseded, err := st.MarkDecisionsCarried(ctx, "acme", owner, ownerSeq, seen)
	if err != nil || applied != 0 || superseded != 1 {
		t.Fatalf("carrying the owner's resume = %d applied, %d superseded, %v; want 0 and 1", applied, superseded, err)
	}
	if d := decisionsByID(t, st, "acme")[s1ID]; d.AppliedAt != nil || !sameTime(d.SupersededAt, seen) || d.SupersededBy != owner {
		t.Fatalf("the engine suspend = %+v; want superseded by %s at %s and not applied", d, owner, seen)
	}
	if left, err := st.DecisionsNotApplied(ctx, seen.Add(time.Hour)); err != nil || len(left) != 0 {
		t.Fatalf("DecisionsNotApplied = %+v, %v; want none (the suspend is superseded)", left, err)
	}
	if ok, err := st.ClaimDecisionNotice(ctx, "acme", s1, seen); err != nil || ok {
		t.Fatalf("a notice claim on the superseded suspend = %v, %v; want nothing to claim", ok, err)
	}

	*now = seen.Add(time.Minute)
	s2ID, s2 := record(t, st, "acme", store.DecisionSuspend, "unpaid again", nil, true)
	if s2ID == s1ID || s2 <= ownerSeq {
		t.Fatalf("suspending again = %s at %d; want a new decision above the owner's %d, not the superseded %s", s2ID, s2, ownerSeq, s1ID)
	}
	later := seen.Add(time.Hour)
	if applied, superseded, err := st.MarkDecisionsCarried(ctx, "acme", s2ID, s2, later); err != nil || applied != 1 || superseded != 0 {
		t.Fatalf("carrying the later engine suspend = %d, %d, %v; want 1 applied", applied, superseded, err)
	}
	got := decisionsByID(t, st, "acme")
	if d := got[s2ID]; !sameTime(d.AppliedAt, later) || d.SupersededAt != nil {
		t.Fatalf("the later engine suspend = %+v; want applied at %s", d, later)
	}
	if d := got[s1ID]; d.AppliedAt != nil || !sameTime(d.SupersededAt, seen) || d.SupersededBy != owner {
		t.Fatalf("the first suspend = %+v; want it still superseded by %s at %s", d, owner, seen)
	}
}

// The sweep over a real store: an engine suspend the owner's resume overtook
// is superseded and reported to nobody, while a suspend no Organization
// carries is reported once its wait is over.
func TestIntegrationCheckDecisionsSkipsTheSupersededSuspend(t *testing.T) {
	ctx := context.Background()
	st, _, _ := outcomeOrg(t, "acme")
	if _, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "beta", Name: "beta", AdminEmail: "ap@beta.example", Kind: "organization", OrgSlug: "beta"}); err != nil {
		t.Fatal(err)
	}
	s1ID, _ := record(t, st, "acme", store.DecisionSuspend, "unpaid", nil, true)
	betaID, _ := record(t, st, "beta", store.DecisionSuspend, "unpaid", nil, true)

	owner := "resume-acme-req1"
	seen := decisionClock.Add(10 * time.Minute)
	if _, _, err := st.MarkDecisionsCarried(ctx, "acme", owner, seen.UnixMilli(), seen); err != nil {
		t.Fatal(err)
	}
	var told []store.Decision
	o := &openova.OrgSync{
		Decisions: st,
		Now:       func() time.Time { return decisionClock.Add(time.Hour) },
		NotApplied: func(_ context.Context, d store.Decision, _ time.Duration) error {
			told = append(told, d)
			return nil
		},
	}
	if n := o.CheckDecisions(ctx); n != 1 || len(told) != 1 || told[0].ID != betaID {
		t.Fatalf("CheckDecisions = %d, told %+v; want beta's suspend %s only", n, told, betaID)
	}
	if d := decisionsByID(t, st, "acme")[s1ID]; d.AppliedAt != nil || !sameTime(d.SupersededAt, seen) || d.SupersededBy != owner {
		t.Fatalf("acme's suspend = %+v; want superseded by %s, not applied", d, owner)
	}
	if n := o.CheckDecisions(ctx); n != 0 {
		t.Fatalf("the second sweep reported %d; want none (beta was told once)", n)
	}
}

// Per Organization only its newest decision counts, and only when it is
// neither applied nor superseded, nobody was told, and it was recorded at or
// before the limit.
func TestIntegrationDecisionsNotApplied(t *testing.T) {
	ctx := context.Background()
	st, _, now := outcomeOrg(t, "acme")
	if _, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "beta", Name: "beta", AdminEmail: "ap@beta.example", Kind: "organization", OrgSlug: "beta"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "gamma", Name: "gamma", AdminEmail: "ap@gamma.example", Kind: "organization", OrgSlug: "gamma"}); err != nil {
		t.Fatal(err)
	}

	_, _ = record(t, st, "acme", store.DecisionSuspend, "unpaid", nil, true)
	_, betaOld := record(t, st, "beta", store.DecisionSuspend, "unpaid", nil, true)
	until := decisionClock.Add(24 * time.Hour)
	gammaID, gamma := record(t, st, "gamma", store.DecisionOverageStop, "limit", &until, true)
	*now = now.Add(time.Minute)
	acmeID, acmeNew := record(t, st, "acme", store.DecisionResume, "paid", nil, true)
	*now = now.Add(time.Minute)
	betaNewID, betaNew := record(t, st, "beta", store.DecisionResume, "paid", nil, true)
	if _, _, err := st.MarkDecisionsCarried(ctx, "beta", betaNewID, 0, *now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.MarkDecisionsCarried(ctx, "gamma", gammaID, gamma, *now); err != nil {
		t.Fatal(err)
	}

	got, err := st.DecisionsNotApplied(ctx, decisionClock)
	if err != nil || len(got) != 0 {
		t.Fatalf("DecisionsNotApplied(the first minute) = %+v, %v; want none (acme's newest came after it)", got, err)
	}
	got, err = st.DecisionsNotApplied(ctx, *now)
	if err != nil || len(got) != 1 || got[0].ID != acmeID || got[0].Sequence != acmeNew || got[0].OrgSlug != "acme" {
		t.Fatalf("DecisionsNotApplied = %+v, %v; want acme's resume %d only (beta's newest %d is applied over the older %d, gamma is applied)", got, err, acmeNew, betaNew, betaOld)
	}
}

// One claim wins, the decision then leaves the list; a release gives the
// claim back only when it names the claim's time.
func TestIntegrationClaimAndReleaseDecisionNotice(t *testing.T) {
	ctx := context.Background()
	st, _, now := outcomeOrg(t, "acme")
	_, s1 := record(t, st, "acme", store.DecisionSuspend, "unpaid", nil, true)
	*now = now.Add(time.Minute)
	id2, s2 := record(t, st, "acme", store.DecisionResume, "paid", nil, true)

	at := now.Add(15*time.Minute + 123456789*time.Nanosecond)
	if ok, err := st.ClaimDecisionNotice(ctx, "acme", s2, at); err != nil || !ok {
		t.Fatalf("the first claim = %v, %v; want it won", ok, err)
	}
	if ok, err := st.ClaimDecisionNotice(ctx, "acme", s2, at.Add(time.Second)); err != nil || ok {
		t.Fatalf("the second claim = %v, %v; want it lost", ok, err)
	}
	ds, err := st.DecisionsOf(ctx, "acme")
	if err != nil || len(ds) != 2 || ds[0].NotifiedAt == nil || ds[1].NotifiedAt == nil {
		t.Fatalf("decisions = %+v, %v; want both %d and %d claimed", ds, err, s1, s2)
	}
	if left, err := st.DecisionsNotApplied(ctx, at); err != nil || len(left) != 0 {
		t.Fatalf("DecisionsNotApplied after the claim = %+v, %v; want none", left, err)
	}

	if err := st.ReleaseDecisionNotice(ctx, "acme", s2, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if left, _ := st.DecisionsNotApplied(ctx, at); len(left) != 0 {
		t.Fatalf("a release naming another time gave the claim back: %+v", left)
	}
	if err := st.ReleaseDecisionNotice(ctx, "acme", s2, at); err != nil {
		t.Fatal(err)
	}
	left, err := st.DecisionsNotApplied(ctx, at)
	if err != nil || len(left) != 1 || left[0].Sequence != s2 {
		t.Fatalf("DecisionsNotApplied after the release = %+v, %v; want %d again", left, err, s2)
	}

	if _, _, err := st.MarkDecisionsCarried(ctx, "acme", id2, s2, at); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ClaimDecisionNotice(ctx, "acme", s2, at); err != nil || ok {
		t.Fatalf("a claim on applied and superseded decisions = %v, %v; want nothing to claim", ok, err)
	}
}

// The decisions of a customer, newest first, and none of another's.
func TestIntegrationDecisionsOfCustomer(t *testing.T) {
	ctx := context.Background()
	st, acme, now := outcomeOrg(t, "acme")
	if _, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "beta", Name: "beta", AdminEmail: "ap@beta.example", Kind: "organization", OrgSlug: "beta"}); err != nil {
		t.Fatal(err)
	}
	first, _ := record(t, st, "acme", store.DecisionSuspend, "unpaid", nil, true)
	_, _ = record(t, st, "beta", store.DecisionSuspend, "unpaid", nil, true)
	*now = now.Add(time.Minute)
	second, _ := record(t, st, "acme", store.DecisionResume, "paid", nil, true)
	got, err := st.DecisionsOfCustomer(ctx, acme)
	if err != nil || len(got) != 2 || got[0].ID != second || got[1].ID != first {
		t.Fatalf("DecisionsOfCustomer = %+v, %v; want %s then %s", got, err, second, first)
	}
}

// The migrations list is positional: a database records each migration by its
// place, so the decision-notice migration comes after the federation
// migration already shipped, the uplink migration (BSS-302) after it, and the
// Organization-identity migration (BSS-619) after it, the erasure
// migration (BSS-623) after that, the one that ends the keeping time of an
// erasure (BSS-639) next, and the payments of later orders (BSS-620) is the
// last of the list. MigrateUpTo refuses a version past the list before it
// touches the database, so one past the last migration is refused here without
// one.
func TestDecisionNoticeMigrationIsTheLast(t *testing.T) {
	if store.MigrationDecisionNotice <= store.MigrationFederation {
		t.Fatalf("the decision-notice migration is number %d, the federation migration %d; want it after", store.MigrationDecisionNotice, store.MigrationFederation)
	}
	if store.MigrationUplink != store.MigrationDecisionNotice+1 {
		t.Fatalf("the uplink migration is number %d, the decision-notice migration %d; want it right after", store.MigrationUplink, store.MigrationDecisionNotice)
	}
	if store.MigrationOrgIdentity != store.MigrationUplink+1 {
		t.Fatalf("the Organization-identity migration is number %d, the uplink migration %d; want it right after", store.MigrationOrgIdentity, store.MigrationUplink)
	}
	if store.MigrationErasure != store.MigrationOrgIdentity+1 {
		t.Fatalf("the erasure migration is number %d, the Organization-identity migration %d; want it right after", store.MigrationErasure, store.MigrationOrgIdentity)
	}
	if store.MigrationErasureEnded != store.MigrationErasure+1 {
		t.Fatalf("the migration that ends the keeping time is number %d, the erasure migration %d; want it right after", store.MigrationErasureEnded, store.MigrationErasure)
	}
	if store.MigrationSourcePayments != store.MigrationErasureEnded+1 {
		t.Fatalf("the source-payments migration is number %d, the one that ends the keeping time %d; want it right after", store.MigrationSourcePayments, store.MigrationErasureEnded)
	}
	db, err := sql.Open("postgres", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	err = store.New(db).MigrateUpTo(context.Background(), store.MigrationSourcePayments+1)
	if err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("MigrateUpTo(%d) = %v; want it out of range (a migration follows the source-payments one)", store.MigrationSourcePayments+1, err)
	}
}

// A decision's answer carries whether and when it was applied or superseded,
// never the time the operators were alerted: the suspensions route sends it
// to the Organization's members.
func TestDecisionAnswerCarriesNoAlertTime(t *testing.T) {
	told := decisionClock
	b, err := json.Marshal(store.Decision{ID: "dec-1", NotifiedAt: &told})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["notified_at"]; ok {
		t.Fatalf("the answer = %s; want no notified_at", b)
	}
	if _, ok := got["superseded_at"]; !ok {
		t.Fatalf("the answer = %s; want superseded_at (null until the decision is superseded)", b)
	}
}

// On a migrated database the last version recorded is the source-payments
// migration, five after the decision-notice one, and the columns the decision-notice
// migration adds are there (its number is found by its content, so this also
// proves the migration is in the list).
func TestIntegrationDecisionNoticeMigrationIsTheLastApplied(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	var last int
	if err := st.DB().QueryRowContext(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&last); err != nil {
		t.Fatal(err)
	}
	if last != store.MigrationSourcePayments || store.MigrationSourcePayments != store.MigrationDecisionNotice+5 {
		t.Fatalf("the last migration applied = %d; want the source-payments migration %d, five after the decision-notice migration %d", last, store.MigrationSourcePayments, store.MigrationDecisionNotice)
	}
	var cols int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'entitlement_decisions'
		AND column_name IN ('notified_at', 'superseded_at', 'superseded_by')`).Scan(&cols); err != nil {
		t.Fatal(err)
	}
	if cols != 3 {
		t.Fatalf("entitlement_decisions has %d of notified_at, superseded_at and superseded_by; want 3", cols)
	}
}

// The migration that adds notified_at counts every decision already waiting
// as told, so the first start after it sends no flood of notices about
// decisions recorded before the adapter tracked any; an applied decision is
// left untold, and no decision is superseded by the migration.
func TestIntegrationDecisionNoticeMigration(t *testing.T) {
	db := openPAYGUnmigrated(t, "decision_notice_migration")
	ctx := context.Background()
	st := store.New(db)
	st.SetClock(func() time.Time { return decisionClock })
	if err := st.MigrateUpTo(ctx, store.MigrationDecisionNotice-1); err != nil {
		t.Fatalf("migrate to the shape before notified_at: %v", err)
	}
	var has bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = 'decision_notice_migration' AND table_name = 'entitlement_decisions' AND column_name = 'notified_at')`).Scan(&has); err != nil {
		t.Fatal(err)
	}
	if has {
		t.Fatal("entitlement_decisions.notified_at exists before the migration under test — the test proves nothing")
	}
	// Raw SQL rather than CreateCustomer: the store names the identity
	// columns a LATER migration adds (DESIGN.md §4.2).
	var customerID string
	if err := db.QueryRowContext(ctx, `INSERT INTO customers (slug, name, admin_email, kind, org_slug) VALUES ('acme', 'acme', 'ap@acme.example', 'organization', 'acme') RETURNING id`).Scan(&customerID); err != nil {
		t.Fatal(err)
	}
	var waiting, applied string
	var created time.Time
	if err := db.QueryRowContext(ctx, `INSERT INTO entitlement_decisions (id, customer_id, org_slug, sequence, decision, reason, created_at, applied_at)
		VALUES ('d-applied', $1, 'acme', 1, 'suspend', 'unpaid', $2, $2) RETURNING id`, customerID, decisionClock).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `INSERT INTO entitlement_decisions (id, customer_id, org_slug, sequence, decision, reason, created_at)
		VALUES ('d-waiting', $1, 'acme', 2, 'resume', 'paid', $2) RETURNING id, created_at`, customerID, decisionClock.Add(time.Minute)).Scan(&waiting, &created); err != nil {
		t.Fatal(err)
	}

	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("apply the notified_at migration: %v", err)
	}
	ds, err := st.DecisionsOf(ctx, "acme")
	if err != nil || len(ds) != 2 {
		t.Fatalf("decisions = %+v, %v", ds, err)
	}
	if ds[0].ID != applied || ds[0].NotifiedAt != nil {
		t.Fatalf("the applied decision = %+v; want it untold", ds[0])
	}
	if ds[1].ID != waiting || ds[1].NotifiedAt == nil || !ds[1].NotifiedAt.Equal(created) {
		t.Fatalf("the waiting decision = %+v; want it counted as told at its creation %s", ds[1], created)
	}
	for _, d := range ds {
		if d.SupersededAt != nil || d.SupersededBy != "" {
			t.Fatalf("decision %s = %+v; want none superseded by the migration", d.ID, d)
		}
	}
	if left, err := st.DecisionsNotApplied(ctx, decisionClock.Add(time.Hour)); err != nil || len(left) != 0 {
		t.Fatalf("DecisionsNotApplied after the migration = %+v, %v; want none", left, err)
	}
}

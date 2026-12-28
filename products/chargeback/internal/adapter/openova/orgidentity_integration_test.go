package openova

import (
	"errors"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// legacy makes the customer of slug a record from before the identity was
// stored.
func (e *muEnv) legacy(id string) {
	e.t.Helper()
	if _, err := e.st.DB().ExecContext(e.ctx, `UPDATE customers SET org_tenant_id = '', org_uid = '' WHERE id = $1`, id); err != nil {
		e.t.Fatal(err)
	}
}

func (e *muEnv) sync(slug, uid, tenant string, created time.Time) store.Customer {
	e.t.Helper()
	s := &OrgSync{Repo: e.st, Metrics: metrics.New()}
	if err := s.SyncOrganization(e.ctx, orgObject(slug, uid, tenant, created)); err != nil {
		e.t.Fatal(err)
	}
	c, err := e.st.GetCustomerBySlug(e.ctx, slug)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *muEnv) deleted(slug, uid, tenant string, created time.Time) store.Customer {
	e.t.Helper()
	s := &OrgSync{Repo: e.st, Metrics: metrics.New()}
	if err := s.SuspendOrganization(e.ctx, orgObject(slug, uid, tenant, created)); err != nil {
		e.t.Fatal(err)
	}
	c, err := e.st.GetCustomerBySlug(e.ctx, slug)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func TestIntegrationTheSameOrganizationKeepsItsRecord(t *testing.T) {
	e := newMuEnv(t)
	before := time.Now().Add(-time.Hour)
	c := e.sync("acme", "uid-1", "tenant-1", before)
	if c.OrgTenantID != "tenant-1" || c.OrgUID != "uid-1" || c.OrgSince != nil {
		t.Fatalf("identity = %+v", c)
	}
	// Restored into a cluster: a new uid and a new date, the same tenant id.
	e.deleted("acme", "uid-1", "tenant-1", before)
	r := e.sync("acme", "uid-9", "tenant-1", time.Now().Add(time.Hour))
	if r.ID != c.ID || r.Status != "active" || r.OrgUID != "uid-9" || r.OrgDeletedAt != nil {
		t.Fatalf("after the restore: %+v, want record %s again", r, c.ID)
	}
	// A record from before takes the identity of its Organization once.
	e.legacy(c.ID)
	if r = e.sync("acme", "uid-9", "tenant-1", before); r.ID != c.ID || r.OrgTenantID != "tenant-1" || r.OrgUID != "uid-9" {
		t.Fatalf("a record from before got %+v", r)
	}
	if r = e.sync("acme", "uid-2", "tenant-2", time.Now()); r.ID == c.ID {
		t.Fatal("once identified, the record is still continued by another Organization")
	}
}

func TestIntegrationALateDeletionOfTheEarlierOrganizationLeavesTheNewOne(t *testing.T) {
	e := newMuEnv(t)
	at := time.Now().Add(-time.Hour)
	old := e.sync("acme", "uid-1", "tenant-1", at)
	fresh := e.sync("acme", "uid-2", "tenant-2", at.Add(time.Minute))
	if fresh.ID == old.ID {
		t.Fatal("one record for two Organizations")
	}
	if c := e.deleted("acme", "uid-1", "tenant-1", at); c.ID != fresh.ID || c.Status != "active" {
		t.Fatalf("the earlier Organization's deletion suspended the new one: %+v", c)
	}
	closed, err := e.st.GetCustomer(e.ctx, store.OperatorScope, old.ID)
	if err != nil || closed.OrgClosedAt == nil || closed.OrgFormerSlug != "acme" || closed.Status != "suspended" || closed.BillsOrganization() {
		t.Fatalf("closed record = %+v err=%v", closed, err)
	}
	slug := "acme"
	if _, err := e.st.UpdateCustomer(e.ctx, old.ID, store.CustomerPatch{OrgSlug: &slug}); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("the closed record could be given an Organization again: %v", err)
	}
}

func TestIntegrationModelUsageOfTheEarlierOrganizationIsNotTheNewOnes(t *testing.T) {
	e := newMuEnv(t)
	e.sync("acme", "uid-1", "tenant-1", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	fresh := e.sync("acme", "uid-2", "tenant-2", time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC))
	srcs, err := e.st.ListSources(e.ctx, store.OperatorScope, fresh.ID)
	if err != nil || len(srcs) != 1 {
		t.Fatalf("sources = %+v err=%v", srcs, err)
	}
	e.book(msg("01JMU0000000000000000000R1", "acme", "2026-12-02T07:59:00Z", 400, 0),
		msg("01JMU0000000000000000000R2", "acme", "2026-12-02T08:10:00Z", 100, 0))
	e.wantLedger(map[string]string{srcs[0].ID + "|llm.agent-default.input|2026-12-02T08": "0.1"})
	if ev := e.event("01JMU0000000000000000000R1"); ev.Reason != store.HoldUnknownOrganization {
		t.Fatalf("the earlier Organization's call = %+v, want it held", ev)
	}
}

func TestIntegrationClosingARecordEndsWhatActsOnItsName(t *testing.T) {
	e := newMuEnv(t)
	at := time.Now().Add(-time.Hour)
	old := e.sync("acme", "uid-1", "tenant-1", at)
	srcs, err := e.st.ListSources(e.ctx, store.OperatorScope, old.ID)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if _, err := e.st.RecordSpendStop(e.ctx, store.SpendStop{SourceID: srcs[0].ID, PeriodStart: start, StoppedAt: start.Add(time.Hour),
		Until: start.AddDate(0, 1, 0), Accrued: "10", SpendLimit: "5"}); err != nil {
		t.Fatal(err)
	}
	until := start.AddDate(0, 1, 0)
	id, _, err := e.st.RecordDecision(e.ctx, "acme", store.DecisionOverageStop, "limit", &until, true)
	if err != nil {
		t.Fatal(err)
	}
	e.sync("acme", "uid-2", "tenant-2", at.Add(time.Minute))
	if open, err := e.st.OpenSpendStops(e.ctx); err != nil || len(open) != 0 {
		t.Fatalf("open spend stops = %+v err=%v, want none on the new Organization's name", open, err)
	}
	var waiting int
	if err := e.st.DB().QueryRowContext(e.ctx, `SELECT count(*) FROM event_outbox WHERE id = $1 AND published_at IS NULL`, id).Scan(&waiting); err != nil || waiting != 0 {
		t.Fatalf("%d decisions about the earlier Organization still wait for delivery (%v)", waiting, err)
	}
	next, _, err := e.st.RecordDecision(e.ctx, "acme", store.DecisionOverageStop, "limit", &until, true)
	if err != nil || next == id {
		t.Fatalf("the new Organization's decision is the earlier one's (%s, %v)", next, err)
	}
}

func TestIntegrationAnUndecidedRecordWaitsForTheSovereignAdmin(t *testing.T) {
	for _, decision := range []string{store.OrgIdentityContinue, store.OrgIdentityClose} {
		t.Run(decision, func(t *testing.T) {
			e := newMuEnv(t)
			c := e.sync("acme", "uid-1", "", time.Now().Add(-time.Hour))
			srcs, err := e.st.ListSources(e.ctx, store.OperatorScope, c.ID)
			if err != nil {
				t.Fatal(err)
			}
			e.legacy(c.ID)
			// Younger than its record: a successor or a restored one.
			created := time.Now().Add(time.Hour)
			u := e.sync("acme", "uid-2", "tenant-2", created)
			if u.ID != c.ID || u.OrgCandidateUID != "uid-2" || u.OrgCandidateSince == nil || u.OrgUID != "" || u.BillsOrganization() {
				t.Fatalf("undecided record = %+v", u)
			}
			pod := time.Now().Add(2 * time.Hour)
			pc := &PlatformCollector{Repo: e.st, Metrics: metrics.New(), Now: func() time.Time { return pod.Add(time.Hour) }}
			pc.ObserveNamespace(orgNamespace("acme"))
			pc.ObservePod(testPod("acme", "web-0", "pod-2", pod, "500m", "1Gi"))
			if n, err := pc.EmitOrg(e.ctx, "acme"); err != nil || n != 0 {
				t.Fatalf("metered %d rows on an undecided record (%v)", n, err)
			}
			if _, err := e.st.DecideOrganizationIdentity(e.ctx, c.ID, decision, "uid-3"); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("an answer about another Organization: %v, want a conflict", err)
			}
			if _, err := e.st.DecideOrganizationIdentity(e.ctx, c.ID, decision, "uid-2"); err != nil {
				t.Fatal(err)
			}
			if _, err := e.st.DecideOrganizationIdentity(e.ctx, c.ID, decision, "uid-2"); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("a second answer: %v, want a conflict", err)
			}
			after := e.sync("acme", "uid-2", "tenant-2", created)
			if (after.ID == c.ID) != (decision == store.OrgIdentityContinue) || after.OrgTenantID != "tenant-2" || after.Status != "active" || after.OrgCandidateUID != "" {
				t.Fatalf("after %q: %+v (the record was %s)", decision, after, c.ID)
			}
			// The usage of the waiting time is metered now.
			if _, err := pc.EmitOrg(e.ctx, "acme"); err != nil {
				t.Fatal(err)
			}
			now, err := e.st.ListSources(e.ctx, store.OperatorScope, after.ID)
			if err != nil || len(now) != 1 || (now[0].ID == srcs[0].ID) != (after.ID == c.ID) {
				t.Fatalf("sources = %+v err=%v", now, err)
			}
			if n, err := e.st.UsageCount(e.ctx, now[0].ID); err != nil || n == 0 {
				t.Fatalf("%d rows after the answer (%v)", n, err)
			}
		})
	}
}

// An API or CSV import row (no kind) takes the identity of its Organization
// like any other record, so it is closed like any other when the name is reused.
func TestIntegrationAnImportedRecordIsClosedWhenItsNameIsReused(t *testing.T) {
	e := newMuEnv(t)
	at := time.Now().Add(-3 * time.Hour)
	imported, err := e.st.CreateCustomer(e.ctx, store.CustomerInput{Slug: "acme", Name: "Acme", AdminEmail: "a@acme.example"})
	if err != nil {
		t.Fatal(err)
	}
	old := e.sync("acme", "uid-1", "tenant-1", at)
	if old.ID != imported.ID || old.Kind == "organization" || old.OrgUID != "uid-1" {
		t.Fatalf("the imported record = %+v, want it to take the Organization's identity", old)
	}
	earlier, err := e.st.ListSources(e.ctx, store.OperatorScope, old.ID)
	if err != nil || len(earlier) != 1 {
		t.Fatalf("sources = %+v err=%v", earlier, err)
	}
	e.deleted("acme", "uid-1", "tenant-1", at)
	created := time.Now().Add(-time.Hour)
	fresh := e.sync("acme", "uid-2", "tenant-2", created)
	if fresh.ID == old.ID || fresh.OrgUID != "uid-2" {
		t.Fatalf("the new Organization's record = %+v, the earlier one was %s", fresh, old.ID)
	}
	if again := e.sync("acme", "uid-2", "tenant-2", created); again.ID != fresh.ID {
		t.Fatalf("a second sync made another record: %s, want %s", again.ID, fresh.ID)
	}
	pc := &PlatformCollector{Repo: e.st, Metrics: metrics.New(), Now: time.Now}
	pc.ObserveNamespace(orgNamespace("acme"))
	pc.ObservePod(testPod("acme", "web-0", "pod-2", created.Add(time.Minute), "500m", "1Gi"))
	if n, err := pc.EmitOrg(e.ctx, "acme"); err != nil || n == 0 {
		t.Fatalf("metered %d rows (%v)", n, err)
	}
	if n, err := e.st.UsageCount(e.ctx, earlier[0].ID); err != nil || n != 0 {
		t.Fatalf("%d rows of the new Organization on the earlier record (%v)", n, err)
	}
}

func TestIntegrationAnUndecidedImportedRecordCanBeClosed(t *testing.T) {
	e := newMuEnv(t)
	at := time.Now().Add(-3 * time.Hour)
	if _, err := e.st.CreateCustomer(e.ctx, store.CustomerInput{Slug: "acme", Name: "Acme", AdminEmail: "a@acme.example"}); err != nil {
		t.Fatal(err)
	}
	e.sync("acme", "uid-1", "", at)
	c := e.sync("acme", "uid-2", "", at.Add(time.Hour))
	if c.OrgCandidateUID != "uid-2" {
		t.Fatalf("record = %+v, want it undecided", c)
	}
	if _, err := e.st.DecideOrganizationIdentity(e.ctx, c.ID, store.OrgIdentityClose, "uid-2"); err != nil {
		t.Fatalf("the answer \"a new Organization\": %v", err)
	}
	if fresh := e.sync("acme", "uid-2", "", at.Add(time.Hour)); fresh.ID == c.ID {
		t.Fatal("the new Organization is still on the earlier record")
	}
}

// A row that never was an Organization's has no Organization to close.
func TestIntegrationARecordWithoutAnOrganizationIsNotClosed(t *testing.T) {
	e := newMuEnv(t)
	c, err := e.st.CreateCustomer(e.ctx, store.CustomerInput{Slug: "acme", Name: "Acme", AdminEmail: "a@acme.example"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.CloseOrganizationCustomer(e.ctx, c.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("closed an external customer: %v", err)
	}
}

func TestIntegrationACorrectedLabelKeepsTheRecord(t *testing.T) {
	e := newMuEnv(t)
	at := time.Now().Add(-3 * time.Hour)
	c := e.sync("acme", "uid-1", "tenant-wrong", at)
	d := e.sync("acme", "uid-1", "tenant-right", at)
	if d.ID != c.ID || d.OrgTenantID != "tenant-right" || d.OrgClosedAt != nil {
		t.Fatalf("the same object after its label was corrected: %+v, want record %s", d, c.ID)
	}
}

func TestCompareOrganization(t *testing.T) {
	made := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	gone := made.Add(time.Hour)
	id := func(tenant, uid string, at time.Time) store.OrganizationIdentity {
		return store.OrganizationIdentity{TenantID: tenant, UID: uid, CreatedAt: at}
	}
	for name, tc := range map[string]struct {
		c    store.Customer
		l    store.OrganizationIdentity
		want store.IdentityVerdict
	}{
		"no object identity":                {store.Customer{OrgUID: "a"}, id("", "", made), store.IdentitySame},
		"from before, older Organization":   {store.Customer{CreatedAt: made, PlatformSourceCount: 1}, id("t", "a", made), store.IdentitySame},
		"from before, younger":              {store.Customer{CreatedAt: made, PlatformSourceCount: 1}, id("t", "a", gone), store.IdentityUndecided},
		"from before, never metered":        {store.Customer{CreatedAt: made}, id("t", "a", gone), store.IdentitySame},
		"same tenant, other uid":            {store.Customer{OrgTenantID: "t", OrgUID: "a"}, id("t", "b", gone), store.IdentitySame},
		"same uid, corrected label":         {store.Customer{OrgTenantID: "t", OrgUID: "a"}, id("u", "a", made), store.IdentitySame},
		"other tenant, deletion never seen": {store.Customer{OrgTenantID: "t", OrgUID: "a"}, id("u", "b", gone), store.IdentityOther},
		"no label, same uid":                {store.Customer{OrgUID: "a"}, id("", "a", made), store.IdentitySame},
		"label came later":                  {store.Customer{OrgUID: "a"}, id("t", "a", made), store.IdentitySame},
		"no label, deleted, other uid":      {store.Customer{OrgUID: "a", OrgDeletedAt: &gone}, id("", "b", gone), store.IdentityOther},
		"no label, other uid":               {store.Customer{OrgUID: "a"}, id("", "b", gone), store.IdentityUndecided},
	} {
		if got := tc.c.CompareOrganization(tc.l); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

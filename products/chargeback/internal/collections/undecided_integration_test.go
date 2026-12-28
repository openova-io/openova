package collections

import (
	"context"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/platform"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// undecidedEnv is an Organization's customer with one overdue invoice, on an
// installation that suspends ten days after the due date.
type undecidedEnv struct {
	t    *testing.T
	ctx  context.Context
	st   *store.Store
	id   string
	due  time.Time
	plat *platform.Fake
	enf  *Enforcer
	ev   *Evaluator
}

func newUndecidedEnv(t *testing.T) *undecidedEnv {
	t.Helper()
	e := &undecidedEnv{t: t, ctx: context.Background(), st: testdb.Open(t), plat: &platform.Fake{}}
	if _, err := e.st.UpdateBillingSettings(e.ctx, store.BillingSettings{DiscountRule: store.DefaultDiscountRule, InvoicePrefix: "INV", CommercialProvider: store.ProviderInternal,
		ReminderDays: []int{}, EscalationDays: 10, EscalationAction: store.EscalationSuspend}); err != nil {
		t.Fatal(err)
	}
	c, err := e.st.CreateCustomer(e.ctx, store.CustomerInput{Slug: "acme", Name: "Acme", AdminEmail: "ap@acme.example", Kind: "organization", OrgSlug: "acme", Commercial: postpaid()})
	if err != nil {
		t.Fatal(err)
	}
	inv := issueDue(t, e.st, c.ID, "2026-01-01", "10.000000", 0)
	e.id, e.due = c.ID, *inv.DueAt
	e.enf = &Enforcer{Store: e.st, Platform: e.plat}
	e.ev = &Evaluator{Store: e.st, Mail: &recMail{}, Enforcer: e.enf, Owns: always}
	return e
}

func (e *undecidedEnv) customer() store.Customer {
	e.t.Helper()
	c, err := e.st.GetCustomer(e.ctx, store.OperatorScope, e.id)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *undecidedEnv) undecided() {
	e.t.Helper()
	if err := e.st.MarkOrganizationUndecided(e.ctx, e.customer(), store.OrganizationIdentity{UID: "uid-2", CreatedAt: time.Now()}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *undecidedEnv) answered() {
	e.t.Helper()
	if _, err := e.st.DecideOrganizationIdentity(e.ctx, e.id, store.OrgIdentityContinue, "uid-2"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *undecidedEnv) pass(day int) Report {
	e.t.Helper()
	rep, err := e.ev.RunAt(e.ctx, e.due.AddDate(0, 0, day).Add(time.Hour))
	if err != nil {
		e.t.Fatal(err)
	}
	return rep
}

// told counts what the platform was asked to do.
func (e *undecidedEnv) told(action string) int {
	n := 0
	for _, c := range e.plat.Recorded() {
		if c.Action == action {
			n++
		}
	}
	return n
}

// refused expects the newest entry of the trail to be a refused action.
func (e *undecidedEnv) refused(action string) {
	e.t.Helper()
	trail, err := e.st.ListSuspensions(e.ctx, store.OperatorScope, e.id)
	if err != nil || len(trail) == 0 || trail[0].Action != action || trail[0].OK || trail[0].Error == "" {
		e.t.Fatalf("trail = %+v (%v), want a refused %s first", trail, err, action)
	}
}

func TestIntegrationAResumeWhileUndecidedIsRefusedAndStaysPossible(t *testing.T) {
	e := newUndecidedEnv(t)
	if _, err := e.enf.Suspend(e.ctx, e.id, "asked for", store.SuspendSourceOperator, "ops@nc.example"); err != nil {
		t.Fatal(err)
	}
	e.undecided()
	if _, err := e.enf.Resume(e.ctx, e.id, "paid", store.SuspendSourceOperator, "ops@nc.example"); err == nil {
		t.Fatal("a resume that never reached the platform was reported as done")
	}
	e.refused("resume")
	if e.told("resume") != 0 || e.customer().PlatformSuspendedAt == nil {
		t.Fatalf("platform told %d times, record = %+v; want no call and the suspension kept", e.told("resume"), e.customer())
	}
	e.answered()
	if _, err := e.enf.Resume(e.ctx, e.id, "paid", store.SuspendSourceOperator, "ops@nc.example"); err != nil {
		t.Fatal(err)
	}
	if c := e.customer(); e.told("resume") != 1 || c.PlatformSuspendedAt != nil || c.Status != "active" {
		t.Fatalf("platform told %d times, record = %+v; want it resumed", e.told("resume"), c)
	}
}

func TestIntegrationASuspendWhileUndecidedIsRefusedAndStaysPossible(t *testing.T) {
	e := newUndecidedEnv(t)
	e.undecided()
	if _, err := e.enf.Suspend(e.ctx, e.id, "asked for", store.SuspendSourceOperator, "ops@nc.example"); err == nil {
		t.Fatal("a suspend that never reached the platform was reported as done")
	}
	e.refused("suspend")
	if e.told("suspend") != 0 || e.customer().PlatformSuspendedAt != nil {
		t.Fatalf("platform told %d times, record = %+v; want nothing suspended", e.told("suspend"), e.customer())
	}
	e.answered()
	if _, err := e.enf.Suspend(e.ctx, e.id, "asked for", store.SuspendSourceOperator, "ops@nc.example"); err != nil {
		t.Fatal(err)
	}
	if e.told("suspend") != 1 || e.customer().PlatformSuspendedAt == nil {
		t.Fatalf("platform told %d times, record = %+v; want it suspended", e.told("suspend"), e.customer())
	}
}

// The wallet waits likewise, on an empty balance and on a refilled one.
func TestIntegrationTheWalletWaitsForTheAnswer(t *testing.T) {
	e := newUndecidedEnv(t)
	model, yes := store.PaymentModelPrepaid, true
	if _, err := e.st.UpdateCustomer(e.ctx, e.id, store.CustomerPatch{PaymentModel: &model, SuspendAtZero: &yes}); err != nil {
		t.Fatal(err)
	}
	w := &Wallet{Store: e.st, Mail: &recMail{}, Enforcer: e.enf, Owns: always}
	check := func() Outcome {
		t.Helper()
		out, err := w.Check(e.ctx, e.id, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	e.undecided()
	if out := check(); out.Suspended || e.told("suspend") != 0 || e.customer().PlatformSuspendedAt != nil {
		t.Fatalf("undecided and empty: %+v, platform told %d times", out, e.told("suspend"))
	}
	e.answered()
	if out := check(); !out.Suspended || e.told("suspend") != 1 {
		t.Fatalf("answered and empty: %+v, platform told %d times", out, e.told("suspend"))
	}
	e.undecided()
	if _, err := e.st.RecordCustomerPayment(e.ctx, store.CustomerPaymentInput{CustomerID: e.id, Payment: store.PaymentInput{Amount: "50.000000", Reference: "TOPUP-1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.ApplyCredit(e.ctx, e.id, nil, "ops"); err != nil {
		t.Fatal(err)
	}
	if out := check(); out.Resumed || e.told("resume") != 0 || e.customer().PlatformSuspendedAt == nil {
		t.Fatalf("undecided and refilled: %+v, platform told %d times", out, e.told("resume"))
	}
	e.answered()
	if out := check(); !out.Resumed || e.told("resume") != 1 || e.customer().PlatformSuspendedAt != nil {
		t.Fatalf("answered and refilled: %+v, platform told %d times", out, e.told("resume"))
	}
}

// The daily pass waits for the answer by itself and catches up after it.
func TestIntegrationTheDailyPassWaitsForTheAnswer(t *testing.T) {
	t.Run("suspend", func(t *testing.T) {
		e := newUndecidedEnv(t)
		e.undecided()
		if rep := e.pass(10); rep.Escalations != 0 || rep.Suspended != 0 || rep.Errors != 0 || e.told("suspend") != 0 {
			t.Fatalf("pass on an undecided record = %+v, platform told %d times", rep, e.told("suspend"))
		}
		e.answered()
		if rep := e.pass(11); rep.Escalations != 1 || rep.Suspended != 1 || e.told("suspend") != 1 {
			t.Fatalf("pass after the answer = %+v, platform told %d times", rep, e.told("suspend"))
		}
	})
	t.Run("resume", func(t *testing.T) {
		e := newUndecidedEnv(t)
		if rep := e.pass(10); rep.Suspended != 1 {
			t.Fatalf("pass = %+v, want a suspension", rep)
		}
		e.undecided()
		// Nothing is overdue any more: the day before the due date.
		if rep := e.pass(-1); rep.Resumed != 0 || rep.Errors != 0 || e.told("resume") != 0 || e.customer().PlatformSuspendedAt == nil {
			t.Fatalf("pass on an undecided record = %+v, platform told %d times", rep, e.told("resume"))
		}
		e.answered()
		if rep := e.pass(-1); rep.Resumed != 1 || e.told("resume") != 1 || e.customer().PlatformSuspendedAt != nil {
			t.Fatalf("pass after the answer = %+v, platform told %d times", rep, e.told("resume"))
		}
	})
}

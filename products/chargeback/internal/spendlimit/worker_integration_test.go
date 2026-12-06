package spendlimit

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/budget"
	"github.com/openova-io/openova/products/chargeback/internal/notify"
	"github.com/openova-io/openova/products/chargeback/internal/platform"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

var (
	nov1  = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	nov20 = time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
)

// soharOnGrow is the customer of TestIntegrationSpendLimitStopsTheUsageAboveThePackage:
// M (2 vCPU / 4 GB) in grow with a monthly spend limit, and the usage that
// reaches 3.365649 of usage above the package by 20 November — returned,
// not written, so the test writes it. Without vcpuRate the book loses its
// vCPU overage rate after the write the API validates (a row written before
// that rule, or by hand): the vCPU above the package then has no rate.
func soharOnGrow(t *testing.T, st *store.Store, vcpuRate bool, limit string) (store.Customer, store.CostSource, []store.UsageRecord) {
	t.Helper()
	ctx := context.Background()
	plans, _, err := st.EnsurePlanBook(ctx)
	if err != nil {
		t.Fatal(err)
	}
	annual := store.Decimal("53.88")
	if _, err := st.UpdatePriceItem(ctx, plans.ID, "plan.m", store.PriceItemPatch{AnnualPrice: &annual}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutPackageSettings(ctx, plans.ID, "plan.m", store.PackageSettingsInput{VCPU: dp("2"), MemoryGB: dp("4"), DiskGB: dp("50"), GrowAllowed: true,
		GrowCeilingVCPU: dp("8"), GrowCeilingMemoryGB: dp("16"), GrowCeilingDiskGB: dp("250"), GrowCeilingBandwidthMbps: dp("1000"),
		OverageVCPUMonth: dp("1.796"), OverageMemGBMonth: dp("0.337")}); err != nil {
		t.Fatal(err)
	}
	if !vcpuRate {
		if _, err := st.DB().ExecContext(ctx, `UPDATE package_settings SET overage_vcpu_month = NULL WHERE price_book_id = $1`, plans.ID); err != nil {
			t.Fatal(err)
		}
	}
	cust, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "sohar", Name: "Sohar Trading", AdminEmail: "ops@sohar.example", Kind: "organization", OrgSlug: "sohar", PlanSlug: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetCustomerStatus(ctx, cust.ID, "active"); err != nil {
		t.Fatal(err)
	}
	src, _, err := st.UpsertSource(ctx, cust.ID, store.SourceKindOrg, "", "sohar")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSourceVerified(ctx, src.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSourcePriceBook(ctx, src.ID, plans.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetSourceOverage(ctx, src.ID, store.OverageInput{Mode: store.OverageModeGrow, SpendLimitMonth: dp(limit)}); err != nil {
		t.Fatal(err)
	}
	var recs []store.UsageRecord
	for at := nov1; at.Before(nov1.AddDate(0, 0, 19)); at = at.Add(time.Hour) {
		recs = append(recs, hourOf(cust, src, at)...)
	}
	st.SetClock(func() time.Time { return nov20 })
	return cust, src, recs
}

// hourOf is one hour of the package and of 5 vCPU of limits.
func hourOf(cust store.Customer, src store.CostSource, at time.Time) []store.UsageRecord {
	return []store.UsageRecord{
		{CustomerID: cust.ID, SourceID: src.ID, ResourceID: "plan/m", ResourceKind: store.PlanKind, SKU: "plan.m", Quantity: "1", Unit: store.PlanUnit, WindowStart: at, WindowEnd: at.Add(time.Hour)},
		{CustomerID: cust.ID, SourceID: src.ID, ResourceID: "pod/web", ResourceKind: "k8s-pod", SKU: store.SKUVCPULimit, Quantity: "5", Unit: store.UnitVCPU, WindowStart: at, WindowEnd: at.Add(time.Hour)},
	}
}

// evaluations is the spend-limit and budget evaluation main wires, on the
// clock of 20 November.
func evaluations(st *store.Store, plat *platform.Fake, mail *capture) Evaluations {
	now := func() time.Time { return nov20 }
	n := &notify.Notifier{Store: st, Channels: notify.DefaultChannels(mail)}
	return Evaluations{
		Limits:  &Evaluator{Store: st, Platform: plat, Notify: n, Now: now},
		Budgets: &budget.Evaluator{Store: st, Notify: n, Now: now},
	}
}

// evaluated is an Evaluate that tells the test when each evaluation began
// and for whom.
type evaluated struct {
	run  func(context.Context, []string) ([]Unknown, error)
	mu   sync.Mutex
	at   []time.Time
	done chan []string
}

func (e *evaluated) Evaluate(ctx context.Context, ids []string) ([]Unknown, error) {
	e.mu.Lock()
	e.at = append(e.at, time.Now())
	e.mu.Unlock()
	u, err := e.run(ctx, ids)
	select {
	case e.done <- ids:
	default: // the test stopped reading
	}
	return u, err
}

func (e *evaluated) next(t *testing.T) []string {
	t.Helper()
	select {
	case ids := <-e.done:
		return ids
	case <-time.After(30 * time.Second):
		t.Fatal("no evaluation within 30 s")
		return nil
	}
}

// The hook fires AFTER the commit — another connection already sees the
// rows when it runs — with the Sources written; a write that rolls back
// does not fire it; a delete that removed rows does, one that removed none
// does not.
func TestIntegrationTheHookFiresAfterTheCommit(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	cust, src, recs := soharOnGrow(t, st, true, "3.000")
	other, err := store.Open(ctx, os.Getenv(testdb.EnvVar))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	type call struct {
		ids  []string
		rows int
	}
	var calls []call
	st.OnUsageWritten(func(ids []string) {
		var n int
		if err := other.QueryRowContext(ctx, `SELECT count(*) FROM usage_records WHERE source_id = $1`, src.ID).Scan(&n); err != nil {
			t.Errorf("count from another connection: %v", err)
		}
		calls = append(calls, call{append([]string{}, ids...), n})
	})
	defer st.OnUsageWritten(nil)

	if _, err := st.UpsertUsage(ctx, recs); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || !reflect.DeepEqual(calls[0].ids, []string{src.ID}) || calls[0].rows != len(recs) {
		t.Fatalf("hook calls = %+v, want one with the Source, seeing all %d committed rows", calls, len(recs))
	}

	// One good row, then a row of a Source that does not exist: the
	// transaction rolls back and the hook stays silent.
	good := hourOf(cust, src, nov20)[0]
	bad := good
	bad.SourceID, bad.ResourceID = "00000000-0000-4000-8000-000000000001", "plan/ghost"
	if _, err := st.UpsertUsage(ctx, []store.UsageRecord{good, bad}); err == nil {
		t.Fatal("a row of a Source that does not exist was written")
	}
	if len(calls) != 1 {
		t.Fatalf("a rolled-back write fired the hook: %+v", calls[1:])
	}

	if n, err := st.DeleteUsageInRange(ctx, src.ID, "plan/m", nov1, nov1.Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("delete = %d, %v", n, err)
	}
	if len(calls) != 2 || !reflect.DeepEqual(calls[1].ids, []string{src.ID}) || calls[1].rows != len(recs)-1 {
		t.Fatalf("hook calls after the delete = %+v", calls)
	}
	if n, err := st.DeleteUsageInRange(ctx, src.ID, "plan/m", nov1, nov1.Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("second delete = %d, %v", n, err)
	}
	if len(calls) != 2 {
		t.Fatalf("a delete that removed nothing fired the hook: %+v", calls[2:])
	}
}

// The normal path: a write reaches the limit and the stop is recorded,
// applied and told ONE debounce after the write — not at the start sweep (an
// hour away), not at the safety tick. The budget the write crossed is
// recorded in the same pass. A further write is evaluated again and changes
// nothing: the limit was crossed once.
func TestIntegrationAWriteTripsTheLimitWithinTheDebounce(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	cust, src, recs := soharOnGrow(t, st, true, "3.000")
	b, err := st.CreateBudget(ctx, store.BudgetInput{Name: "Sohar cap", CustomerID: &cust.ID, Amount: "1", Currency: "OMR", Period: "monthly", Thresholds: []int{50, 100}, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	plat, mail := &platform.Fake{}, &capture{}
	ev := &evaluated{run: evaluations(st, plat, mail).Run, done: make(chan []string, 16)}
	const debounce = 300 * time.Millisecond
	w := &Worker{Customers: st.SourceCustomers, Evaluate: ev.Evaluate, Debounce: debounce, StartSweep: time.Hour, SafetyTick: time.Hour}
	st.OnUsageWritten(w.UsageWritten)
	defer st.OnUsageWritten(nil)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go w.Run(runCtx)

	written := time.Now()
	if _, err := st.UpsertUsage(ctx, recs); err != nil {
		t.Fatal(err)
	}
	if ids := ev.next(t); !reflect.DeepEqual(ids, []string{cust.ID}) {
		t.Fatalf("evaluated %q, want the written customer alone (no sweep)", ids)
	}
	if began := ev.at[0].Sub(written); began < debounce || began > debounce+5*time.Second {
		t.Fatalf("the evaluation began %v after the write, want one debounce (%v)", began, debounce)
	}
	ss, err := st.GetSpendStop(ctx, src.ID, nov1)
	if err != nil || ss.Accrued != "3.365649" || ss.AppliedAt == nil || ss.NotifiedAt == nil {
		t.Fatalf("stop = %+v %v, want 3.365649 accrued, applied and told", ss, err)
	}
	alerts, err := st.ListBudgetAlerts(ctx, b.ID)
	if err != nil || len(alerts) != 2 {
		t.Fatalf("budget alerts = %+v %v, want 50 and 100 %% recorded by the same write", alerts, err)
	}

	if _, err := st.UpsertUsage(ctx, hourOf(cust, src, nov1.AddDate(0, 0, 19))); err != nil {
		t.Fatal(err)
	}
	if ids := ev.next(t); !reflect.DeepEqual(ids, []string{cust.ID}) {
		t.Fatalf("second write evaluated %q", ids)
	}
	if c := plat.Recorded(); len(c) != 1 || c[0].Action != "overage-stop" || len(mail.sent) != 1 {
		t.Fatalf("after a second write: platform %+v, mail %v — want the one stop and the one notice", c, mail.sent)
	}
	if alerts, _ := st.ListBudgetAlerts(ctx, b.ID); len(alerts) != 2 {
		t.Fatalf("budget alerts after a second write = %+v", alerts)
	}
}

// Restart: the write is received, the process ends before the debounce and
// nothing is evaluated; the next process rebuilds what was pending from the
// ledger — its start sweep evaluates every customer — and the stop is
// recorded.
func TestIntegrationARestartBeforeTheDebounceLosesNothing(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	_, src, recs := soharOnGrow(t, st, true, "3.000")
	plat, mail := &platform.Fake{}, &capture{}
	run := evaluations(st, plat, mail).Run

	first := &evaluated{run: run, done: make(chan []string, 16)}
	w1 := &Worker{Customers: st.SourceCustomers, Evaluate: first.Evaluate, Debounce: time.Hour, StartSweep: time.Hour, SafetyTick: time.Hour}
	handed := make(chan struct{}, 1)
	st.OnUsageWritten(func(ids []string) { w1.UsageWritten(ids); handed <- struct{}{} })
	ctx1, end := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() { w1.Run(ctx1); close(ended) }()
	if _, err := st.UpsertUsage(ctx, recs); err != nil {
		t.Fatal(err)
	}
	<-handed
	end() // the process ends before the debounce
	<-ended
	if len(first.done) != 0 {
		t.Fatal("the first process evaluated")
	}
	if _, err := st.GetSpendStop(ctx, src.ID, nov1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stop before the restart: %v, want none", err)
	}

	// The process starts again.
	again := &evaluated{run: run, done: make(chan []string, 16)}
	w2 := &Worker{Customers: st.SourceCustomers, Evaluate: again.Evaluate, Debounce: time.Hour, StartSweep: 50 * time.Millisecond, SafetyTick: time.Hour}
	st.OnUsageWritten(w2.UsageWritten)
	defer st.OnUsageWritten(nil)
	ctx2, cancel := context.WithCancel(ctx)
	defer cancel()
	go w2.Run(ctx2)
	if ids := again.next(t); ids != nil {
		t.Fatalf("the start evaluated %q, want every customer", ids)
	}
	ss, err := st.GetSpendStop(ctx, src.ID, nov1)
	if err != nil || ss.AppliedAt == nil || len(plat.Recorded()) != 1 || len(mail.sent) != 1 {
		t.Fatalf("after the restart: stop %+v %v, platform %+v, mail %v", ss, err, plat.Recorded(), mail.sent)
	}
}

// Not known is not under the limit: the usage above the package has no rate,
// so what has accrued is a lower bound — under the limit it is reported not
// known with its reason, no stop is recorded, and the worker evaluates it
// again.
func TestIntegrationUsageWithoutARateIsNotKnown(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	cust, src, recs := soharOnGrow(t, st, false, "100")
	if _, err := st.UpsertUsage(ctx, recs); err != nil {
		t.Fatal(err)
	}
	plat, mail := &platform.Fake{}, &capture{}
	rep, err := evaluations(st, plat, mail).Limits.RunFor(ctx, []string{cust.ID})
	if err != nil || rep.Stopped != 0 {
		t.Fatalf("RunFor = %+v, %v", rep, err)
	}
	if len(rep.Unknown) != 1 || rep.Unknown[0].CustomerID != cust.ID || !strings.Contains(rep.Unknown[0].Reason, "no rate for the usage above the package: "+store.SKUVCPU) {
		t.Fatalf("unknown = %+v, want Sohar with the SKU without a rate", rep.Unknown)
	}
	if _, err := st.GetSpendStop(ctx, src.ID, nov1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a stop on a standing not known: %v", err)
	}

	// Through the worker: evaluated, not known, evaluated again.
	ev := &evaluated{run: evaluations(st, plat, mail).Run, done: make(chan []string, 16)}
	w := &Worker{Customers: st.SourceCustomers, Evaluate: ev.Evaluate, Debounce: 20 * time.Millisecond, RetryMin: 20 * time.Millisecond, StartSweep: time.Hour, SafetyTick: time.Hour}
	st.OnUsageWritten(w.UsageWritten)
	defer st.OnUsageWritten(nil)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go w.Run(runCtx)
	if _, err := st.UpsertUsage(ctx, hourOf(cust, src, nov1.AddDate(0, 0, 19))); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if ids := ev.next(t); !reflect.DeepEqual(ids, []string{cust.ID}) {
			t.Fatalf("evaluation %d of %q", i+1, ids)
		}
	}
}

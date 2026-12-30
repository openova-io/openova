package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/offer"
	"github.com/openova-io/openova/products/chargeback/internal/rating"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// offerLock is the advisory lock every write of the default_offer row takes.
const offerLock = 0x6362646f

const noOffer = "the cluster holds no committed offer"

// waitForOffer records that the committed offer was not imported: the engine
// waits for it.
func waitForOffer(t *testing.T, st *store.Store) {
	t.Helper()
	waits, err := st.NoteOfferNotImported(context.Background(), noOffer)
	if err != nil || !waits {
		t.Fatalf("NoteOfferNotImported = %v, %v; want the engine waiting", waits, err)
	}
}

// waitAfterADeadImport records an import that started and died: the outcome
// keeps the import's head and says "not imported" after it.
func waitAfterADeadImport(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	waitForOffer(t, st)
	if _, err := st.DB().ExecContext(ctx, `UPDATE default_offer SET detail = 'import of the committed offer version 3' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	waitForOffer(t, st)
	if _, detail, err := st.DefaultOfferOutcome(ctx); err != nil || !strings.HasPrefix(detail, "import of the committed offer version 3 did not finish; not imported: ") {
		t.Fatalf("the outcome after the import died = %q, %v", detail, err)
	}
}

// planLines rates acme's August and returns its statement and the amounts of
// its plan.m lines.
func planLines(t *testing.T, st *store.Store, customerID string) (stmtID string, amounts []string) {
	t.Helper()
	ctx := context.Background()
	results, err := rating.Run(ctx, st, "2026-08", customerID)
	if err != nil || len(results) != 1 || results[0].StatementID == "" {
		t.Fatalf("rating.Run = %+v, %v; want one statement", results, err)
	}
	stmt, err := st.GetStatement(ctx, store.OperatorScope, results[0].StatementID)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range stmt.Lines {
		if l.SKU == "plan.m" {
			amounts = append(amounts, string(l.Amount))
		}
	}
	return stmt.ID, amounts
}

// refusedForWaiting fails unless err is the money gate's refusal: a conflict
// that carries the outcome's sentence.
func refusedForWaiting(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "not imported: "+noOffer) {
		t.Errorf("%s while the engine waits = %v; want the outcome's refusal", what, err)
	}
}

func errOf[T any](_ T, err error) error { return err }

func errOf2[T, U any](_ T, _ U, err error) error { return err }

// classAWriters calls every class A writer: each applies the offer's prices
// or closes a billing period (rating, a statement, an invoice, an estimate,
// the prices of a managed platform book, the close and the reopening of a
// period, a reconciliation). Each calls the gate first, so placeholder
// arguments reach the gate and nothing else.
func classAWriters(ctx context.Context, st *store.Store) map[string]func() error {
	return map[string]func() error{
		"rating.Run":               func() error { return errOf(rating.Run(ctx, st, "2026-08", "")) },
		"EnsurePlanBook":           func() error { return errOf2(st.EnsurePlanBook(ctx)) },
		"EnsurePAYGBook":           func() error { return errOf2(st.EnsurePAYGBook(ctx)) },
		"WriteDraftStatement":      func() error { return errOf(st.WriteDraftStatement(ctx, store.StatementDraft{})) },
		"IssueStatementOnce":       func() error { return errOf2(st.IssueStatementOnce(ctx, "x")) },
		"DeleteDraftStatement":     func() error { return st.DeleteDraftStatement(ctx, "x") },
		"IssueStatementExternally": func() error { return errOf2(st.IssueStatementExternally(ctx, store.ExternalIssue{})) },
		"CancelStatement":          func() error { return errOf2(st.CancelStatement(ctx, "x", "r")) },
		"SendStatement":            func() error { return errOf2(st.SendStatement(ctx, "x")) },
		"UpdateStatementInvoice":   func() error { return errOf(st.UpdateStatementInvoice(ctx, "x", store.StatementInvoicePatch{})) },
		"CreateEstimate":           func() error { return errOf(st.CreateEstimate(ctx, store.EstimateDraft{Currency: "OMR"})) },
		"ClosePeriod":              func() error { return errOf(st.ClosePeriod(ctx, "2026-07", nil, "0", "0", "a")) },
		"ReopenPeriod":             func() error { return errOf(st.ReopenPeriod(ctx, "2026-07", "r", "a")) },
		"SaveReconciliation": func() error {
			return errOf(st.SaveReconciliation(ctx, store.ReconciliationRun{Gateway: "g", Source: "file", Currency: "OMR"}))
		},
	}
}

// classATables are the tables the class A writers write.
var classATables = []string{"rated_lines", "statements", "estimates", "price_books", "price_items",
	"finance_periods", "finance_journal_lines", "finance_reconciliations", "finance_reconciliation_lines"}

// classARows counts the rows of each table a class A writer writes.
func classARows(t *testing.T, st *store.Store) map[string]int {
	t.Helper()
	rows := map[string]int{}
	for _, table := range classATables {
		var n int
		if err := st.DB().QueryRowContext(context.Background(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		rows[table] = n
	}
	return rows
}

// TestIntegrationMoneyGate: while the publication outcome is "not imported",
// with nothing imported or after an import that died, every class A writer
// refuses with the outcome's sentence and writes no row.
func TestIntegrationMoneyGate(t *testing.T) {
	for name, wait := range map[string]func(*testing.T, *store.Store){
		"nothing imported":    waitForOffer,
		"an import that died": waitAfterADeadImport,
	} {
		t.Run(name, func(t *testing.T) {
			st := testdb.Open(t)
			ctx := context.Background()
			wait(t, st)
			before := classARows(t, st)
			for what, write := range classAWriters(ctx, st) {
				refusedForWaiting(t, what, write())
			}
			if after := classARows(t, st); !maps.Equal(before, after) {
				t.Errorf("rows while the engine waits: before %v, after %v; want no row written", before, after)
			}
		})
	}
}

// TestIntegrationSetupWhileWaiting: a fresh Sovereign waits for the committed
// offer, and the sovereign-admin sets the engine up in the meantime. One
// class B writer of each kind succeeds while the engine waits: a contract and
// its item, a discount, a currency rate, a tax rule, a partner tier with its
// discount, a partner's retail rule, a price book and a spend stop.
func TestIntegrationSetupWhileWaiting(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	waitForOffer(t, st)
	acme := mustCustomer(t, st, "acme", "ACME LLC")
	minimum := store.Decimal("1000")
	c, err := st.CreateContract(ctx, store.ContractInput{CustomerID: acme.ID, Name: strp("ACME 2026"), StartsOn: strp("2026-01-01"),
		TermMonths: intp(12), MinimumCommitment: &minimum, Currency: strp("OMR"), Status: strp(store.ContractActive),
		AutoRenew: boolp(true), RenewalNoticeDays: intp(60), PORef: strp("PO-4411")})
	if err != nil {
		t.Fatalf("CreateContract while the engine waits: %v", err)
	}
	if _, err := st.AddContractItem(ctx, c.ID, store.ContractItem{Kind: store.ContractItemCommitment, SKU: commitSKU,
		Unit: "instance-hour", Quantity: "7440", DiscountPct: decp("30")}); err != nil {
		t.Fatalf("AddContractItem while the engine waits: %v", err)
	}
	if _, err := st.CreateDiscount(ctx, store.DiscountInput{Name: "Launch 10%", Kind: "percent", Value: "10"}); err != nil {
		t.Fatalf("CreateDiscount while the engine waits: %v", err)
	}
	if _, err := st.PutCurrencyRate(ctx, "EUR", "0.42", "manual"); err != nil {
		t.Fatalf("PutCurrencyRate while the engine waits: %v", err)
	}
	if _, err := st.CreateTaxRule(ctx, store.TaxRule{Name: "Oman VAT standard", Country: "om", Rate: "0.05",
		Kind: store.TaxKindStandard, EffectiveFrom: "2021-04-16"}); err != nil {
		t.Fatalf("CreateTaxRule while the engine waits: %v", err)
	}
	gold, err := st.CreatePartnerTier(ctx, "Gold", "")
	if err != nil {
		t.Fatalf("CreatePartnerTier while the engine waits: %v", err)
	}
	if _, err := st.ReplaceTierDiscounts(ctx, gold.ID, []store.DiscountInput{{Name: "Gold 30 %", Kind: "percent", Value: "30"}}); err != nil {
		t.Fatalf("ReplaceTierDiscounts while the engine waits: %v", err)
	}
	p, err := st.CreatePartner(ctx, store.PartnerInput{Slug: "resell-co", Name: "Resell Co", TierID: &gold.ID, BillTo: store.BillToPartner})
	if err != nil {
		t.Fatalf("CreatePartner while the engine waits: %v", err)
	}
	if _, err := st.PutRetailRule(ctx, p.ID, store.RetailRule{Base: store.RetailBaseBuy, MarkupPct: "5"}); err != nil {
		t.Fatalf("PutRetailRule while the engine waits: %v", err)
	}
	if _, err := st.CreatePriceBook(ctx, store.PriceBookInput{Name: "NC 2026"}); err != nil {
		t.Fatalf("CreatePriceBook while the engine waits: %v", err)
	}
	src := mkSource(t, st, acme.ID, "proj-acme")
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	if _, err := st.RecordSpendStop(ctx, store.SpendStop{SourceID: src.ID, PeriodStart: start, StoppedAt: start.Add(48 * time.Hour),
		Until: start.AddDate(0, 1, 0), Accrued: "10", SpendLimit: "5"}); err != nil {
		t.Fatalf("RecordSpendStop while the engine waits: %v", err)
	}
	if err := st.RefuseWhileWaiting(ctx); err == nil {
		t.Fatal("the setup ended the wait; want the engine still waiting for the committed offer")
	}
}

// TestIntegrationGateRefusesWhenTheOutcomeCannotBeRead: an outcome the gate
// cannot read is never an open gate. With the outcome's column gone the gate
// answers the database error, and a class A writer writes nothing.
func TestIntegrationGateRefusesWhenTheOutcomeCannotBeRead(t *testing.T) {
	db := openPAYGUnmigrated(t, "offer_unreadable")
	ctx := context.Background()
	st := store.New(db)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	waitForOffer(t, st)
	if _, err := db.ExecContext(ctx, `ALTER TABLE default_offer RENAME COLUMN detail TO detail_gone`); err != nil {
		t.Fatal(err)
	}
	if err := st.RefuseWhileWaiting(ctx); err == nil || errors.Is(err, store.ErrConflict) {
		t.Fatalf("RefuseWhileWaiting with the outcome unreadable = %v; want the database error", err)
	}
	if _, err := st.ClosePeriod(ctx, "2026-07", nil, "0", "0", "a"); err == nil {
		t.Fatal("ClosePeriod with the outcome unreadable closed the period; want a refusal")
	}
	var periods int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM finance_periods`).Scan(&periods); err != nil || periods != 0 {
		t.Fatalf("finance_periods = %d, %v; want none", periods, err)
	}
}

// TestIntegrationPAYGMigrationRunsBeforeAnyWait: the migration that writes
// the pay-per-use prices at start runs once, at a version below the one that
// creates the table recording a wait, so a database that waits applied it
// before the wait and a later start writes no price.
func TestIntegrationPAYGMigrationRunsBeforeAnyWait(t *testing.T) {
	if store.MigrationPAYGPlatformBooks >= store.MigrationDefaultOffer {
		t.Fatalf("the PAYG prices migration is version %d, the wait's table %d; want the prices first",
			store.MigrationPAYGPlatformBooks, store.MigrationDefaultOffer)
	}
	db := openPAYGUnmigrated(t, "payg_before_offer")
	ctx := context.Background()
	st := store.New(db)
	if err := st.MigrateUpTo(ctx, store.MigrationPAYGPlatformBooks); err != nil {
		t.Fatal(err)
	}
	var noWaitTable bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('payg_before_offer.default_offer') IS NULL`).Scan(&noWaitTable); err != nil || !noWaitTable {
		t.Fatalf("the wait's table exists once the PAYG prices are written = %v, %v; want it absent", !noWaitTable, err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	waitForOffer(t, st)
	count := func() int {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM price_items`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if after := count(); after != before {
		t.Fatalf("a start while the engine waits wrote prices: %d items before, %d after", before, after)
	}
}

// TestIntegrationNoMoneyWhileWaiting: a plans book that existed before the
// wait (the built-in prices, 53.88 a year for m) is not used while the engine
// waits: a rating run writes nothing and says why, issuing the period's draft
// is refused, and usage is still taken in. After the import one run rates the
// whole period once, at the committed price (59.88 a year), and the statement
// is issued with its lines.
func TestIntegrationNoMoneyWhileWaiting(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	pb, _, err := st.EnsurePlanBook(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cust, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "acme", Name: "Acme", AdminEmail: "a@acme.example",
		Kind: "organization", OrgSlug: "acme", PlanSlug: "m", StartDate: "2026-08-01"})
	if err != nil {
		t.Fatal(err)
	}
	src, _, err := st.UpsertSource(ctx, cust.ID, store.SourceKindOrg, "", "acme")
	if err != nil {
		t.Fatal(err)
	}
	assignBook(t, st, src.ID, pb.ID)
	draft, err := st.WriteDraftStatement(ctx, store.StatementDraft{CustomerID: cust.ID, PeriodStart: day(2026, 8, 1), PeriodEnd: day(2026, 8, 31),
		Currency: "OMR", Subtotal: "1.000000", TaxRate: "0", Tax: "0", Total: "1.000000",
		Lines: []store.RatedLine{{SKU: "ecs.s6.large.2", Unit: "instance-hour", Quantity: "1", UnitPrice: "1.000000", Amount: "1.000000", ResourceCount: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	waitForOffer(t, st)
	labels, _ := json.Marshal(map[string]string{"name": "M plan", "plan": "m"})
	var recs []store.UsageRecord
	for h := 0; h < 168; h++ {
		start := day(2026, 8, 1).Add(time.Duration(h) * time.Hour)
		recs = append(recs, store.UsageRecord{CustomerID: cust.ID, SourceID: src.ID, ResourceID: "plan/m", ResourceKind: store.PlanKind,
			SKU: "plan.m", Quantity: "1", Unit: store.PlanUnit, WindowStart: start, WindowEnd: start.Add(time.Hour),
			Region: "me-east-215", Labels: labels})
	}
	if _, err := st.UpsertUsage(ctx, recs); err != nil {
		t.Fatalf("usage while the engine waits: %v; want it taken in", err)
	}
	_, err = rating.Run(ctx, st, "2026-08", cust.ID)
	refusedForWaiting(t, "a rating run", err)
	_, _, err = st.IssueStatementOnce(ctx, draft.ID)
	refusedForWaiting(t, "issuing the period's statement", err)
	var plans, lines, issued int
	if err := st.DB().QueryRowContext(ctx, `SELECT (SELECT count(*) FROM rated_lines WHERE sku = 'plan.m'), (SELECT count(*) FROM rated_lines),
		(SELECT count(*) FROM statements WHERE status <> 'draft')`).Scan(&plans, &lines, &issued); err != nil {
		t.Fatal(err)
	}
	if plans != 0 || lines != 1 || issued != 0 {
		t.Fatalf("while the engine waits: %d plan lines, %d lines, %d statements past draft; want 0, the draft's 1, 0", plans, lines, issued)
	}
	adopt(t, st, committedWithoutS(t))
	var stmtID string
	for run := 1; run <= 2; run++ {
		var amounts []string
		if stmtID, amounts = planLines(t, st, cust.ID); len(amounts) != 1 || amounts[0] != "1.126774" {
			t.Fatalf("run %d after the import: plan lines %v; want one, at the committed 59.88 a year (1.126774)", run, amounts)
		}
	}
	got, transitioned, err := st.IssueStatementOnce(ctx, stmtID)
	if err != nil || !transitioned || len(got.Lines) == 0 {
		t.Fatalf("issuing after the import = %d lines, transitioned %v, %v; want it issued with its lines", len(got.Lines), transitioned, err)
	}
}

// TestIntegrationNoteOfferNotImportedTakesTheLock: recording the wait takes
// the default offer's lock, so two replicas waiting at once write one row and
// neither fails.
func TestIntegrationNoteOfferNotImportedTakesTheLock(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	conn, err := st.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, offerLock); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	_, err = st.NoteOfferNotImported(short, noOffer)
	cancel()
	if err == nil {
		t.Error("the wait was recorded while another replica holds the lock")
	}
	if state, _, err := st.DefaultOfferOutcome(ctx); err != nil || state != "" {
		t.Errorf("the outcome while the lock is held = %q, %v; want none", state, err)
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, offerLock); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	waits := make([]bool, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			waits[i], errs[i] = st.NoteOfferNotImported(ctx, noOffer)
		}()
	}
	wg.Wait()
	for i := range 2 {
		if errs[i] != nil || !waits[i] {
			t.Errorf("replica %d: %v, %v; want waiting, no error", i, waits[i], errs[i])
		}
	}
	var rows int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM default_offer`).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("default_offer rows = %d, %v; want one", rows, err)
	}
	if _, detail, err := st.DefaultOfferOutcome(ctx); err != nil || detail != "not imported: "+noOffer {
		t.Errorf("the detail = %q, %v", detail, err)
	}
}

// TestIntegrationEngineWithPackagesNeverWaits: an engine that already holds
// package settings is never put to wait, whatever the outcome row says.
func TestIntegrationEngineWithPackagesNeverWaits(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	if _, err := st.EnsureDefaultOffer(ctx, offer.MustDefault(), "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().ExecContext(ctx, `DELETE FROM default_offer`); err != nil {
		t.Fatal(err)
	}
	waits, err := st.NoteOfferNotImported(ctx, noOffer)
	if err != nil || waits {
		t.Errorf("NoteOfferNotImported = %v, %v; an engine with packages never waits", waits, err)
	}
	var state string
	err = st.DB().QueryRowContext(ctx, `SELECT state FROM default_offer WHERE id = 1`).Scan(&state)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("default_offer row = %q, %v; want none", state, err)
	}
}

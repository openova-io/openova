package store

// What an erasure kept goes on its end day, against a real PostgreSQL
// (BSS-639). Same gate as voucher_integration_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

const endedOrder = "0a000000-0000-4000-8000-00000000000a"

// orgsGone reports every Organization of the orders as deleted, as
// MarkOrganizationDeleted does at the event of its deletion.
func orgsGone(t *testing.T, db *sql.DB) {
	t.Helper()
	mustExec(t, db, `INSERT INTO deleted_organizations (tenant_id) SELECT DISTINCT tenant_id FROM orders`)
}

// erase requests the erasure of a user and runs billing's part.
func eraseKeeping(t *testing.T, s *Store, user string, months int) *ErasureReport {
	t.Helper()
	ctx := context.Background()
	if err := s.SetPurchaseRecordsKeepMonths(ctx, months); err != nil {
		t.Fatal(err)
	}
	rep, err := s.RequestErasure(ctx, user, "admin", ErasureDetails{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EraseCustomer(ctx, rep.ID); err != nil {
		t.Fatal(err)
	}
	return rep
}

// runOn runs the deletion on a day and returns what it says it deleted.
func runOn(t *testing.T, s *Store, on string) map[string]int64 {
	t.Helper()
	deleted, err := s.deleteEndedRecords(context.Background(), "'"+on+"'::date")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, d := range deleted {
		out[d.What] += d.Count
	}
	return out
}

func count(t *testing.T, db *sql.DB, query string, args ...any) (n int) {
	t.Helper()
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// The record of a finished pay-back goes with its order, also on a table made
// before it could. One whose money has not moved holds the purchase, although the
// Organization is deleted: the money goes back by what the ledger says.
func TestDeleteEndedRecords_APayBackHoldsThePurchaseUntilItIsPaid(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	mustExec(t, db, `ALTER TABLE order_pay_backs DROP CONSTRAINT order_pay_backs_order_id_fkey,
		ADD CONSTRAINT order_pay_backs_order_id_fkey FOREIGN KEY (order_id) REFERENCES orders(id)`)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	rep := seedPerson(t, s, db)
	orgsGone(t, db)
	if err := s.EraseCustomer(ctx, rep.ID); err != nil {
		t.Fatal(err)
	}
	const his = `(SELECT o.id FROM orders o JOIN customers c ON c.id = o.customer_id WHERE c.user_id = 'user-c1')`
	mustExec(t, db, `UPDATE order_pay_backs SET paid_at = NULL WHERE order_id IN `+his)
	got := runOn(t, s, "2040-01-01")
	for _, what := range []string{"paid orders", "entries of the credit account", "redeemed vouchers"} {
		if got[what] != 0 {
			t.Errorf("%d %s went while the payment is on its way back", got[what], what)
		}
	}
	if n := count(t, db, `SELECT count(*) FROM order_pay_backs WHERE order_id IN `+his); n != 1 {
		t.Fatalf("%d records of the open pay-back, want 1", n)
	}
	mustExec(t, db, `UPDATE order_pay_backs SET paid_at = now() WHERE paid_at IS NULL`)
	want := map[string]int64{"paid orders": 1, "entries of the credit account": 2, "redeemed vouchers": 1}
	if got := runOn(t, s, "2040-01-01"); !maps.Equal(got, want) {
		t.Fatalf("after the payment went back %v went, want %v", got, want)
	}
	if n := count(t, db, `SELECT count(*) FROM order_pay_backs`); n != 1 {
		t.Fatalf("%d records of pay-backs stay, want the neighbour's", n)
	}
}

// Every kind stays until the day before the one the report named and is gone
// on it; the neighbour and the erased person's row stay.
func TestDeleteEndedRecords_EachKindGoesOnTheDayTheReportNamed(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	rep := seedPerson(t, s, db)
	orgsGone(t, db)
	if err := s.EraseCustomer(ctx, rep.ID); err != nil {
		t.Fatal(err)
	}
	before := contents(t, db)
	kept := func(what string) int {
		for _, r := range erasureRecords {
			if r.what == what {
				return count(t, db, `SELECT count(*) FROM `+r.table+` d JOIN customers c ON c.id = d.customer_id WHERE c.user_id = 'user-c1'`+r.only)
			}
		}
		t.Fatalf("no kind %s", what)
		return 0
	}
	for _, step := range []struct {
		last, end string
		gone      map[string]int64
	}{
		{"2032-06-29", "2032-06-30", map[string]int64{"invoices of the former card checkout": 1, "subscriptions of the former card checkout": 1}},
		{"2033-01-30", "2033-01-31", map[string]int64{"paid orders": 1}},
		{"2033-02-09", "2033-02-10", map[string]int64{"entries of the credit account": 2, "redeemed vouchers": 1}},
		{"2033-02-28", "2033-03-01", map[string]int64{"orders without a payment": 1}},
	} {
		if got := runOn(t, s, step.last); len(got) != 0 {
			t.Fatalf("on %s, the day before the end, %v went", step.last, got)
		}
		for what, n := range step.gone {
			if got := kept(what); int64(got) != n {
				t.Fatalf("%s on %s: %d rows, want %d", what, step.last, got, n)
			}
		}
		if got := runOn(t, s, step.end); !maps.Equal(got, step.gone) {
			t.Fatalf("on %s %v went, want %v", step.end, got, step.gone)
		}
		for what := range step.gone {
			if got := kept(what); got != 0 {
				t.Fatalf("%s on %s: %d rows stay", what, step.end, got)
			}
		}
		// A second run on the day changes nothing, not even a count.
		first := contents(t, db)
		if got := runOn(t, s, step.end); len(got) != 0 || !maps.Equal(contents(t, db), first) {
			t.Fatalf("the second run on %s changed something: %v", step.end, got)
		}
	}
	after := contents(t, db)
	for table, text := range before {
		var others []string
		for _, line := range strings.Split(text, "\n") {
			if strings.Contains(line, "user-c2") {
				others = append(others, line)
			}
		}
		for _, line := range others {
			if !strings.Contains(after[table], line) {
				t.Errorf("%s lost the neighbour's row %s", table, line)
			}
		}
	}
	if n := count(t, db, `SELECT count(*) FROM credit_ledger l JOIN customers c ON c.id = l.customer_id WHERE c.user_id = 'user-c2'`); n != 2 {
		t.Errorf("the neighbour has %d ledger entries, want 2", n)
	}
	if after["customers"] != before["customers"] {
		t.Error("a row of customers changed")
	}
	// The digest in the request is what a later write of the address is compared
	// with, so the request outlives every record.
	if n := count(t, db, `SELECT count(*) FROM event_outbox WHERE subject = $1`, ErasureRequestedSubject); n != 1 || after["event_outbox"] != before["event_outbox"] {
		t.Errorf("%d requests of the erasure in the outbox, want 1, and no row of it changed", n)
	}
	report, err := s.GetErasure(ctx, rep.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ended []string
	for _, e := range report.Ended {
		ended = append(ended, fmt.Sprintf("%s %s %d", e.DeletedOn, e.What, e.Count))
	}
	if want := []string{
		"2032-06-30 invoices of the former card checkout 1", "2032-06-30 subscriptions of the former card checkout 1",
		"2033-01-31 paid orders 1", "2033-02-10 entries of the credit account 2", "2033-02-10 redeemed vouchers 1",
		"2033-03-01 orders without a payment 1"}; !slices.Equal(ended, want) {
		t.Errorf("the report says %v went, want %v", ended, want)
	}
}

// Of three orders that end yesterday, today and tomorrow only the last stays;
// the ledger waits for its newest entry, so the balance never changes in part.
func TestDeleteEndedRecords_YesterdayTodayTomorrow(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	c := mkCustomer(t, s, "c1")
	mustExec(t, db, `INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, status, created_at)
		SELECT $1, tenant, 'm', 1, status, at::timestamptz FROM (VALUES
			('y', 'completed', '2026-05-09T23:59:59Z'), ('t', 'completed', '2026-05-10T23:59:59Z'), ('m', 'completed', '2026-05-11T00:00:00Z'),
			('y', 'pending', '2026-05-09T00:00:00Z'), ('t', 'pending', '2026-05-10T00:00:00Z'), ('m', 'pending', '2026-05-11T00:00:00Z')) v(tenant, status, at)`, c.ID)
	mustExec(t, db, `INSERT INTO credit_ledger (customer_id, amount_omr, reason, created_at) VALUES
		($1, 10, 'grant', '2026-05-09T00:00:00Z'), ($1, -3, 'order', '2026-05-11T00:00:00Z')`, c.ID)
	orgsGone(t, db)
	eraseKeeping(t, s, "user-c1", 12)

	if got, want := runOn(t, s, "2027-05-10"), (map[string]int64{"paid orders": 2, "orders without a payment": 2}); !maps.Equal(got, want) {
		t.Fatalf("today %v went, want %v", got, want)
	}
	if n := count(t, db, `SELECT count(*) FROM orders WHERE tenant_id = 'm'`); n != 2 || count(t, db, `SELECT count(*) FROM orders`) != 2 {
		t.Fatalf("%d orders that end tomorrow stay, want those 2 alone", n)
	}
	if got, err := s.GetCreditBalanceMicroOMR(context.Background(), c.ID); err != nil || got != 7*MicroPerOMR {
		t.Fatalf("balance = %d, %v; a part of the ledger went", got, err)
	}
	if got, want := runOn(t, s, "2027-05-11"), (map[string]int64{"paid orders": 1, "orders without a payment": 1, "entries of the credit account": 2}); !maps.Equal(got, want) {
		t.Fatalf("tomorrow %v went, want %v", got, want)
	}
}

// The database and the report agree on the day at the end of a month, and the
// day is the one time.AddDate gives.
func TestErasureEndDay_IsTheDayOfAddDate(t *testing.T) {
	_, db, cleanup := freshSchema(t)
	defer cleanup()
	for at := time.Date(2027, 11, 25, 23, 30, 0, 0, time.UTC); at.Year() < 2029; at = at.AddDate(0, 0, 1) {
		for _, months := range []int{1, 3, 12, 15, 84} {
			var got string
			if err := db.QueryRow(`SELECT `+erasureEndDay("$1::timestamptz", "$2::int")+`::text`, at, months).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if want := at.AddDate(0, months, 0).Format(time.DateOnly); got != want {
				t.Fatalf("%s and %d months end on %s, want %s", at.Format(time.DateOnly), months, got, want)
			}
		}
	}
}

// The last invoices of a deleted Organization still find its order: the day
// moves with the last debit.
func TestDeleteEndedRecords_AnOrderThatIsStillDebitedStays(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	c := mkCustomer(t, s, "c1")
	mustExec(t, db, `INSERT INTO orders (id, customer_id, tenant_id, plan_id, amount_omr, status, created_at)
		VALUES ('0a000000-0000-4000-8000-00000000000a', $1, 'org', 'm', 1, 'completed', '2026-01-10T00:00:00Z')`, c.ID)
	mustExec(t, db, `INSERT INTO credit_ledger (customer_id, amount_omr, reason, created_at) VALUES ($1, 10, 'grant', '2026-01-10T00:00:00Z')`, c.ID)
	orgsGone(t, db)
	eraseKeeping(t, s, "user-c1", 12)
	mustExec(t, db, `INSERT INTO credit_ledger (customer_id, amount_omr, reason, order_id, external_ref, created_at)
		VALUES ($1, -1, 'usage', '0A000000-0000-4000-8000-00000000000A', 'st-1', '2026-12-31T00:00:00Z')`, c.ID)

	if got := runOn(t, s, "2027-12-30"); len(got) != 0 {
		t.Fatalf("%v went although a debit of the last year names the order", got)
	}
	if _, _, _, err := s.DebitWallet(context.Background(), "0a000000-0000-4000-8000-00000000000a", -MicroPerOMR, "usage", "st-2"); err != nil {
		t.Fatalf("a debit no longer finds its order: %v", err)
	}
	mustExec(t, db, `DELETE FROM credit_ledger WHERE external_ref = 'st-2'`)
	if got, want := runOn(t, s, "2027-12-31"), (map[string]int64{"paid orders": 1, "entries of the credit account": 2}); !maps.Equal(got, want) {
		t.Fatalf("%v went, want %v", got, want)
	}
}

// keptLines are the lines of the report's records, "what: count, day".
func keptLines(t *testing.T, db *sql.DB) []string {
	t.Helper()
	sent := answersSent(t, db)
	var a ErasureAnswer
	if err := json.Unmarshal([]byte(sent[len(sent)-1]), &a); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, k := range a.Kept {
		if strings.HasPrefix(k.What, "user id") {
			continue
		}
		until := "no end"
		if k.Until != nil {
			until = *k.Until
		}
		out = append(out, fmt.Sprintf("%s: %d, %s", k.What, k.Count, until))
	}
	return out
}

// A running Organization keeps its paid order, the credit and the vouchers of
// its erased buyer, however long nothing is debited, and the report names no
// end day for them. Once its deletion is reported they go.
func TestDeleteEndedRecords_ARunningOrganizationKeepsItsOrderAndCredit(t *testing.T) {
	for _, c := range []struct {
		name, status string
		months       int
		debit        string // the last debit, "" for none
		day          string // the day the records would have ended on
	}{
		{"never debited", "completed", 12, "", "2027-01-03"},
		{"debited every month, kept one month", "completed", 1, "2026-02-03T09:00:00Z", "2026-03-03"},
		{"debited on an order that was not paid", "pending", 1, "2026-02-03T09:00:00Z", "2026-03-03"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, db, cleanup := freshSchema(t)
			defer cleanup()
			ctx := context.Background()
			customer := mkCustomer(t, s, "c1")
			mustExec(t, db, `INSERT INTO orders (id, customer_id, tenant_id, plan_id, amount_omr, status, created_at)
				VALUES ('`+endedOrder+`', $1, 'org-runs', 'm', 1, $2, '2026-01-03T09:00:00Z')`, customer.ID, c.status)
			mustExec(t, db, `INSERT INTO credit_ledger (customer_id, amount_omr, reason, created_at) VALUES ($1, 50, 'grant', '2026-01-03T00:00:00Z')`, customer.ID)
			mustExec(t, db, `INSERT INTO promo_codes (code, credit_omr) VALUES ('A', 5)`)
			mustExec(t, db, `INSERT INTO promo_redemptions (customer_id, code, created_at) VALUES ($1, 'A', '2026-01-03T00:00:00Z')`, customer.ID)
			credit, entries := int64(50), int64(1)
			if c.debit != "" {
				mustExec(t, db, `INSERT INTO credit_ledger (customer_id, amount_omr, reason, order_id, created_at) VALUES ($1, -1, 'usage', '`+endedOrder+`', $2)`, customer.ID, c.debit)
				credit, entries = 49, 2
			}
			eraseKeeping(t, s, "user-c1", c.months)
			kind := "paid orders"
			if c.status != "completed" {
				kind = erasureUnpaidOrders
			}
			for _, what := range []string{kind + ": 1", fmt.Sprintf("entries of the credit account: %d", entries), "redeemed vouchers: 1"} {
				line := strings.Replace(what, ": ", " while the Organization runs: ", 1) + ", no end"
				if kept := keptLines(t, db); !slices.Contains(kept, line) || len(kept) != 3 {
					t.Errorf("the report keeps %q, want three lines with %q", kept, line)
				}
			}

			if got := runOn(t, s, c.day); len(got) != 0 {
				t.Errorf("%v went from a running Organization", got)
			}
			if got, err := s.GetCreditBalanceMicroOMR(ctx, customer.ID); err != nil || got != credit*MicroPerOMR {
				t.Errorf("credit = %d, %v; want %d", got, err, credit*MicroPerOMR)
			}
			if o, err := s.PaidOrderOfTenant(ctx, "org-runs"); err != nil || (o != nil) != (c.status == "completed") {
				t.Errorf("paid order = %v, %v", o, err)
			}
			if _, _, _, err := s.DebitWallet(ctx, endedOrder, -MicroPerOMR, "usage", "st-9"); err != nil {
				t.Errorf("the next debit: %v", err)
			}
			mustExec(t, db, `DELETE FROM credit_ledger WHERE external_ref = 'st-9'`)

			if err := s.MarkOrganizationDeleted(ctx, "org-runs"); err != nil {
				t.Fatal(err)
			}
			if got, want := runOn(t, s, c.day), (map[string]int64{kind: 1, "entries of the credit account": entries, "redeemed vouchers": 1}); !maps.Equal(got, want) {
				t.Errorf("after the deletion %v went, want %v", got, want)
			}
		})
	}
}

// What an erased account bought through a session that was still open is the
// purchase of a running Organization too. The order stands for one written
// before the database refused it, so a rule of the table does not judge it.
func TestDeleteEndedRecords_APurchaseAfterTheErasureStays(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	c := mkCustomer(t, s, "c1")
	mkPromo(t, s, "GIFT", 20, 0)
	eraseKeeping(t, s, "user-c1", 1)
	mustExec(t, db, `ALTER TABLE orders DISABLE TRIGGER USER`)
	if _, err := s.CreditOnlyCheckout(ctx, &Order{CustomerID: c.ID, TenantID: "org-new", PlanID: "m", AmountOMR: 5, Status: "completed", PromoCode: "GIFT", PriceSource: "catalog"}, nil); err != nil {
		t.Fatal(err)
	}
	before, err := s.GetCreditBalanceMicroOMR(ctx, c.ID)
	if err != nil || before != 15*MicroPerOMR {
		t.Fatalf("credit = %d, %v", before, err)
	}
	if got := runOn(t, s, "2099-01-01"); len(got) != 0 {
		t.Errorf("%v went", got)
	}
}

// Billing's answers from before the daily run named no end day for an order
// without a payment: such an order stays, the others go.
func TestDeleteEndedRecords_AnOlderReportWithoutAnEndDayHolds(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	c := mkCustomer(t, s, "c1")
	mustExec(t, db, `INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, status, created_at) VALUES
		($1, 'org', 'm', 1, 'pending', '2026-01-10T00:00:00Z'), ($1, 'org', 'm', 1, 'completed', '2026-01-10T00:00:00Z')`, c.ID)
	orgsGone(t, db)
	rep := eraseKeeping(t, s, "user-c1", 12)
	mustExec(t, db, `UPDATE customer_erasures SET billing_answer = jsonb_set(billing_answer, '{kept,1,until}', 'null')
		WHERE billing_answer->'kept'->1->>'what' = 'orders without a payment'`)
	if got, want := runOn(t, s, "2027-01-10"), (map[string]int64{"paid orders": 1}); !maps.Equal(got, want) {
		t.Errorf("%v went, want %v", got, want)
	}
	r, err := s.GetErasure(context.Background(), rep.ID)
	if err != nil || len(r.Ended) != 1 || r.Ended[0].What != "paid orders" {
		t.Errorf("the report says %+v went, %v", r.Ended, err)
	}
}

// The run takes the day from the clock of the database, in UTC, whatever time
// zone a connection has.
func TestDeleteEndedRecords_TodayIsTheDayOfTheDatabase(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	db.SetMaxOpenConns(1)
	c := mkCustomer(t, s, "c1")
	mustExec(t, db, `INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, status, created_at)
		SELECT $1, org, 'm', 1, 'completed', (date_trunc('day', now(), 'UTC') + since) - interval '48 months' FROM (VALUES
			('today', interval '23 hours 59 minutes'), ('tomorrow', interval '24 hours')) v(org, since)`, c.ID)
	orgsGone(t, db)
	eraseKeeping(t, s, "user-c1", 48)
	for i, zone := range []string{"Pacific/Kiritimati", "Pacific/Pago_Pago"} {
		mustExec(t, db, `SET timezone = '`+zone+`'`)
		deleted, err := s.DeleteEndedRecords(context.Background())
		if err != nil || len(deleted) != 1-i {
			t.Fatalf("%s: %+v, %v; want the order that ends today once", zone, deleted, err)
		}
	}
	var left string
	if err := db.QueryRow(`SELECT string_agg(tenant_id, ',') FROM orders`).Scan(&left); err != nil || left != "tomorrow" {
		t.Errorf("left: %q, %v; want the order that ends tomorrow", left, err)
	}
}

// A customer who is not erased, and one whose erasure billing has not done
// yet, keep everything however old it is.
func TestDeleteEndedRecords_OnlyAfterAnErasure(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	rep := seedPerson(t, s, db) // requested, not run
	before := contents(t, db)
	if got := runOn(t, s, "2099-01-01"); len(got) != 0 || !maps.Equal(contents(t, db), before) {
		t.Fatalf("%v went before the erasure %s ran", got, rep.ID)
	}
}

// Two replicas at the same time delete and count once. A run cut in the middle
// leaves nothing done, stops no other customer, and the next one ends it.
func TestDeleteEndedRecords_TwoReplicasAndACut(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	seedPerson(t, s, db)
	orgsGone(t, db)
	first, second := eraseKeeping(t, s, "user-c1", 84), eraseKeeping(t, s, "user-c2", 84)
	mustExec(t, db, `ALTER TABLE customer_erasure_ended ADD CONSTRAINT cut CHECK (erasure_id <> '`+first.ID+`' OR what <> 'orders without a payment')`)
	before := contents(t, db)["credit_ledger"]
	deleted, err := s.deleteEndedRecords(ctx, `'2040-01-01'::date`)
	if err == nil {
		t.Fatal("a customer that failed is not reported")
	}
	if strings.Contains(err.Error(), "user-c1") {
		t.Errorf("the error names the person: %v", err)
	}
	for _, d := range deleted {
		if d.ErasureID != second.ID {
			t.Errorf("the customer that was cut lost %+v", d)
		}
	}
	if len(deleted) != 6 || count(t, db, `SELECT count(*) FROM credit_ledger`) != 2 {
		t.Fatalf("%d kinds went, ledger before:\n%s\nafter:\n%s", len(deleted), before, contents(t, db)["credit_ledger"])
	}
	mustExec(t, db, `ALTER TABLE customer_erasure_ended DROP CONSTRAINT cut`)

	type result struct {
		n   int
		err error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			d, err := s.deleteEndedRecords(ctx, `'2040-01-01'::date`)
			results <- result{len(d), err}
		}()
	}
	a, b := <-results, <-results
	if err := errors.Join(a.err, b.err); err != nil {
		t.Fatal(err)
	}
	if a.n+b.n != 6 || a.n*b.n != 0 {
		t.Errorf("the two runs deleted %d and %d kinds, want 6 by one of them", a.n, b.n)
	}
	if n := count(t, db, `SELECT sum(count) FROM customer_erasure_ended WHERE erasure_id = $1`, first.ID); n != 7 {
		t.Errorf("%d records are counted, want 7", n)
	}
	if n := count(t, db, `SELECT count(*) FROM customer_erasure_ended e WHERE e::text LIKE '%user-c%' OR e::text LIKE '%@%'`); n != 0 {
		t.Errorf("%d counts name a person", n)
	}
}

// An account that was erased twice keeps its records for the longer time.
func TestDeleteEndedRecords_TheLongerKeepingTimeCounts(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	c := mkCustomer(t, s, "c1")
	mustExec(t, db, `INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, status, created_at)
		VALUES ($1, 'org', 'm', 1, 'completed', '2026-01-10T00:00:00Z')`, c.ID)
	orgsGone(t, db)
	first := eraseKeeping(t, s, "user-c1", 24)
	mustExec(t, db, `UPDATE customer_erasures SET completed_at = now()`)
	mustExec(t, db, `UPDATE customers SET email = 'c1@example.com'`)
	second := eraseKeeping(t, s, "user-c1", 12)
	if first.ID == second.ID {
		t.Fatal("one erasure, want two")
	}
	if got := runOn(t, s, "2028-01-09"); len(got) != 0 {
		t.Fatalf("%v went although the first report named 2028-01-10", got)
	}
	if got := runOn(t, s, "2028-01-10"); got["paid orders"] != 1 {
		t.Fatalf("%v went, want the order", got)
	}
}

// A person with two accounts finds both in the report of either erasure.
func TestErasureReport_NamesEveryAccountOfThePerson(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	mkCustomer(t, s, "c1")
	mkCustomer(t, s, "c2")
	mustExec(t, db, `INSERT INTO customers (user_id, tenant_id, email) VALUES ('second', 'org-2', ' C1@example.com ')`)
	first := eraseKeeping(t, s, "user-c1", 12)
	accounts := func(id string) string {
		t.Helper()
		rep, err := s.GetErasure(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, a := range rep.Accounts {
			by := "none"
			if a.ErasureID != nil {
				by = *a.ErasureID
			}
			out = append(out, fmt.Sprintf("%s %v %s", a.UserID, a.Erased, by))
		}
		return strings.Join(out, ", ")
	}
	if got, want := accounts(first.ID), "user-c1 true "+first.ID+", second false none"; got != want {
		t.Fatalf("accounts: %s, want %s", got, want)
	}
	// The first account has no address any more; the second erasure still finds it.
	second := eraseKeeping(t, s, "second", 12)
	if got, want := accounts(second.ID), "second true "+second.ID+", user-c1 true "+first.ID; got != want {
		t.Fatalf("accounts: %s, want %s", got, want)
	}
	if got, want := accounts(first.ID), "user-c1 true "+first.ID+", second true "+second.ID; got != want {
		t.Fatalf("accounts: %s, want %s", got, want)
	}
	// An erasure from before the accounts were noted.
	mustExec(t, db, `DELETE FROM customer_erasure_accounts`)
	if got, want := accounts(first.ID), "user-c1 true "+first.ID; got != want {
		t.Fatalf("accounts of an older erasure: %s, want %s", got, want)
	}
	// The answer that leaves on the bus carries no user id.
	for _, sent := range answersSent(t, db) {
		if strings.Contains(sent, "user-c1") || strings.Contains(sent, "second") {
			t.Errorf("the answer names an account: %s", sent)
		}
	}
}

// An account opened between the request and the erasure joins the list.
func TestErasureReport_AnAccountOpenedMeanwhileIsNamed(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	mkCustomer(t, s, "c1")
	if err := s.SetPurchaseRecordsKeepMonths(ctx, 12); err != nil {
		t.Fatal(err)
	}
	rep, err := s.RequestErasure(ctx, "user-c1", "admin", ErasureDetails{})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO customers (user_id, tenant_id, email) VALUES ('late', 'org-2', 'c1@example.com')`)
	if err := s.EraseCustomer(ctx, rep.ID); err != nil {
		t.Fatal(err)
	}
	if rep, err = s.GetErasure(ctx, rep.ID); err != nil || len(rep.Accounts) != 2 || rep.Accounts[1].UserID != "late" {
		t.Fatalf("accounts = %+v, %v; want the late one too", rep.Accounts, err)
	}
}

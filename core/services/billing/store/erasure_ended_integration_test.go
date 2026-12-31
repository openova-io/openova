package store

// What an erasure kept goes on its end day, against a real PostgreSQL
// (BSS-639). Same gate as voucher_integration_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

func day(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := time.Parse(time.DateOnly, s)
	if err != nil {
		t.Fatal(err)
	}
	return d.Add(15 * time.Hour)
}

// erase requests the erasure of a user and runs billing's part.
func erase(t *testing.T, s *Store, user string, months int) *ErasureReport {
	t.Helper()
	ctx := context.Background()
	if err := s.SetPurchaseRecordsKeepMonths(ctx, months); err != nil {
		t.Fatal(err)
	}
	rep, err := s.RequestErasure(ctx, user, "admin")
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
	deleted, err := s.DeleteEndedRecords(context.Background(), day(t, on))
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

// Every kind stays until the day before the one the report named and is gone
// on it; the neighbour and the erased person's row stay.
func TestDeleteEndedRecords_EachKindGoesOnTheDayTheReportNamed(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	rep := seedPerson(t, s, db)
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
	erase(t, s, "user-c1", 12)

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

// An Organization that is still debited keeps its order: the day moves with
// the last debit, and the debit goes on finding the order.
func TestDeleteEndedRecords_AnOrderThatIsStillDebitedStays(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	c := mkCustomer(t, s, "c1")
	mustExec(t, db, `INSERT INTO orders (id, customer_id, tenant_id, plan_id, amount_omr, status, created_at)
		VALUES ('0a000000-0000-4000-8000-00000000000a', $1, 'org', 'm', 1, 'completed', '2026-01-10T00:00:00Z')`, c.ID)
	mustExec(t, db, `INSERT INTO credit_ledger (customer_id, amount_omr, reason, created_at) VALUES ($1, 10, 'grant', '2026-01-10T00:00:00Z')`, c.ID)
	erase(t, s, "user-c1", 12)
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
	first, second := erase(t, s, "user-c1", 84), erase(t, s, "user-c2", 84)
	mustExec(t, db, `ALTER TABLE customer_erasure_ended ADD CONSTRAINT cut CHECK (erasure_id <> '`+first.ID+`' OR what <> 'orders without a payment')`)
	before := contents(t, db)["credit_ledger"]
	deleted, err := s.DeleteEndedRecords(ctx, day(t, "2040-01-01"))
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
			d, err := s.DeleteEndedRecords(ctx, day(t, "2040-01-01"))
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
	first := erase(t, s, "user-c1", 24)
	mustExec(t, db, `UPDATE customer_erasures SET completed_at = now()`)
	mustExec(t, db, `UPDATE customers SET email = 'c1@example.com'`)
	second := erase(t, s, "user-c1", 12)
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
	first := erase(t, s, "user-c1", 12)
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
	second := erase(t, s, "second", 12)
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
	rep, err := s.RequestErasure(ctx, "user-c1", "admin")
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

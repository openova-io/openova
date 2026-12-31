package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// eraseToday is the day the runs of these tests take place on. A keeping time
// of 84 months ends on it for what was issued on 2020-03-10.
var eraseToday = time.Date(2027, 3, 10, 9, 0, 0, 0, time.UTC)

// eraseSold gives customer id an issued invoice with everything that hangs on
// it, all dated at (YYYY-MM-DD). number tells the invoices of a test apart.
func eraseSold(t *testing.T, db *sql.DB, id, number, at string) {
	t.Helper()
	var statement, payment string
	if err := db.QueryRow(`INSERT INTO statements (customer_id, period_start, period_end, currency, status, issued_at, invoice_number, total)
		VALUES ($1, ($2::date - 40), ($2::date - 10), 'OMR', 'issued', $2::date, $3, 5) RETURNING id`, id, at, number).Scan(&statement); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`INSERT INTO payments (customer_id, statement_id, amount, paid_at, reference) VALUES ($1, $2, 5, $3::date, $4) RETURNING id`,
		id, statement, at, "pay "+number).Scan(&payment); err != nil {
		t.Fatal(err)
	}
	eraseExec(t, db, `INSERT INTO einvoice_documents (statement_id, profile, document) VALUES ($1, 'p', '{"no": "1"}')`, statement)
	eraseExec(t, db, `INSERT INTO credit_notes (customer_id, statement_id, number, currency, subtotal, tax, total, issued_at) VALUES ($1, $2, $3, 'OMR', 1, 0, 1, $4::date)`,
		id, statement, "C-"+number, at)
	eraseExec(t, db, `INSERT INTO payment_intents (customer_id, purpose, statement_id, amount, currency, payment_id, created_at) VALUES ($1, 'checkout', $2, 5, 'OMR', $3, $4::date)`,
		id, statement, payment, at)
	eraseExec(t, db, `INSERT INTO account_entries (customer_id, kind, amount, currency, statement_id, entered_at) VALUES ($1, 'invoice', 5, 'OMR', $2, $3::date)`,
		id, statement, at)
	eraseExec(t, db, `INSERT INTO commercial_outbox (idempotency_key, statement_id, customer_id, document, created_at) VALUES ($1, $2, $3, '{}', $4::date)`,
		number, statement, id, at)
	eraseExec(t, db, `INSERT INTO finance_periods (period, status) VALUES (left($1, 7), 'closed') ON CONFLICT DO NOTHING`, at)
	eraseExec(t, db, `INSERT INTO finance_journal_lines (period, seq, entry_date, event_kind, account_key, debit, customer_id, customer_name, reference, memo)
		SELECT left($1, 7), count(*) + 1, $1::date, 'invoice', 'receivable', 5, $2::uuid, $3, $4, 'sold to ' || $3 FROM finance_journal_lines`, at, id, "Shop of "+erasePerson, number)
	eraseExec(t, db, `INSERT INTO finance_reconciliation_lines (run_id, bucket, settled_date, customer_id, customer_name, gateway_reference)
		SELECT id, 'matched', $1::date, $2::uuid, $3, $4 FROM finance_reconciliations`, at, id, "Shop of "+erasePerson, number)
}

func eraseBooks(t *testing.T, db *sql.DB) {
	t.Helper()
	eraseExec(t, db, `INSERT INTO finance_reconciliations (gateway, currency) VALUES ('g', 'OMR')`)
}

// eraseRecords counts what customer id still has in each record table.
func eraseRecords(t *testing.T, db *sql.DB, id string) int {
	t.Helper()
	total := 0
	for _, table := range []string{"statements", "payments", "credit_notes", "payment_intents", "account_entries", "commercial_outbox"} {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM `+table+` WHERE customer_id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		total += n
	}
	return total
}

func eraseRun(t *testing.T, st *store.Store, now time.Time) []store.EndedRecords {
	t.Helper()
	d, err := st.DeleteEndedRecords(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func erasePersonNow(t *testing.T, st *store.Store) store.ErasureAnswer {
	t.Helper()
	if err := st.EraseCustomer(context.Background(), eraseRequest(eraseID)); err != nil {
		t.Fatal(err)
	}
	a := eraseAnswers(t, st)
	if len(a) != 1 {
		t.Fatalf("%d answers, want one", len(a))
	}
	return a[0]
}

// eraseWhole is the state of every table the run may write, to compare.
func eraseWhole(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out strings.Builder
	for _, table := range []string{"erasures", "erasure_ended", "customers", "customer_payment_methods", "role_bindings", "statements", "einvoice_documents",
		"payments", "credit_notes", "payment_intents", "account_entries", "commercial_outbox", "finance_journal_lines", "finance_reconciliation_lines"} {
		var s sql.NullString
		if err := db.QueryRow(`SELECT string_agg(t::text, E'\n' ORDER BY t::text) FROM ` + table + ` t`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s\n%s\n", table, s.String)
	}
	return out.String()
}

// TestErasureEnded_YesterdayTodayTomorrow: what is due goes, what is due
// tomorrow stays whole, and the report named exactly these days.
func TestErasureEnded_YesterdayTodayTomorrow(t *testing.T) {
	for _, c := range []struct {
		name, issued, until string
		gone                bool
	}{
		{"yesterday", "2020-03-09", "2027-03-09", true},
		{"today", "2020-03-10", "2027-03-10", true},
		{"tomorrow", "2020-03-11", "2027-03-11", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := testdb.Open(t)
			db := st.DB()
			eraseBooks(t, db)
			eraseCustomer(t, db, eraseClosed, "closed", "organization", "active")
			eraseCustomer(t, db, eraseEmpty, "somebody-else", "external", "active")
			eraseExec(t, db, `UPDATE customers SET admin_email = 'other@example.com', name = 'Other', po_reference = '' WHERE id = $1`, eraseEmpty)
			eraseSold(t, db, eraseClosed, "I-1", c.issued)
			eraseSold(t, db, eraseEmpty, "I-2", c.issued)
			eraseExec(t, db, `UPDATE finance_journal_lines SET customer_name = 'Other', memo = '' WHERE customer_id = $1`, eraseEmpty)
			eraseExec(t, db, `UPDATE finance_reconciliation_lines SET customer_name = 'Other' WHERE customer_id = $1`, eraseEmpty)
			eraseClose(t, st, eraseClosed)
			a := erasePersonNow(t, st)
			for _, what := range []string{"issued invoices", "electronic invoices", "name and tax data of the customer on its invoices", "credit notes", "payments",
				"payment requests", "entries of the customer's account", "invoice records handed to the finance system", "booking lines", "reconciliation lines"} {
				if k := eraseKeptItem(a, what); k == nil || k.Count != 1 || k.Until == nil || *k.Until != c.until {
					t.Errorf("%s kept as %+v, want one until %s", what, k, c.until)
				}
			}
			before := eraseWhole(t, db)
			deleted := eraseRun(t, st, eraseToday)
			if !c.gone {
				if len(deleted) != 0 || eraseWhole(t, db) != before {
					t.Errorf("deleted %+v a day too early", deleted)
				}
				return
			}
			if len(deleted) != 10 {
				t.Errorf("deleted %+v, want each of the ten kinds once", deleted)
			}
			for _, d := range deleted {
				if d.ErasureID != eraseID || d.Count != 1 || strings.Contains(d.What, "@") {
					t.Errorf("deleted %+v, want one record named by the erasure and its kind", d)
				}
			}
			if n := eraseRecords(t, db, eraseClosed); n != 0 {
				t.Errorf("%d records of the person left", n)
			}
			if n := eraseRecords(t, db, eraseEmpty); n != 6 {
				t.Errorf("another customer has %d of its 6 records", n)
			}
			if hits := eraseHits(t, db, erasePerson); len(hits) != 0 {
				t.Errorf("the address is still in %v", hits)
			}
			var name, tax, debit string
			if err := db.QueryRow(`SELECT c.name, c.tax_registration_number, l.debit::numeric(10,0)::text FROM customers c JOIN finance_journal_lines l ON l.customer_id = c.id WHERE c.id = $1`,
				eraseClosed).Scan(&name, &tax, &debit); err != nil {
				t.Fatal(err)
			}
			if name != "erased:"+eraseID || tax != "" || debit != "5" {
				t.Errorf("customer %q, tax number %q, booked amount %s; want the pseudonym, none, and the amount in the books", name, tax, debit)
			}
			var lines, counted int
			if err := db.QueryRow(`SELECT count(*), sum(count) FROM erasure_ended WHERE erasure_id = $1 AND deleted_on = '2027-03-10'`, eraseID).Scan(&lines, &counted); err != nil {
				t.Fatal(err)
			}
			if lines != 10 || counted != 10 {
				t.Errorf("%d lines count %d records, want ten each", lines, counted)
			}
			after := eraseWhole(t, db)
			if again := eraseRun(t, st, eraseToday.AddDate(1, 0, 0)); len(again) != 0 || eraseWhole(t, db) != after {
				t.Errorf("a second run deleted %+v or changed a row", again)
			}
		})
	}
}

// TestErasureEnded_RecordsOfACustomerGoTogether: an old invoice waits for the
// customer's last one, and a second customer of the person has its own day.
func TestErasureEnded_RecordsOfACustomerGoTogether(t *testing.T) {
	st := testdb.Open(t)
	db := st.DB()
	eraseBooks(t, db)
	eraseCustomer(t, db, eraseClosed, "first", "organization", "active")
	eraseCustomer(t, db, eraseEmpty, "second", "organization", "active")
	eraseSold(t, db, eraseClosed, "I-1", "2020-01-10")
	eraseSold(t, db, eraseClosed, "I-2", "2020-04-10")
	eraseSold(t, db, eraseEmpty, "I-3", "2020-02-10")
	eraseClose(t, st, eraseClosed)
	eraseClose(t, st, eraseEmpty)
	a := erasePersonNow(t, st)
	var got []string
	for _, k := range a.Kept {
		if k.What == "issued invoices" {
			got = append(got, fmt.Sprintf("%d until %s", k.Count, *k.Until))
		}
	}
	slices.Sort(got)
	if fmt.Sprint(got) != "[1 until 2027-02-10 2 until 2027-04-10]" {
		t.Errorf("issued invoices kept as %v", got)
	}
	eraseRun(t, st, eraseToday)
	if first, second := eraseRecords(t, db, eraseClosed), eraseRecords(t, db, eraseEmpty); first != 12 || second != 0 {
		t.Errorf("%d and %d records, want the first customer's 12 and none of the second", first, second)
	}
	eraseRun(t, st, eraseToday.AddDate(0, 1, 0))
	if n := eraseRecords(t, db, eraseClosed); n != 0 {
		t.Errorf("%d records left on the day of the last one", n)
	}
}

// TestErasureEnded_ServedCustomer: the records of a customer that is still
// served have no end day; they go once it is closed, and not at all by this
// erasure once somebody else is its contact.
func TestErasureEnded_ServedCustomer(t *testing.T) {
	for _, other := range []bool{false, true} {
		t.Run(fmt.Sprintf("another contact %v", other), func(t *testing.T) {
			st := testdb.Open(t)
			db := st.DB()
			eraseBooks(t, db)
			eraseCustomer(t, db, eraseServed, "served", "external", "active")
			eraseSold(t, db, eraseServed, "I-1", "2020-03-01")
			a := erasePersonNow(t, st)
			if k := eraseKeptItem(a, "issued invoices of a customer still served"); k == nil || k.Count != 1 || k.Until != nil || k.Reason == "" {
				t.Errorf("issued invoices kept as %+v, want no end day and the reason", k)
			}
			if d := eraseRun(t, st, eraseToday); len(d) != 0 || eraseRecords(t, db, eraseServed) != 6 {
				t.Errorf("deleted %+v of a customer still served", d)
			}
			if other {
				eraseExec(t, db, `UPDATE customers SET admin_email = 'other@example.com', name = 'Other' WHERE id = $1`, eraseServed)
			}
			eraseClose(t, st, eraseServed)
			d := eraseRun(t, st, eraseToday)
			var name, digest string
			if err := db.QueryRow(`SELECT name, (SELECT address_digest FROM erasures) FROM customers`).Scan(&name, &digest); err != nil {
				t.Fatal(err)
			}
			if digest != "" {
				t.Errorf("the digest is still there after its last use")
			}
			if other {
				if n := eraseRecords(t, db, eraseServed); n != 6 || name != "Other" {
					t.Errorf("%d of 6 records and the name %q left of a customer that is somebody else's; deleted %+v", n, name, d)
				}
				for _, table := range []string{"finance_journal_lines", "finance_reconciliation_lines"} {
					if n := eraseHits(t, db, erasePerson)[table]; n != 0 {
						t.Errorf("%s still names the person after its end day", table)
					}
				}
				return
			}
			if n := eraseRecords(t, db, eraseServed); n != 0 || name != "erased:"+eraseID {
				t.Errorf("%d records and the name %q left after the customer closed", n, name)
			}
			if hits := eraseHits(t, db, erasePerson); len(hits) != 0 {
				t.Errorf("the address is still in %v", hits)
			}
		})
	}
}

// TestErasureEnded_DocumentsOfOtherCustomers: another customer's invoice that
// names the person stays; each loses the address on its own end day.
func TestErasureEnded_DocumentsOfOtherCustomers(t *testing.T) {
	st := testdb.Open(t)
	db := st.DB()
	eraseBooks(t, db)
	eraseCustomer(t, db, eraseServed, "served", "external", "active")
	eraseExec(t, db, `UPDATE customers SET admin_email = 'other@example.com', name = 'Other', po_reference = ''`)
	eraseExec(t, db, `DELETE FROM role_bindings`)
	eraseSold(t, db, eraseServed, "I-1", "2020-03-10")
	eraseSold(t, db, eraseServed, "I-2", "2020-03-11")
	eraseExec(t, db, `UPDATE finance_journal_lines SET customer_name = 'Other', memo = ''`)
	eraseExec(t, db, `UPDATE finance_reconciliation_lines SET customer_name = 'Other'`)
	eraseExec(t, db, `UPDATE statements SET po_reference = 'for ' || $1 || ' and x' || $1, tax_snapshot = jsonb_build_object('note', E'line\n' || $1)`, erasePerson)
	eraseExec(t, db, `UPDATE einvoice_documents SET document = jsonb_build_object('buyer', $1::text)`, erasePerson)
	a := erasePersonNow(t, st)
	if k := eraseKeptItem(a, "issued invoices of other customers that name the person"); k == nil || k.Count != 2 || k.Until == nil || *k.Until != "2027-03-11" {
		t.Errorf("issued invoices kept as %+v, want two until 2027-03-11", k)
	}
	if d := eraseRun(t, st, eraseToday.AddDate(0, 0, -1)); len(d) != 0 {
		t.Errorf("deleted %+v a day too early", d)
	}
	for i, want := range []map[string]int{{"statements": 1, "einvoice_documents": 1}, {}} {
		d := eraseRun(t, st, eraseToday.AddDate(0, 0, i))
		if len(d) != 2 || d[0].Count != 1 || d[1].Count != 1 {
			t.Errorf("day %d: %+v, want one invoice and one electronic invoice", i, d)
		}
		if hits := eraseHits(t, db, erasePerson); fmt.Sprint(hits) != fmt.Sprint(want) {
			t.Errorf("day %d: the address is in %v, want %v", i, hits, want)
		}
	}
	var statements, neighbours int
	var digest string
	if err := db.QueryRow(`SELECT count(*), count(*) FILTER (WHERE po_reference = 'for erased:' || $1 || ' and x' || $2), (SELECT address_digest FROM erasures) FROM statements`,
		eraseID, erasePerson).Scan(&statements, &neighbours, &digest); err != nil {
		t.Fatal(err)
	}
	if statements != 2 || neighbours != 2 || digest != "" {
		t.Errorf("%d invoices, %d with the pseudonym and the neighbour, digest %q; want 2, 2 and none", statements, neighbours, digest)
	}
	after := eraseWhole(t, db)
	if d := eraseRun(t, st, eraseToday.AddDate(0, 0, 2)); len(d) != 0 || eraseWhole(t, db) != after {
		t.Errorf("a later run changed %+v", d)
	}
}

// TestErasureEnded_TwoRunsAtOnce: two replicas start the run together, and
// every record is counted once.
func TestErasureEnded_TwoRunsAtOnce(t *testing.T) {
	st := testdb.Open(t)
	db := st.DB()
	eraseBooks(t, db)
	eraseCustomer(t, db, eraseClosed, "closed", "organization", "active")
	eraseSold(t, db, eraseClosed, "I-1", "2020-01-10")
	eraseClose(t, st, eraseClosed)
	erasePersonNow(t, st)
	var wg sync.WaitGroup
	results := make([][]store.EndedRecords, 4)
	errs := make([]error, len(results))
	for i := range results {
		wg.Go(func() { results[i], errs[i] = st.DeleteEndedRecords(context.Background(), eraseToday) })
	}
	wg.Wait()
	total := 0
	for i, r := range results {
		if errs[i] != nil {
			t.Error(errs[i])
		}
		total += len(r)
	}
	var counted int
	if err := db.QueryRow(`SELECT sum(count) FROM erasure_ended`).Scan(&counted); err != nil {
		t.Fatal(err)
	}
	if total != 10 || counted != 10 {
		t.Errorf("the runs report %d kinds and the table %d records, want 10 and 10", total, counted)
	}
}

// TestErasureEnded_DraftHoldsUntilItsOwnEnd: a draft written after the erasure
// is no reason to keep the records for ever, nor one to lose it early.
func TestErasureEnded_DraftHoldsUntilItsOwnEnd(t *testing.T) {
	st := testdb.Open(t)
	db := st.DB()
	eraseBooks(t, db)
	eraseCustomer(t, db, eraseClosed, "closed", "organization", "active")
	eraseSold(t, db, eraseClosed, "I-1", "2020-01-10")
	eraseClose(t, st, eraseClosed)
	erasePersonNow(t, st)
	eraseExec(t, db, `INSERT INTO statements (customer_id, period_start, period_end, currency, status) VALUES ($1, '2020-02-10', '2020-03-11', 'OMR', 'draft')`, eraseClosed)
	if d := eraseRun(t, st, eraseToday); len(d) != 0 {
		t.Errorf("deleted %+v beside a draft that has not ended", d)
	}
	if d := eraseRun(t, st, eraseToday.AddDate(0, 0, 1)); len(d) != 10 || eraseRecords(t, db, eraseClosed) != 0 {
		t.Errorf("deleted %+v, want everything on the day the draft ends", d)
	}
}

// TestErasureEnded_LongestKeepingTimeHolds: a second erasure that lists the
// same customer with a longer keeping time holds its records.
func TestErasureEnded_LongestKeepingTimeHolds(t *testing.T) {
	st := testdb.Open(t)
	db := st.DB()
	eraseBooks(t, db)
	eraseCustomer(t, db, eraseServed, "served", "external", "active")
	eraseSold(t, db, eraseServed, "I-1", "2020-03-01")
	ctx := context.Background()
	longer := eraseRequest("5c5a0c52-7c1b-4f0e-9d3a-1f2e3d4c5b6a")
	longer.KeepMonths = 96
	for _, r := range []store.ErasureRequest{eraseRequest(eraseID), longer} {
		if err := st.EraseCustomer(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	eraseClose(t, st, eraseServed)
	if d := eraseRun(t, st, eraseToday); len(d) != 0 {
		t.Errorf("deleted %+v before the longer time ended", d)
	}
	if d := eraseRun(t, st, eraseToday.AddDate(1, 0, 0)); len(d) != 10 {
		t.Errorf("deleted %+v, want the ten kinds once", d)
	}
}

// TestErasureEnded_EndDayIsTheCalendarDay: the day of the report, also where
// the month is too short, is the one time.AddDate gives.
func TestErasureEnded_EndDayIsTheCalendarDay(t *testing.T) {
	st := testdb.Open(t)
	for _, day := range []string{"2020-01-31", "2020-02-29", "2020-08-31", "2020-12-31"} {
		for _, months := range []int{1, 6, 13, 84} {
			at, err := time.Parse(time.DateOnly, day)
			if err != nil {
				t.Fatal(err)
			}
			var got string
			if err := st.DB().QueryRow(`SELECT (`+store.ErasureEndDay("a", "$2::int")+`)::text FROM (SELECT $1::timestamptz AS a) x`, day+"T23:30:00Z", months).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if want := at.AddDate(0, months, 0).Format(time.DateOnly); got != want {
				t.Errorf("%s and %d months: %s, want %s", day, months, got, want)
			}
		}
	}
}

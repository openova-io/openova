package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// eraseState is everything of the one customer that an erasure could take.
func eraseState(t *testing.T, db *sql.DB) string {
	t.Helper()
	var name, tax, mail, account string
	var tokens, rights int
	if err := db.QueryRow(`SELECT name, tax_registration_number, admin_email, external_account_id,
		(SELECT count(*) FROM customer_payment_methods WHERE token <> ''),
		(SELECT count(*) FROM role_bindings WHERE customer_id = customers.id) FROM customers`).
		Scan(&name, &tax, &mail, &account, &tokens, &rights); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("name=%q tax=%q mail=%q account=%q tokens=%d rights=%d", name, tax, mail, account, tokens, rights)
}

// eraseClose closes customer id the way a deleted Organization does.
func eraseClose(t *testing.T, st *store.Store, id string) {
	t.Helper()
	if err := st.CloseCustomer(context.Background(), id); err != nil {
		t.Fatal(err)
	}
}

// eraseHeldBack asks for the erasure and wants it refused with nothing
// changed and nothing answered.
func eraseHeldBack(t *testing.T, st *store.Store) {
	t.Helper()
	before, hits := eraseState(t, st.DB()), eraseHits(t, st.DB(), erasePerson)
	err := st.EraseCustomer(context.Background(), eraseRequest(eraseID))
	if !errors.Is(err, store.ErrErasureNotInvoiced) {
		t.Errorf("error %v, want ErrErasureNotInvoiced", err)
	}
	if got := eraseState(t, st.DB()); got != before {
		t.Errorf("customer changed\n got %s\nwant %s", got, before)
	}
	if got := eraseHits(t, st.DB(), erasePerson); fmt.Sprint(got) != fmt.Sprint(hits) {
		t.Errorf("rows %v, before %v", got, hits)
	}
	if a := eraseAnswers(t, st); len(a) != 0 {
		t.Errorf("answered %+v", a)
	}
}

// TestErasure_SuspendedForNonPaymentIsNotClosed: an overdue invoice or an
// empty wallet suspends a customer that lives on. It keeps its name, tax
// data, contact, access and payment method, and resumes with all of them.
func TestErasure_SuspendedForNonPaymentIsNotClosed(t *testing.T) {
	for _, kind := range []string{"organization", "external"} {
		t.Run(kind, func(t *testing.T) {
			st := testdb.Open(t)
			ctx := context.Background()
			eraseCustomer(t, st.DB(), eraseServed, "served", kind, "active")
			eraseExec(t, st.DB(), `UPDATE customers SET external_account_id = $1`, erasePerson)
			eraseExec(t, st.DB(), `INSERT INTO customer_payment_methods (customer_id, gateway, status, token) VALUES ($1, 'g', 'active', 'tok')`, eraseServed)
			if _, err := st.RecordSuspension(ctx, store.Suspension{CustomerID: eraseServed, Action: "suspend", Source: "collections", Reason: "overdue", OK: true}); err != nil {
				t.Fatal(err)
			}
			before := eraseState(t, st.DB())
			err := st.EraseCustomer(ctx, eraseRequest(eraseID))
			answers := eraseAnswers(t, st)
			if kind == "organization" {
				if !errors.Is(err, store.ErrErasureStillActive) || len(answers) != 0 {
					t.Errorf("error %v and %d answers, want ErrErasureStillActive and none", err, len(answers))
				}
			} else if err != nil || len(answers) != 1 || eraseKeptItem(answers[0], "contact address") == nil {
				t.Errorf("error %v, answers %+v, want the contact address reported as kept", err, answers)
			}
			if _, err := st.RecordSuspension(ctx, store.Suspension{CustomerID: eraseServed, Action: "resume", Source: "collections", OK: true}); err != nil {
				t.Fatal(err)
			}
			if got := eraseState(t, st.DB()); got != before {
				t.Errorf("customer after the erasure\n got %s\nwant %s", got, before)
			}
		})
	}
}

// TestErasure_WaitsForTheDraftOfAClosedCustomer: the last invoice goes out
// under the customer's own name, and the same request then completes.
func TestErasure_WaitsForTheDraftOfAClosedCustomer(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	eraseCustomer(t, st.DB(), eraseServed, "served", "organization", "active")
	eraseClose(t, st, eraseServed)
	var id string
	if err := st.DB().QueryRow(`INSERT INTO statements (customer_id, period_start, period_end, currency, status)
		VALUES ($1, '2026-12-01', '2026-12-31', 'OMR', 'draft') RETURNING id`, eraseServed).Scan(&id); err != nil {
		t.Fatal(err)
	}
	eraseHeldBack(t, st)
	s, err := st.IssueStatement(ctx, id)
	if err != nil || s.CustomerName != "Shop of "+erasePerson {
		t.Errorf("invoice issued to %q (%v), want the customer's own name", s.CustomerName, err)
	}
	if err := st.EraseCustomer(ctx, eraseRequest(eraseID)); err != nil {
		t.Fatal(err)
	}
	for _, a := range eraseAnswers(t, st) {
		if eraseKeptItem(a, "name and tax data of the customer on its invoices") == nil {
			t.Errorf("kept %+v, want the name on the invoice reported", a.Kept)
		}
	}
	if got := eraseState(t, st.DB()); !strings.Contains(got, `tax="TAX-1" mail=""`) {
		t.Errorf("customer %s, want the tax number kept and the contact gone", got)
	}
}

// TestErasure_WaitsForUseNotInvoicedYet: what a closed, billed customer used
// after its last invoice is still to be invoiced.
func TestErasure_WaitsForUseNotInvoicedYet(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	eraseCustomer(t, st.DB(), eraseServed, "served", "organization", "active")
	eraseExec(t, st.DB(), `UPDATE customers SET charging = 'billed', payment_model = 'postpaid', payment_method = 'transfer'`)
	src, _, err := st.UpsertSource(ctx, eraseServed, "openova-org", "", "served")
	if err != nil {
		t.Fatal(err)
	}
	eraseExec(t, st.DB(), `INSERT INTO usage_records (customer_id, source_id, resource_id, resource_kind, sku, quantity, unit, window_start, window_end)
		VALUES ($1, $2, 'r', 'server', 'server.small', 1, 'hour', '2026-12-31 23:00Z', '2027-01-01 00:00Z')`, eraseServed, src.ID)
	eraseExec(t, st.DB(), `INSERT INTO statements (customer_id, period_start, period_end, currency, status, issued_at)
		VALUES ($1, '2026-11-01', '2026-11-30', 'OMR', 'issued', '2026-12-01')`, eraseServed)
	eraseClose(t, st, eraseServed)
	eraseHeldBack(t, st)
	eraseExec(t, st.DB(), `INSERT INTO statements (customer_id, period_start, period_end, currency, status, issued_at)
		VALUES ($1, '2026-12-01', '2026-12-31', 'OMR', 'issued', '2027-01-01')`, eraseServed)
	if err := st.EraseCustomer(ctx, eraseRequest(eraseID)); err != nil {
		t.Errorf("every hour is invoiced: %v", err)
	}
}

// TestErasure_LeavesServedCustomersAndLongerAddressesAlone: the person is
// named by a customer whose contact is someone else, and another person's
// address ends in the person's after an apostrophe.
func TestErasure_LeavesServedCustomersAndLongerAddressesAlone(t *testing.T) {
	st := testdb.Open(t)
	eraseCustomer(t, st.DB(), eraseServed, "served", "organization", "active")
	eraseExec(t, st.DB(), `UPDATE customers SET admin_email = 'other@example.com', external_account_id = $1`, erasePerson)
	// The person's own access goes; it is not the customer's data.
	eraseExec(t, st.DB(), `DELETE FROM role_bindings WHERE subject_email = $1`, erasePerson)
	other := "o'" + erasePerson
	eraseExec(t, st.DB(), `INSERT INTO budgets (name, currency, amount, notify_emails) VALUES ('b', 'OMR', 1, ARRAY[$1::text, $2::text])`, other, erasePerson)
	before := eraseState(t, st.DB())
	if err := st.EraseCustomer(context.Background(), eraseRequest(eraseID)); err != nil {
		t.Fatal(err)
	}
	if got := eraseState(t, st.DB()); got != before {
		t.Errorf("a served customer changed\n got %s\nwant %s", got, before)
	}
	if a := eraseAnswers(t, st); len(a) != 1 || eraseKeptItem(a[0], "mentions in the data of customers still served") == nil {
		t.Errorf("answers %+v, want the mentions reported as kept", a)
	}
	var recipients string
	if err := st.DB().QueryRow(`SELECT array_to_string(notify_emails, ' ') FROM budgets`).Scan(&recipients); err != nil {
		t.Fatal(err)
	}
	if recipients != other {
		t.Errorf("recipients %q, want %q", recipients, other)
	}
}

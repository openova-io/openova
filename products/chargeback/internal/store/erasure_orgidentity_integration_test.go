package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// TestErasure_RecordOfAnEarlierOrganizationIsClosed: the deletion of the
// Organization was never seen, so only the end of its record (BSS-619) says
// that nobody is served any more. The erasure then takes the contact and the
// payment methods, and the name where no invoice carries it.
func TestErasure_RecordOfAnEarlierOrganizationIsClosed(t *testing.T) {
	ctx := context.Background()
	ends := map[string]func(*testing.T, *store.Store) error{
		"another Organization took the name": func(_ *testing.T, st *store.Store) error {
			return st.CloseOrganizationCustomer(ctx, eraseServed)
		},
		"the sovereign-admin answers close": func(t *testing.T, st *store.Store) error {
			c, err := st.GetCustomer(ctx, store.OperatorScope, eraseServed)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.MarkOrganizationUndecided(ctx, c, store.OrganizationIdentity{UID: "uid-2"}); err != nil {
				t.Fatal(err)
			}
			_, err = st.DecideOrganizationIdentity(ctx, eraseServed, store.OrgIdentityClose, "uid-2")
			return err
		},
	}
	for how, end := range ends {
		for _, invoiced := range []bool{false, true} {
			name := how + ", no invoice"
			if invoiced {
				name = how + ", with an invoice"
			}
			t.Run(name, func(t *testing.T) {
				st := testdb.Open(t)
				eraseCustomer(t, st.DB(), eraseServed, "served", "organization", "active")
				eraseExec(t, st.DB(), `INSERT INTO customer_payment_methods (customer_id, gateway, status, token) VALUES ($1, 'g', 'active', 'tok')`, eraseServed)
				if invoiced {
					eraseExec(t, st.DB(), `INSERT INTO statements (customer_id, period_start, period_end, currency, status, issued_at)
						VALUES ($1, '2026-11-01', '2026-11-30', 'OMR', 'issued', '2026-12-01')`, eraseServed)
				}
				invoices := func() (s string) {
					if err := st.DB().QueryRow(`SELECT COALESCE(string_agg(s::text, ' '), '') FROM statements s`).Scan(&s); err != nil {
						t.Fatal(err)
					}
					return s
				}
				before := invoices()
				if err := end(t, st); err != nil {
					t.Fatal(err)
				}
				if err := st.EraseCustomer(ctx, eraseRequest(eraseID)); err != nil {
					t.Fatal(err)
				}
				answers := eraseAnswers(t, st)
				if len(answers) != 1 {
					t.Fatalf("%d answers, want one", len(answers))
				}
				for _, k := range answers[0].Kept {
					if strings.Contains(k.What+k.Reason, "still served") {
						t.Errorf("reported as still served: %+v", k)
					}
				}
				got := eraseState(t, st.DB())
				if !strings.Contains(got, `mail=""`) || !strings.Contains(got, "tokens=0") {
					t.Errorf("customer %s, want the contact and the payment method gone", got)
				}
				// The law keeps the name of a customer that has an invoice.
				if named := strings.Contains(got, "Shop of"); named != invoiced {
					t.Errorf("customer %s, name kept %v, want %v", got, named, invoiced)
				}
				if onInvoice := eraseKeptItem(answers[0], "name and tax data of the customer on its invoices") != nil; onInvoice != invoiced {
					t.Errorf("kept %+v, name on the invoices reported %v, want %v", answers[0].Kept, onInvoice, invoiced)
				}
				if after := invoices(); after != before {
					t.Errorf("invoices changed\n got %s\nwant %s", after, before)
				}
			})
		}
	}
}

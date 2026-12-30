package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// walletOrganization is an Organization synced from its order: prepaid, paid
// by gateway — under WALLET_PROVIDER=commerce its one store of credit is its
// wallet in billing.
func walletOrganization(t *testing.T, st *store.Store, slug string) store.Customer {
	t.Helper()
	return invoiceCustomer(t, st, store.CustomerInput{Slug: slug, Name: "Org " + slug, AdminEmail: "ap@" + slug + ".example", Kind: "organization", OrgSlug: slug,
		Commercial: store.Commercial{Charging: store.ChargingBilled, PaymentModel: store.PaymentModelPrepaid, PaymentMethod: store.PaymentMethodGateway, GatewayName: "stripe"}})
}

func refusedForTheWallet(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, store.ErrWalletOwnedByCommerce) || store.IsConflict(err) {
		t.Fatalf("%s = %v; want ErrWalletOwnedByCommerce, and not a conflict a status import would swallow", what, err)
	}
}

// The one-store-of-credit rule lives in the store, so it holds for every
// writer of a payment row, not for one route: RecordCustomerPayment (the
// account route, the gateway callback, the payment intent, the import) and
// RecordStatementPayment (the statement route, the settle path, the status
// import) refuse an Organization's payment that is not allocated in full to
// its open issued statements, and write nothing; WalletGuard answers the same
// before a gateway is reached. An external customer passes untouched.
func TestIntegrationWalletGuardHoldsEveryWriter(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	org := walletOrganization(t, st, "acme")
	d := draft(t, st, org.ID, "2026-08-01", "60.000000")
	st.SetWalletOwnedByCommerce(true)
	if _, _, err := st.IssueStatementOnce(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	pay := func(amount, ref string) store.PaymentInput {
		return store.PaymentInput{Amount: store.Decimal(amount), PaidAt: day, Reference: ref, Actor: "ops@example"}
	}

	_, err := st.RecordCustomerPayment(ctx, store.CustomerPaymentInput{CustomerID: org.ID, Payment: pay("5", "TOP-1")})
	refusedForTheWallet(t, "a top-up", err)
	_, err = st.RecordCustomerPayment(ctx, store.CustomerPaymentInput{CustomerID: org.ID, Payment: pay("40", "PART-1"),
		Allocations: []store.AllocationInput{{StatementID: d.ID, Amount: "30"}}})
	refusedForTheWallet(t, "a part allocation", err)
	// A pending payment skips the overpayment check of the statement route; the
	// rule still holds it.
	_, _, err = st.RecordStatementPayment(ctx, d.ID, store.PaymentInput{Amount: "70", PaidAt: day, Reference: "OVER-1", Status: store.PaymentPending})
	refusedForTheWallet(t, "a pending payment above what the statement owes", err)
	refusedForTheWallet(t, "the guard asked before a gateway", st.WalletGuard(ctx, org.ID, "5", nil))
	if err := st.WalletGuard(ctx, org.ID, "60", []store.AllocationInput{{StatementID: d.ID, Amount: "60"}}); err != nil {
		t.Fatalf("the guard on a full allocation = %v, want accepted", err)
	}
	if pays, err := st.ListCustomerPayments(ctx, store.OperatorScope, org.ID); err != nil || len(pays) != 0 {
		t.Fatalf("payments = %+v, %v; a refused payment was written", pays, err)
	}

	// Allocated in full, through the statement route: accepted and settled.
	after, p, err := st.RecordStatementPayment(ctx, d.ID, pay("60", "TRF-1"))
	if err != nil || after.Status != store.StatusPaid || p.Gateway != "manual" {
		t.Fatalf("a full payment = %+v, %+v, %v; want the statement paid by a manual payment", after, p, err)
	}

	// An external customer's prepaid top-up by transfer still lands.
	ext := invoiceCustomer(t, st, store.CustomerInput{Slug: "sme-tr", Name: "SME by transfer", AdminEmail: "ap@smetr.example",
		Commercial: store.Commercial{Charging: store.ChargingBilled, PaymentModel: store.PaymentModelPrepaid, PaymentMethod: store.PaymentMethodTransfer}})
	if _, err := st.RecordCustomerPayment(ctx, store.CustomerPaymentInput{CustomerID: ext.ID, Payment: pay("5", "TOP-EXT")}); err != nil {
		t.Fatalf("an external customer's top-up = %v, want accepted", err)
	}

	// Under the internal provider the same Organization's top-up lands.
	st.SetWalletOwnedByCommerce(false)
	if _, err := st.RecordCustomerPayment(ctx, store.CustomerPaymentInput{CustomerID: org.ID, Payment: pay("5", "TOP-INT")}); err != nil {
		t.Fatalf("an Organization's top-up under the internal provider = %v, want accepted", err)
	}
}

// Issuing never spends engine credit of an Organization whose wallet is in
// billing: the statement stays open for the wallet debit, and credit booked
// before the switch (which the validation phase must find none of) is left
// where it is rather than consumed silently.
func TestIntegrationIssueSpendsNoEngineCreditOfAWalletOrganization(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	org := walletOrganization(t, st, "acme")
	top, err := st.RecordCustomerPayment(ctx, store.CustomerPaymentInput{CustomerID: org.ID,
		Payment: store.PaymentInput{Amount: "5", Reference: "TOP-OLD", Actor: "ops@example"}})
	if err != nil {
		t.Fatalf("a top-up before the switch: %v", err)
	}
	st.SetWalletOwnedByCommerce(true)
	d := draft(t, st, org.ID, "2026-08-01", "2.000000")
	issued, _, err := st.IssueStatementOnce(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if issued.Status != store.StatusIssued || string(issued.Balance) != "2.000000" {
		t.Fatalf("issued = status %s balance %s; want issued with 2 open, the engine credit untouched", issued.Status, issued.Balance)
	}
	got, err := st.GetPayment(ctx, store.OperatorScope, top.ID)
	if err != nil || got.Unallocated != "5.000000" {
		t.Fatalf("top-up = %+v, %v; want its 5 still unallocated", got, err)
	}
}

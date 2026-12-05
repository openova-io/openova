package store_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// Each module's evidence, one seeded row at a time (BSS-150): a row of one of
// its tables, or one entry of its audit trail, turns on that module's
// evidence and no other one; the rows the migrations seed (the seed shapes,
// the account map) are not use, so an empty database has none.
func TestIntegrationModuleEvidence_OneRowPerModule(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		module, name, seed string
	}{
		{store.ModulePartners, "a partner tier", `INSERT INTO partner_tiers (name) VALUES ('Gold')`},
		{store.ModulePartners, "a partner", `INSERT INTO partners (slug, name) VALUES ('resell', 'Resell Co')`},
		{store.ModulePartners, "a partner entry of the audit trail", `INSERT INTO audit_log (actor, action, details) VALUES ('ops@nc.example', 'partner.delete', '{}')`},
		{store.ModuleCapacity, "a region", `INSERT INTO capacity_regions (code, name) VALUES ('me-east-215', 'Muscat')`},
		{store.ModuleCapacity, "a hand-entered shape", `INSERT INTO sku_shapes (sku, resource, amount_per_unit, source) VALUES ('ecs.hand.1', 'vcpu', 1, 'manual')`},
		{store.ModuleCapacity, "a capacity entry of the audit trail", `INSERT INTO audit_log (actor, action, details) VALUES ('ops@nc.example', 'capacity.pool', '{}')`},
		{store.ModuleContracts, "a contract", `INSERT INTO contracts (customer_id, name, starts_on, ends_on, currency) SELECT id, 'ACME 2026', '2026-01-01', '2026-12-31', 'OMR' FROM customers`},
		{store.ModuleContracts, "a contract entry of the audit trail", `INSERT INTO audit_log (actor, action, details) VALUES ('ops@nc.example', 'contract.delete', '{}')`},
		{store.ModuleFinance, "a closed period", `INSERT INTO finance_periods (period) VALUES ('2026-08')`},
		{store.ModuleFinance, "a reconciliation", `INSERT INTO finance_reconciliations (gateway) VALUES ('manual')`},
		{store.ModuleFinance, "an edited account map", `UPDATE account_mappings SET account_code = '1001', updated_by = 'ops@nc.example' WHERE key = 'cash'`},
		{store.ModuleFinance, "a finance entry of the audit trail", `INSERT INTO audit_log (actor, action, details) VALUES ('ops@nc.example', 'finance.period.reopen', '{}')`},
		{store.ModuleEInvoice, "an e-invoice entry of the audit trail", `INSERT INTO audit_log (actor, action, details) VALUES ('system', 'statement.einvoice', '{}')`},
		{store.ModuleExternalBilling, "an outbox document", `INSERT INTO commercial_outbox (doc_type, idempotency_key, document) VALUES ('journal', '2026-08', '{}')`},
		{store.ModuleExternalBilling, "a commercial entry of the audit trail", `INSERT INTO audit_log (actor, action, details) VALUES ('billing-system', 'commercial.import.invoice-status', '{}')`},
	} {
		t.Run(c.module+" from "+c.name, func(t *testing.T) {
			st := testdb.Open(t)
			mkCustomer(t, st, "acme")
			none := map[string]bool{}
			for _, m := range store.Modules {
				none[m] = false
			}
			got, err := st.ModuleEvidence(ctx)
			if err != nil || !reflect.DeepEqual(got, none) {
				t.Fatalf("an empty database: %v (%v), want no evidence", got, err)
			}
			res, err := st.DB().ExecContext(ctx, c.seed)
			if err != nil {
				t.Fatalf("seed: %v", err)
			}
			if n, _ := res.RowsAffected(); n != 1 {
				t.Fatalf("seed wrote %d rows, want 1", n)
			}
			want := map[string]bool{}
			for _, m := range store.Modules {
				want[m] = m == c.module
			}
			if got, err = st.ModuleEvidence(ctx); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("after %s: %v (%v), want only %s", c.name, got, err, c.module)
			}
		})
	}
}

// The setting round-trips: never written reads nil, a written list is stored
// normalized in display order, an empty list is not nil, a name outside the
// list is refused, and a write without the key keeps it.
func TestIntegrationModuleSetting_RoundTrip(t *testing.T) {
	ctx := context.Background()
	st := testdb.Open(t)
	b, err := st.GetBillingSettings(ctx)
	if err != nil || b.Modules != nil {
		t.Fatalf("fresh: %v (%v), want nil", b.Modules, err)
	}
	b.Modules = []string{" Finance", "capacity", "finance"}
	if b, err = st.UpdateBillingSettings(ctx, b); err != nil || !reflect.DeepEqual(b.Modules, []string{"capacity", "finance"}) {
		t.Fatalf("written: %v (%v), want [capacity finance]", b.Modules, err)
	}
	b.InvoicePrefix = "BILL"
	if b, err = st.UpdateBillingSettings(ctx, b); err != nil || !reflect.DeepEqual(b.Modules, []string{"capacity", "finance"}) {
		t.Fatalf("another setting written: %v (%v), want the list kept", b.Modules, err)
	}
	b.Modules = []string{}
	if b, err = st.UpdateBillingSettings(ctx, b); err != nil || b.Modules == nil || len(b.Modules) != 0 {
		t.Fatalf("emptied: %#v (%v), want an empty list", b.Modules, err)
	}
	b.Modules = []string{"capacity", "billing"}
	if _, err = st.UpdateBillingSettings(ctx, b); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("an unknown module: %v, want ErrInvalid", err)
	}
	b.Modules = nil
	if b, err = st.UpdateBillingSettings(ctx, b); err != nil || b.Modules != nil {
		t.Fatalf("cleared: %v (%v), want nil", b.Modules, err)
	}
}
